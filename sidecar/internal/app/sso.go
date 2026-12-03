package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mtxui/internal/audit"
	"mtxui/internal/auth"
	"mtxui/internal/auth/clientip"
	"mtxui/internal/sso"
	"mtxui/internal/store"
)

// Single sign-on (D15, optional, off until an admin sets it up). The browser starts a flow here (sign-in, linking
// the signed-in account, or "Confirm it's you"), goes to the provider with the flow's state, nonce and PKCE challenge,
// and comes back to the SPA's /sso/callback, which strips code and state from the address bar and posts them to
// /api/v1/auth/sso/finish. The flow is kept here, in memory, for ssoFlowTTL, bound to the browser by an HttpOnly
// cookie (so a callback link handed to someone else does nothing) and, for linking and step-up, to the session that
// started it; it is taken once. The code is useless without the PKCE verifier, which never leaves the sidecar.
//
// A link (issuer + subject) exists only after a successful round trip, and counts while SSO is on with the issuer
// and client id it was made with: then it replaces the person's password, passkey and authenticator-app sign-in and
// step-up, and their other sessions end. Unlinked people keep their logins; `mtxui sso disable` brings everyone's
// stored credentials back.

const (
	ssoFlowTTL  = 10 * time.Minute
	maxSSOFlows = 10_000
	ssoCookieS  = "__Host-mtxui_sso"
	ssoCookieP  = "mtxui_sso"
	ssoCallback = "/sso/callback"
)

type ssoFlow struct {
	purpose  string // "login", "link", "step-up"
	userID   int64  // link, step-up: who started it
	session  string // link, step-up: the IDHash of the session that started it
	binding  string // SHA-256 of the browser's flow cookie
	flow     sso.Flow
	issuer   string
	clientID string
	returnTo string
	expires  time.Time
}

// ssoConfig reads the provider's settings; they are read on every use, so `mtxui sso disable` (another process)
// takes effect at once.
func (s *Server) ssoConfig(ctx context.Context) (store.SSOConfig, error) {
	return s.d.Store.SSOConfig(ctx)
}

// ssoOn reports whether sign-in with SSO is available.
func (s *Server) ssoOn(ctx context.Context) bool {
	if s.d.SSO == nil {
		return false
	}
	cfg, err := s.ssoConfig(ctx)
	return err == nil && cfg.Enabled && cfg.Issuer != "" && cfg.ClientID != ""
}

// ssoReplaces reports whether u signs in only with SSO: SSO is on and u's link counts under its settings. On a
// database error it answers true, so a failure never lets a stored password through.
func (s *Server) ssoReplaces(ctx context.Context, u store.User) bool {
	cfg, err := s.ssoConfig(ctx)
	if err != nil {
		return true
	}
	if !cfg.Enabled {
		return false
	}
	l, err := s.d.Store.SSOLinkOf(ctx, u.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	return err != nil || l.Active(cfg)
}

const ssoRequiredMessage = "This account signs in with SSO. Use Sign in with SSO."

func (s *Server) ssoCookieName() string {
	if s.d.Settings.Secure() {
		return ssoCookieS
	}
	return ssoCookieP
}

var reFlowCookie = regexp.MustCompile(`^[A-Za-z0-9_-]{32,64}$`)

// ssoBinding returns the browser's flow cookie, setting a new one when it has none: every flow it starts is bound to
// it. A browser keeps one value for all its tabs, so two sign-ins at once both work.
func (s *Server) ssoBinding(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(s.ssoCookieName()); err == nil && reFlowCookie.MatchString(c.Value) {
		s.setSSOCookie(w, c.Value)
		return c.Value, nil
	}
	v, err := newFlowID()
	if err != nil {
		return "", err
	}
	s.setSSOCookie(w, v)
	return v, nil
}

func (s *Server) setSSOCookie(w http.ResponseWriter, v string) {
	//nolint:gosec // Secure follows PUBLIC_URL, as the session cookie's does
	http.SetCookie(w, &http.Cookie{
		Name: s.ssoCookieName(), Value: v, Path: "/", MaxAge: int(ssoFlowTTL / time.Second),
		HttpOnly: true, Secure: s.d.Settings.Secure(), SameSite: http.SameSiteLaxMode,
	})
}

func bindingHash(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// safeReturn keeps a path within the UI to come back to after the provider: absolute path, no scheme, no host.
func safeReturn(p string) string {
	if p == "" || len(p) > 512 || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") ||
		strings.ContainsAny(p, "\\\r\n\t") || strings.HasPrefix(p, ssoCallback) {
		return "/"
	}
	return p
}

// beginSSO starts a flow and answers with the provider's URL for the browser to go to.
func (s *Server) beginSSO(w http.ResponseWriter, r *http.Request, f ssoFlow, fresh bool) {
	ctx := r.Context()
	cfg, err := s.ssoConfig(ctx)
	if err != nil || s.d.SSO == nil || !cfg.Enabled {
		writeError(w, http.StatusNotFound, "unavailable", "Sign-in with SSO is not set up on this server.")
		return
	}
	v, err := s.ssoBinding(w, r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot start the sign-in.")
		return
	}
	if f.flow, err = sso.NewFlow(); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot start the sign-in.")
		return
	}
	f.binding, f.issuer, f.clientID = bindingHash(v), cfg.Issuer, cfg.ClientID
	u, err := s.d.SSO.AuthURL(ctx, cfg.Issuer, cfg.ClientID, f.flow, sso.AuthOptions{Fresh: fresh, Profile: cfg.AutoCreate && f.purpose == "login"})
	if err != nil {
		s.d.Log.Warn("sso: the provider cannot be reached", "issuer", cfg.Issuer, "err", err)
		writeError(w, http.StatusBadGateway, "sso_provider", "The identity provider cannot be reached. Try again later.")
		return
	}
	if err := s.putSSOFlow(f); err != nil {
		writeError(w, http.StatusServiceUnavailable, "busy", "The server is busy. Try again.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": u})
}

func (s *Server) putSSOFlow(f ssoFlow) error {
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	s.flows.init()
	now := time.Now()
	if now.Sub(s.flows.swept) > time.Second || len(s.flows.sso) >= maxSSOFlows {
		s.flows.sweep(now)
		s.flows.swept = now
	}
	if len(s.flows.sso) >= maxSSOFlows {
		return errFlowsFull
	}
	f.expires = now.Add(ssoFlowTTL)
	s.flows.sso[f.flow.State] = f
	return nil
}

// takeSSOFlow returns a flow once, if this browser started it and it has not expired.
func (s *Server) takeSSOFlow(state, cookie string) (ssoFlow, bool) {
	if state == "" || len(state) > 128 {
		return ssoFlow{}, false
	}
	s.flows.mu.Lock()
	defer s.flows.mu.Unlock()
	s.flows.init()
	f, ok := s.flows.sso[state]
	if !ok {
		return ssoFlow{}, false
	}
	if subtle.ConstantTimeCompare([]byte(f.binding), []byte(bindingHash(cookie))) != 1 {
		// Not this browser's: leave it for the browser that started it.
		return ssoFlow{}, false
	}
	delete(s.flows.sso, state)
	if time.Now().After(f.expires) {
		return ssoFlow{}, false
	}
	return f, true
}

type ssoBeginBody struct {
	ReturnTo string `json:"returnTo"`
}

// ssoLoginBegin starts a sign-in with SSO (anonymous, rate-limited like the password sign-in).
func (s *Server) ssoLoginBegin(w http.ResponseWriter, r *http.Request) {
	var body ssoBeginBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if ok, wait := s.loginRate.Allow(clientip.RateKey(clientip.From(r.Context()).IP)); !ok {
		writeError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("Too many sign-in attempts from your address. Try again in %d seconds.", retryAfter(w, wait)))
		return
	}
	s.beginSSO(w, r, ssoFlow{purpose: "login", returnTo: safeReturn(body.ReturnTo)}, false)
}

// ssoLinkBegin starts linking the signed-in account to the provider.
func (s *Server) ssoLinkBegin(w http.ResponseWriter, r *http.Request) {
	cur, _ := current(r.Context())
	var body ssoBeginBody
	if !decodeJSON(w, r, &body) {
		return
	}
	audit.Set(r.Context(), "user.sso.link.begin", cur.user.Username, nil)
	s.beginSSO(w, r, ssoFlow{purpose: "link", userID: cur.user.ID, session: cur.session.IDHash, returnTo: safeReturn(body.ReturnTo)}, false)
}

// ssoStepUpBegin starts "Confirm it's you" with SSO, for a person whose link counts.
func (s *Server) ssoStepUpBegin(w http.ResponseWriter, r *http.Request) {
	cur, _ := current(r.Context())
	var body ssoBeginBody
	if !decodeJSON(w, r, &body) {
		return
	}
	if !s.ssoOn(r.Context()) || !s.ssoReplaces(r.Context(), cur.user) {
		writeError(w, http.StatusNotFound, "unavailable", "Your account is not linked to SSO.")
		return
	}
	s.beginSSO(w, r, ssoFlow{purpose: "step-up", userID: cur.user.ID, session: cur.session.IDHash, returnTo: safeReturn(body.ReturnTo)}, true)
}

// SSOFinish is the answer to a finished flow.
type SSOFinish struct {
	Purpose    string       `json:"purpose"`
	ReturnTo   string       `json:"returnTo"`
	Session    *SessionInfo `json:"session,omitempty"`
	VerifiedAt *time.Time   `json:"verifiedAt,omitempty"`
}

// ssoFinish completes a flow with what the provider sent to /sso/callback.
func (s *Server) ssoFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		State string `json:"state"`
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	audit.Set(ctx, "auth.login", "", map[string]any{"with": "sso"})
	if ok, wait := s.loginRate.Allow(clientip.RateKey(clientip.From(ctx).IP)); !ok {
		writeError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("Too many sign-in attempts from your address. Try again in %d seconds.", retryAfter(w, wait)))
		return
	}
	cookie := ""
	if c, err := r.Cookie(s.ssoCookieName()); err == nil {
		cookie = c.Value
	}
	f, ok := s.takeSSOFlow(body.State, cookie)
	if !ok {
		audit.Set(ctx, "", "", map[string]any{"result": "unknown or expired state"})
		writeError(w, http.StatusBadRequest, "sso_state", "This sign-in expired or was started in another browser. Start again.")
		return
	}
	switch f.purpose {
	case "link":
		audit.Set(ctx, "user.sso.link", "", nil)
	case "step-up":
		audit.Set(ctx, "auth.step_up", "", nil)
	}
	cur, signedIn := current(ctx)
	if f.purpose != "login" && (!signedIn || cur.session.IDHash != f.session || cur.user.ID != f.userID) {
		audit.Set(ctx, "", "", map[string]any{"result": "another session"})
		writeError(w, http.StatusBadRequest, "sso_state", "This was started in another session. Start again.")
		return
	}
	if signedIn {
		audit.Set(ctx, "", cur.user.Username, nil)
	}
	if body.Error != "" || body.Code == "" {
		code := body.Error
		if len(code) > 64 {
			code = code[:64]
		}
		audit.Set(ctx, "", "", map[string]any{"result": "refused by the provider", "providerError": code})
		writeError(w, http.StatusUnauthorized, "sso_refused", "The identity provider did not sign you in.")
		return
	}
	cfg, err := s.ssoConfig(ctx)
	if err != nil || !cfg.Enabled || cfg.Issuer != f.issuer || cfg.ClientID != f.clientID {
		audit.Set(ctx, "", "", map[string]any{"result": "settings changed"})
		writeError(w, http.StatusConflict, "sso_changed", "Sign-in with SSO was changed or switched off meanwhile. Start again.")
		return
	}
	if len(body.Code) > 2048 {
		writeError(w, http.StatusBadRequest, "invalid", "The code is too long.")
		return
	}
	id, err := s.d.SSO.Exchange(ctx, f.issuer, f.clientID, f.flow, body.Code)
	if err != nil {
		s.d.Log.Info("sso: sign-in refused", "purpose", f.purpose, "err", err)
		audit.Set(ctx, "", "", map[string]any{"result": "failed"})
		writeError(w, http.StatusUnauthorized, "sso_failed", "The identity provider's answer was not accepted.")
		return
	}
	switch f.purpose {
	case "login":
		s.ssoFinishLogin(w, r, cfg, id, f)
	case "link":
		s.ssoFinishLink(w, r, cur, cfg, id, f)
	case "step-up":
		s.ssoFinishStepUp(w, r, cur, cfg, id, f)
	}
}

func (s *Server) ssoFinishLogin(w http.ResponseWriter, r *http.Request, cfg store.SSOConfig, id sso.Identity, f ssoFlow) {
	ctx := r.Context()
	l, err := s.d.Store.SSOLinkBySubject(ctx, cfg.Issuer, id.Subject)
	var u store.User
	switch {
	case err == nil && l.Active(cfg):
		u, err = s.d.Store.UserByID(ctx, l.UserID)
	case err == nil:
		// Linked under other settings: the person has an account here and relinks it; never a second one.
		err = store.ErrNotFound
	case errors.Is(err, store.ErrNotFound) && cfg.AutoCreate:
		u, err = s.ssoCreateUser(ctx, cfg, id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Cannot create your account here. Ask an admin.")
			return
		}
	}
	if err != nil || u.Disabled {
		audit.Set(ctx, "", "(unlinked SSO account)", map[string]any{"result": "not linked"})
		if err == nil {
			audit.Set(ctx, "", u.Username, map[string]any{"result": "disabled"})
		}
		writeError(w, http.StatusUnauthorized, "sso_unknown",
			"This SSO account is not linked to anyone here. Sign in another way, then link it on your Account page.")
		return
	}
	audit.Set(ctx, "", u.Username, nil)
	audit.Actor(ctx, u.Username, &u.ID)
	sess, err := s.startSession(w, r, u, "sso")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot start a session.")
		return
	}
	_ = s.d.Store.SSOLinkUsed(ctx, u.ID)
	audit.Set(ctx, "", "", map[string]any{"result": "ok"})
	info := sessionInfo(sess, u)
	writeJSON(w, http.StatusOK, SSOFinish{Purpose: f.purpose, ReturnTo: f.returnTo, Session: &info})
}

func (s *Server) ssoFinishLink(w http.ResponseWriter, r *http.Request, cur *currentSession, cfg store.SSOConfig, id sso.Identity, f ssoFlow) {
	ctx := r.Context()
	err := s.d.Store.LinkSSO(ctx, store.SSOLink{UserID: cur.user.ID, Issuer: cfg.Issuer, ClientID: cfg.ClientID, Subject: id.Subject})
	if errors.Is(err, store.ErrSSOSubjectTaken) {
		audit.Set(ctx, "", "", map[string]any{"result": "linked to another person"})
		writeError(w, http.StatusConflict, "sso_taken", "This SSO account is already linked to another person here.")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot link the account.")
		return
	}
	// SSO replaces the other ways of signing in from now: every session that did not start with it ends (this one
	// too), and this browser gets a session that did.
	ended, err := s.d.Store.DeleteNonSSOSessions(ctx, cfg, cur.user.ID)
	if err != nil {
		s.d.Log.Error("sso: ending the sessions of a newly linked account", "user", cur.user.Username, "err", err)
	}
	s.sessionNudge.fire()
	sess, err := s.startSession(w, r, cur.user, "sso")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Linked. Sign in with SSO.")
		return
	}
	audit.Set(ctx, "", "", map[string]any{"result": "ok", "issuer": cfg.Issuer, "sessionsEnded": ended})
	info := sessionInfo(sess, cur.user)
	writeJSON(w, http.StatusOK, SSOFinish{Purpose: f.purpose, ReturnTo: f.returnTo, Session: &info})
}

func (s *Server) ssoFinishStepUp(w http.ResponseWriter, r *http.Request, cur *currentSession, cfg store.SSOConfig, id sso.Identity, f ssoFlow) {
	ctx := r.Context()
	l, err := s.d.Store.SSOLinkOf(ctx, cur.user.ID)
	if err != nil || !l.Active(cfg) || l.Subject != id.Subject {
		audit.Set(ctx, "", "", map[string]any{"result": "another SSO account"})
		writeError(w, http.StatusUnauthorized, "sso_failed", "That is not the SSO account linked to you.")
		return
	}
	now := time.Now()
	if err := s.d.Store.SetSessionVerified(ctx, cur.session.IDHash, now); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot record it.")
		return
	}
	_ = s.d.Store.SSOLinkUsed(ctx, cur.user.ID)
	audit.Set(ctx, "", "", map[string]any{"result": "ok", "with": "sso"})
	writeJSON(w, http.StatusOK, SSOFinish{Purpose: f.purpose, ReturnTo: f.returnTo, VerifiedAt: &now})
}

// ssoCreateUser creates the account of someone who signed in with SSO for the first time (automatic registration,
// D16), with the role the settings name (never admin), linked to their subject. The username comes from the provider
// (preferred_username, else the email's local part), made valid; a taken name gets a number: an existing account is
// never joined, whatever its name or email.
func (s *Server) ssoCreateUser(ctx context.Context, cfg store.SSOConfig, id sso.Identity) (store.User, error) {
	role := cfg.AutoRole
	if !validAutoRole(role) {
		role = string(auth.RoleStreamer)
	}
	u, err := s.d.Store.CreateSSOUser(ctx, ssoUsername(id), role,
		store.SSOLink{Issuer: cfg.Issuer, ClientID: cfg.ClientID, Subject: id.Subject})
	if err != nil {
		s.d.Log.Error("sso: automatic registration", "err", err)
		audit.Set(ctx, "", "", map[string]any{"result": "account not created"})
		return store.User{}, err
	}
	audit.Set(ctx, "", u.Username, map[string]any{"created": true, "role": u.Role})
	s.d.Log.Info("sso: account created on first sign-in", "user", u.Username, "role", u.Role)
	return u, nil
}

var reUsernameRun = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// ssoUsername makes a valid username from what the provider said: its preferred_username, else the email's local
// part, else "sso-user". Characters a username cannot have become hyphens; it starts with a letter or digit and is
// cut to leave room for a number.
func ssoUsername(id sso.Identity) string {
	for _, cand := range []string{id.Username, strings.SplitN(id.Email, "@", 2)[0]} {
		name := reUsernameRun.ReplaceAllString(cand, "-")
		name = strings.TrimLeft(name, "._-")
		if len(name) > 28 {
			name = name[:28]
		}
		name = strings.TrimRight(name, "._-")
		if auth.ValidateUsername(name) == nil {
			return name
		}
	}
	return "sso-user"
}

// validAutoRole reports whether role may be given by automatic registration: any role but admin.
func validAutoRole(role string) bool {
	r, err := auth.ParseRole(role)
	return err == nil && r != auth.RoleAdmin
}

// accountSSOUnlink removes the signed-in person's own link: their stored password (and second factors) sign them in
// again.
func (s *Server) accountSSOUnlink(w http.ResponseWriter, r *http.Request) {
	cur, _ := current(r.Context())
	s.unlink(w, r, cur.user)
}

// userSSOUnlink is an admin unlinking someone (People).
func (s *Server) userSSOUnlink(w http.ResponseWriter, r *http.Request) {
	u, ok := s.userFromURL(w, r)
	if !ok {
		return
	}
	s.unlink(w, r, u)
}

func (s *Server) unlink(w http.ResponseWriter, r *http.Request, u store.User) {
	ctx := r.Context()
	audit.Set(ctx, "user.sso.unlink", u.Username, nil)
	err := s.d.Store.UnlinkSSO(ctx, u.ID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "This account is not linked to SSO.")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot unlink the account.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SSOSettings is the provider's settings as the admin's page shows them.
type SSOSettings struct {
	Issuer      string `json:"issuer"`
	ClientID    string `json:"clientId"`
	ButtonText  string `json:"buttonText"` // the sign-in button's text; empty means "Sign in with SSO"
	Enabled     bool   `json:"enabled"`
	AutoCreate  bool   `json:"autoCreate"`  // a first sign-in by someone without an account creates one (D16)
	AutoRole    string `json:"autoRole"`    // the new accounts' role: streamer, viewer or operator
	RedirectURL string `json:"redirectUrl"` // to register at the provider
	Linked      int    `json:"linked"`      // people whose link counts under these settings
	Detached    int    `json:"detached"`    // links made under other settings: they count again only after relinking
}

func (s *Server) ssoSettings(ctx context.Context) (SSOSettings, error) {
	cfg, err := s.ssoConfig(ctx)
	if err != nil {
		return SSOSettings{}, err
	}
	links, err := s.d.Store.SSOLinks(ctx)
	if err != nil {
		return SSOSettings{}, err
	}
	out := SSOSettings{
		Issuer: cfg.Issuer, ClientID: cfg.ClientID, ButtonText: cfg.ButtonText, Enabled: cfg.Enabled,
		AutoCreate: cfg.AutoCreate, AutoRole: cfg.AutoRole,
	}
	if s.d.SSO != nil {
		out.RedirectURL = s.d.SSO.RedirectURL()
	}
	for _, l := range links {
		if l.Issuer == cfg.Issuer && l.ClientID == cfg.ClientID {
			out.Linked++
		} else {
			out.Detached++
		}
	}
	return out, nil
}

func (s *Server) ssoSettingsGet(w http.ResponseWriter, r *http.Request) {
	out, err := s.ssoSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot read the SSO settings.")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

var reClientID = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)

// validSSOButton accepts the sign-in button's text: empty, or up to 60 printable characters (spaces already
// collapsed). It is shown as text, never as markup.
func validSSOButton(text string) bool {
	if utf8.RuneCountInString(text) > 60 || !utf8.ValidString(text) {
		return false
	}
	for _, r := range text {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// ssoSettingsPut saves the provider's settings. Switching on (or saving while on) fetches the provider's discovery
// document first, so a mistyped issuer is refused before it locks anyone out. Saving with SSO on ends the sessions of
// people whose links count that did not start with SSO (signed in with a password while it was off).
func (s *Server) ssoSettingsPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.SSO == nil {
		writeError(w, http.StatusNotFound, "unavailable", "Single sign-on is not available.")
		return
	}
	var body struct {
		Issuer     string `json:"issuer"`
		ClientID   string `json:"clientId"`
		ButtonText string `json:"buttonText"`
		Enabled    bool   `json:"enabled"`
		AutoCreate bool   `json:"autoCreate"`
		AutoRole   string `json:"autoRole"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.AutoRole == "" {
		body.AutoRole = string(auth.RoleStreamer)
	}
	body.Issuer, body.ClientID = strings.TrimSpace(body.Issuer), strings.TrimSpace(body.ClientID)
	body.ButtonText = strings.Join(strings.Fields(body.ButtonText), " ")
	before, err := s.ssoConfig(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot read the SSO settings.")
		return
	}
	audit.Set(ctx, "sso.settings", body.Issuer, map[string]any{
		"from": map[string]any{
			"issuer": before.Issuer, "clientId": before.ClientID, "buttonText": before.ButtonText, "enabled": before.Enabled,
			"autoCreate": before.AutoCreate, "autoRole": before.AutoRole,
		},
		"to": map[string]any{
			"issuer": body.Issuer, "clientId": body.ClientID, "buttonText": body.ButtonText, "enabled": body.Enabled,
			"autoCreate": body.AutoCreate, "autoRole": body.AutoRole,
		},
	})
	if !validAutoRole(body.AutoRole) {
		writeError(w, http.StatusBadRequest, "invalid", "New accounts get the streamer, viewer or operator role, never admin.")
		return
	}
	if !validSSOButton(body.ButtonText) {
		writeError(w, http.StatusBadRequest, "invalid", "The button text is at most 60 characters, letters and punctuation only.")
		return
	}
	if body.Issuer != "" || body.Enabled {
		if err := s.d.SSO.CheckIssuer(ctx, body.Issuer); err != nil {
			writeError(w, http.StatusBadRequest, "invalid", "Issuer: "+err.Error()+".")
			return
		}
	}
	if (body.ClientID != "" || body.Enabled) && !reClientID.MatchString(body.ClientID) {
		writeError(w, http.StatusBadRequest, "invalid", "Enter the client ID the provider gave this app (no spaces).")
		return
	}
	if body.Enabled {
		s.d.SSO.Forget(body.Issuer)
		if _, err := s.d.SSO.Discover(ctx, body.Issuer); err != nil {
			s.d.Log.Warn("sso: discovery failed", "issuer", body.Issuer, "err", err)
			writeError(w, http.StatusBadRequest, "sso_provider", "The provider's settings cannot be read from this issuer: "+err.Error()+".")
			return
		}
	}
	cfg := store.SSOConfig{
		Issuer: body.Issuer, ClientID: body.ClientID, ButtonText: body.ButtonText, Enabled: body.Enabled,
		AutoCreate: body.AutoCreate, AutoRole: body.AutoRole,
	}
	if err := s.d.Store.SetSSOConfig(ctx, cfg); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot save the SSO settings.")
		return
	}
	ended, err := s.d.Store.DeleteNonSSOSessions(ctx, cfg, 0)
	if err != nil {
		s.d.Log.Error("sso: ending sessions of linked accounts", "err", err)
	}
	if ended > 0 {
		s.sessionNudge.fire()
		audit.Set(ctx, "", "", map[string]any{"sessionsEnded": ended})
	}
	out, err := s.ssoSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "Cannot read the SSO settings.")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// AccountSSO is the Account page's SSO section; absent while SSO is not set up.
type AccountSSO struct {
	Linked   bool       `json:"linked"`   // the account has a link
	Active   bool       `json:"active"`   // and it counts: SSO is the only way to sign in
	LinkedAt *time.Time `json:"linkedAt"` // when it was made
}

func (s *Server) accountSSO(ctx context.Context, u store.User) *AccountSSO {
	if !s.ssoOn(ctx) {
		// Off: a link made earlier still shows, so the person can remove it.
		l, err := s.d.Store.SSOLinkOf(ctx, u.ID)
		if err != nil {
			return nil
		}
		return &AccountSSO{Linked: true, LinkedAt: &l.LinkedAt}
	}
	out := &AccountSSO{}
	cfg, _ := s.ssoConfig(ctx)
	if l, err := s.d.Store.SSOLinkOf(ctx, u.ID); err == nil {
		out.Linked, out.Active, out.LinkedAt = true, l.Active(cfg), &l.LinkedAt
	}
	return out
}
