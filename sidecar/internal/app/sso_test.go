package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"mtxui/internal/sso/ssotest"
	"mtxui/internal/store"
)

// ssoBegin starts a flow at path and returns the provider URL the browser is sent to.
func (h *harness) ssoBegin(path, returnTo string) string {
	h.t.Helper()
	rec := h.do("POST", path, map[string]any{"returnTo": returnTo})
	var b struct {
		URL string `json:"url"`
	}
	h.json(rec, &b)
	if rec.Code != http.StatusOK || b.URL == "" {
		h.t.Fatalf("begin %s: %d %s", path, rec.Code, rec.Body)
	}
	return b.URL
}

// ssoRound starts a flow at path, signs subject in at the provider and posts the callback's code and state to
// finish; it returns the answer.
func (h *harness) ssoRound(p *ssotest.Provider, path, subject string) (*httptest.ResponseRecorder, SSOFinish) {
	h.t.Helper()
	code, state, err := p.SignIn(h.ssoBegin(path, "/account"), subject)
	if err != nil {
		h.t.Fatal(err)
	}
	rec := h.do("POST", "/api/v1/auth/sso/finish", map[string]any{"state": state, "code": code})
	var f SSOFinish
	_ = json.Unmarshal(rec.Body.Bytes(), &f)
	if f.Session != nil {
		h.csrf = f.Session.CSRFToken
	}
	return rec, f
}

// enableSSO sets the mock provider up as the server's (the admin must be signed in and confirmed).
func (h *harness) enableSSO(p *ssotest.Provider) SSOSettings {
	h.t.Helper()
	rec := h.do("PUT", "/api/v1/sso", map[string]any{"issuer": p.Issuer, "clientId": p.ClientID, "enabled": true})
	if rec.Code != http.StatusOK {
		h.t.Fatalf("enabling SSO: %d %s", rec.Code, rec.Body)
	}
	var s SSOSettings
	h.json(rec, &s)
	return s
}

func (h *harness) browser() [3]string { return [3]string{h.cookie, h.csrf, h.ssoFlow} }
func (h *harness) use(b [3]string)    { h.cookie, h.csrf, h.ssoFlow = b[0], b[1], b[2] }

// With SSO not set up, nothing changes: the sign-in page's status, the account and People answer as before, and the
// SSO endpoints refuse.
func TestSSOOffByDefault(t *testing.T) {
	h := newHarness(t, nil, fast)
	h.completeSetup()
	if m := decode(h.do("GET", "/api/v1/setup", nil)); len(m) != 2 || m["sso"] != nil {
		t.Errorf("setup status %v", m)
	}
	if m := decode(h.do("GET", "/api/v1/account", nil)); m["sso"] != nil {
		t.Errorf("account %v", m["sso"])
	}
	if strings.Contains(h.do("GET", "/api/v1/users", nil).Body.String(), `"sso"`) {
		t.Error("people mention SSO")
	}
	for _, path := range []string{"/api/v1/auth/sso/begin", "/api/v1/account/sso/link", "/api/v1/auth/step-up/sso"} {
		if rec := h.do("POST", path, map[string]any{}); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	var s SSOSettings
	h.json(h.do("GET", "/api/v1/sso", nil), &s)
	if s.Enabled || s.Issuer != "" || s.RedirectURL != origin+"/sso/callback" {
		t.Errorf("settings %+v", s)
	}
	h.signOutLocally()
	if rec := h.do("POST", "/api/v1/auth/login", map[string]any{"username": "admin", "password": adminPassword}); rec.Code != http.StatusOK {
		t.Errorf("password sign-in: %d", rec.Code)
	}
}

// The settings: admins only, under "Confirm it's you", validated (switching on fetches the provider's discovery
// document), audited.
func TestSSOSettings(t *testing.T) {
	h := newHarness(t, nil, fast)
	h.completeSetup()
	admin := h.me()
	p := ssotest.New(t)
	for _, body := range []map[string]any{
		{"issuer": "ftp://idp.test", "clientId": "mtxui", "enabled": true},
		{"issuer": p.Issuer + "?x=1", "clientId": "mtxui", "enabled": true},
		{"issuer": p.Issuer, "clientId": "", "enabled": true},
		{"issuer": p.Issuer, "clientId": "two words", "enabled": true},
		{"issuer": "http://nothing-listens.test:1", "clientId": "mtxui", "enabled": true}, // discovery fails
		{"issuer": p.Issuer, "clientId": "mtxui", "buttonText": strings.Repeat("n", 61), "enabled": true},
		{"issuer": p.Issuer, "clientId": "mtxui", "buttonText": "Login\u0000with", "enabled": true},
	} {
		if rec := h.do("PUT", "/api/v1/sso", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", body, rec.Code, rec.Body)
		}
	}
	h.ageSessions(admin.ID)
	if rec := h.do("PUT", "/api/v1/sso", map[string]any{"issuer": p.Issuer, "clientId": "mtxui", "enabled": true}); rec.Code != http.StatusForbidden || decode(rec)["error"] != "step_up" {
		t.Errorf("without step-up: %d %s", rec.Code, rec.Body)
	}
	h.do("POST", "/api/v1/auth/step-up", map[string]any{"password": adminPassword})
	s := h.enableSSO(p)
	if !s.Enabled || s.Issuer != p.Issuer || s.ClientID != "mtxui" || s.Linked != 0 {
		t.Errorf("settings %+v", s)
	}
	action, target, details := lastAudit(t, h)
	to, _ := details["to"].(map[string]any)
	if action != "sso.settings" || target != p.Issuer || to["enabled"] != true {
		t.Errorf("audit %s %s %v", action, target, details)
	}
	if m := decode(h.do("GET", "/api/v1/setup", nil)); m["sso"] != true {
		t.Errorf("setup status %v", m)
	}
	// The button text: on the sign-in page (through the setup status) and in the audit entry; spaces are tidied.
	rec := h.do("PUT", "/api/v1/sso", map[string]any{"issuer": p.Issuer, "clientId": "mtxui", "buttonText": "  Login with   example.com ", "enabled": true})
	if rec.Code != http.StatusOK || decode(rec)["buttonText"] != "Login with example.com" {
		t.Errorf("saving the button text: %d %s", rec.Code, rec.Body)
	}
	if _, _, details := lastAudit(t, h); details["to"].(map[string]any)["buttonText"] != "Login with example.com" {
		t.Errorf("audit %v", details)
	}
	if m := decode(h.do("GET", "/api/v1/setup", nil)); m["sso"] != true || m["ssoButton"] != "Login with example.com" {
		t.Errorf("setup status with a button text %v", m)
	}
	// Saved off, the settings stay and need no reachable provider.
	if rec := h.do("PUT", "/api/v1/sso", map[string]any{"issuer": "http://nothing-listens.test:1", "clientId": "mtxui", "enabled": false}); rec.Code != http.StatusOK {
		t.Errorf("saving off: %d %s", rec.Code, rec.Body)
	}
	if m := decode(h.do("GET", "/api/v1/setup", nil)); m["sso"] != nil || m["ssoButton"] != nil {
		t.Errorf("setup status while off %v", m)
	}

	// Not for operators.
	h.enableSSO(p)
	_, op := h.join("olga", "operator")
	h.cookie, h.csrf = op[0], op[1]
	for _, m := range []string{"GET", "PUT"} {
		if rec := h.do(m, "/api/v1/sso", map[string]any{"issuer": p.Issuer, "clientId": "x", "enabled": false}); rec.Code != http.StatusForbidden {
			t.Errorf("operator %s: %d", m, rec.Code)
		}
	}
}

// Linking replaces the other ways of signing in: the other sessions end, the password, a reset code, a passkey and
// the password step-up are refused; SSO signs in and confirms instead. An unknown subject is refused.
func TestSSOLinkReplacesOtherLogins(t *testing.T) {
	h := newHarness(t, nil, fast)
	h.completeSetup()
	p := ssotest.New(t)
	k := h.registerPasskey("Laptop")
	h.enableSSO(p)
	if m := decode(h.do("GET", "/api/v1/account", nil)); m["sso"] == nil {
		t.Fatalf("account %v", m)
	}

	// A second browser, signed in with the password.
	a := h.browser()
	h.use([3]string{})
	h.signInAdmin()
	other := h.browser()
	h.use(a)

	rec, f := h.ssoRound(p, "/api/v1/account/sso/link", "alice-sub")
	if rec.Code != http.StatusOK || f.Purpose != "link" || f.ReturnTo != "/account" || f.Session == nil || f.Session.AuthMethod != "sso" {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	if action, target, details := lastAudit(t, h); action != "user.sso.link" || target != "admin" || details["result"] != "ok" {
		t.Errorf("audit %s %s %v", action, target, details)
	}
	if m := decode(h.do("GET", "/api/v1/session", nil)); m["authMethod"] != "sso" {
		t.Errorf("this browser %v", m)
	}
	var acct AccountInfo
	h.json(h.do("GET", "/api/v1/account", nil), &acct)
	if acct.SSO == nil || !acct.SSO.Linked || !acct.SSO.Active {
		t.Errorf("account %+v", acct.SSO)
	}
	sso := h.browser()
	h.use(other)
	if rec := h.do("GET", "/api/v1/session", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("the password session lives on: %d", rec.Code)
	}

	// The password: refused, said only after the right one.
	h.use([3]string{})
	if rec := h.do("POST", "/api/v1/auth/login", map[string]any{"username": "admin", "password": adminPassword}); rec.Code != http.StatusForbidden || decode(rec)["error"] != "sso_required" || h.cookie != "" {
		t.Errorf("password: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do("POST", "/api/v1/auth/login", map[string]any{"username": "admin", "password": "wrong"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("a wrong password: %d %s", rec.Code, rec.Body)
	}
	// A passkey.
	k.cred.Counter = 5
	if code := h.assert(k, k.rp, "/api/v1/auth/passkey/begin", "/api/v1/auth/passkey/finish"); code != http.StatusForbidden || h.cookie != "" {
		t.Errorf("passkey: %d", code)
	}
	// A reset code (`mtxui reset-password`): refused, and it stays unused.
	admin, _ := h.st.UserByName(context.Background(), "admin")
	code, _, err := IssueJoinCode(context.Background(), h.st, admin, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if rec := h.do("POST", "/api/v1/join", map[string]any{"code": code, "password": "a brand new password"}); rec.Code != http.StatusForbidden || h.cookie != "" {
		t.Errorf("reset code: %d %s", rec.Code, rec.Body)
	}

	// SSO signs in; an unknown subject does not.
	rec, f = h.ssoRound(p, "/api/v1/auth/sso/begin", "alice-sub")
	if rec.Code != http.StatusOK || f.Purpose != "login" || f.Session == nil || f.Session.User.Username != "admin" || f.Session.AuthMethod != "sso" {
		t.Fatalf("SSO sign-in: %d %s", rec.Code, rec.Body)
	}
	if action, _, details := lastAudit(t, h); action != "auth.login" || details["with"] != "sso" || details["result"] != "ok" {
		t.Errorf("audit %s %v", action, details)
	}
	h.use([3]string{})
	if rec, _ := h.ssoRound(p, "/api/v1/auth/sso/begin", "mallory-sub"); rec.Code != http.StatusUnauthorized || decode(rec)["error"] != "sso_unknown" || h.cookie != "" {
		t.Errorf("unknown subject: %d %s", rec.Code, rec.Body)
	}
	if n, _ := h.st.Users(context.Background()); len(n) != 1 {
		t.Errorf("SSO created someone: %d users", len(n))
	}

	// "Confirm it's you": not with the password, with SSO (asking the provider to authenticate afresh), and only as
	// the linked subject.
	h.use(sso)
	h.ageSessions(admin.ID)
	if rec := h.do("POST", "/api/v1/auth/step-up", map[string]any{"password": adminPassword}); rec.Code != http.StatusForbidden || decode(rec)["error"] != "sso_required" {
		t.Errorf("password step-up: %d %s", rec.Code, rec.Body)
	}
	if rec, _ := h.ssoRound(p, "/api/v1/auth/step-up/sso", "mallory-sub"); rec.Code != http.StatusUnauthorized {
		t.Errorf("step-up as someone else: %d %s", rec.Code, rec.Body)
	}
	rec, f = h.ssoRound(p, "/api/v1/auth/step-up/sso", "alice-sub")
	if rec.Code != http.StatusOK || f.Purpose != "step-up" || f.VerifiedAt == nil {
		t.Fatalf("SSO step-up: %d %s", rec.Code, rec.Body)
	}
	last := p.Requests[len(p.Requests)-1]
	if last.Get("prompt") != "login" || last.Get("max_age") != "0" {
		t.Errorf("step-up request %v", last)
	}
	if rec := h.do("POST", "/api/v1/users", map[string]any{"username": "bob", "role": "viewer"}); rec.Code != http.StatusCreated {
		t.Errorf("after SSO step-up: %d %s", rec.Code, rec.Body)
	}
	// Linking never deleted anything: the passkey is still there.
	if keys, _ := h.st.Passkeys(context.Background(), admin.ID); len(keys) != 1 {
		t.Errorf("passkeys %d", len(keys))
	}
}

// The flow is bound: to the browser that started it (a callback link handed to someone else does nothing), to the
// session for linking, and it works once.
func TestSSOFlowBinding(t *testing.T) {
	h := newHarness(t, nil, fast)
	h.completeSetup()
	p := ssotest.New(t)
	h.enableSSO(p)
	victim := h.browser()

	// The attacker starts a link of their own account... (here: a login flow in their browser)
	h.use([3]string{})
	code, state, err := p.SignIn(h.ssoBegin("/api/v1/auth/sso/begin", "/"), "alice-sub")
	if err != nil {
		t.Fatal(err)
	}
	attacker := h.browser()
	// ...and the victim's browser opens the callback.
	h.use(victim)
	if rec := h.do("POST", "/api/v1/auth/sso/finish", map[string]any{"state": state, "code": code}); rec.Code != http.StatusBadRequest || decode(rec)["error"] != "sso_state" {
		t.Errorf("another browser's callback: %d %s", rec.Code, rec.Body)
	}
	if p.TokenCalls != 0 {
		t.Error("the code was redeemed for another browser")
	}
	// A link started in one session cannot be finished in another, even in the same browser.
	linkCode, linkState, err := p.SignIn(h.ssoBegin("/api/v1/account/sso/link", "/"), "alice-sub")
	if err != nil {
		t.Fatal(err)
	}
	flowCookie := h.ssoFlow
	h.use([3]string{})
	h.signInAdmin()
	h.ssoFlow = flowCookie
	if rec := h.do("POST", "/api/v1/auth/sso/finish", map[string]any{"state": linkState, "code": linkCode}); rec.Code != http.StatusBadRequest {
		t.Errorf("another session: %d %s", rec.Code, rec.Body)
	}
	if _, err := h.st.SSOLinkOf(context.Background(), h.me().ID); err == nil {
		t.Error("linked from another session")
	}

	// The browser that started it may finish it once; then the state is spent. (alice-sub is not linked: refused, but
	// the state is used up all the same.)
	h.use(attacker)
	if rec := h.do("POST", "/api/v1/auth/sso/finish", map[string]any{"state": state, "code": code}); rec.Code != http.StatusUnauthorized {
		t.Errorf("own browser: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do("POST", "/api/v1/auth/sso/finish", map[string]any{"state": state, "code": code}); rec.Code != http.StatusBadRequest {
		t.Errorf("replayed: %d %s", rec.Code, rec.Body)
	}
	// The provider's own refusal ends the flow without a token request.
	_, state2, _ := p.SignIn(h.ssoBegin("/api/v1/auth/sso/begin", "/"), "alice-sub")
	calls := p.TokenCalls
	if rec := h.do("POST", "/api/v1/auth/sso/finish", map[string]any{"state": state2, "error": "access_denied"}); rec.Code != http.StatusUnauthorized || p.TokenCalls != calls {
		t.Errorf("provider error: %d %s", rec.Code, rec.Body)
	}
	// Coming back is only ever to a path in the UI.
	for in, want := range map[string]string{
		"/streams/1": "/streams/1", "https://evil.example/": "/", "//evil.example": "/",
		"/\\evil.example": "/", "": "/", "/sso/callback?x": "/",
	} {
		if got := safeReturn(in); got != want {
			t.Errorf("safeReturn(%q) = %q", in, got)
		}
	}
	// Nothing secret in the URL the browser is sent to but the protocol's own state, nonce and challenge.
	u, _ := url.Parse(h.ssoBegin("/api/v1/auth/sso/begin", "/"))
	for k := range u.Query() {
		switch k {
		case "client_id", "redirect_uri", "response_type", "scope", "state", "nonce", "code_challenge", "code_challenge_method":
		default:
			t.Errorf("unexpected parameter %s", k)
		}
	}
}

// Anti-lockout and break-glass: links count only under the settings they were made with and while SSO is on; a
// change detaches them (stored passwords work again) until people link afresh; switching SSO off (`mtxui sso disable`)
// does the same; saving it on again ends the password sessions of the linked. A subject links to one person.
// Admins unlink people; people unlink themselves.
func TestSSODetachAndUnlink(t *testing.T) {
	h := newHarness(t, nil, fast)
	h.completeSetup()
	p := ssotest.New(t)
	h.enableSSO(p)
	bobID, bob := h.join("bob", "viewer")
	_, carol := h.join("carol", "viewer")
	admin := h.browser()
	h.use([3]string{bob[0], bob[1], ""})
	if rec, _ := h.ssoRound(p, "/api/v1/account/sso/link", "bob-sub"); rec.Code != http.StatusOK {
		t.Fatalf("bob links: %d %s", rec.Code, rec.Body)
	}
	bobSSO := h.browser()
	// carol cannot take bob's subject.
	h.use([3]string{carol[0], carol[1], ""})
	if rec, _ := h.ssoRound(p, "/api/v1/account/sso/link", "bob-sub"); rec.Code != http.StatusConflict {
		t.Errorf("a taken subject: %d %s", rec.Code, rec.Body)
	}
	login := func(user, pw string) int {
		keep := h.browser()
		defer h.use(keep)
		h.use([3]string{})
		return h.do("POST", "/api/v1/auth/login", map[string]any{"username": user, "password": pw}).Code
	}
	if code := login("bob", "bob watches a lot"); code != http.StatusForbidden {
		t.Errorf("bob's password while linked: %d", code)
	}

	// Another client id detaches the links: bob's password works again; the People page says so.
	h.use(admin)
	rec := h.do("PUT", "/api/v1/sso", map[string]any{"issuer": p.Issuer, "clientId": "another-client", "enabled": true})
	var s SSOSettings
	h.json(rec, &s)
	if rec.Code != http.StatusOK || s.Linked != 0 || s.Detached != 1 {
		t.Errorf("detached: %d %+v", rec.Code, s)
	}
	if code := login("bob", "bob watches a lot"); code != http.StatusOK {
		t.Errorf("bob's password while detached: %d", code)
	}
	var people []Person
	h.json(h.do("GET", "/api/v1/users", nil), &people)
	for _, pp := range people {
		if want := map[string]string{"bob": "detached"}[pp.Username]; pp.SSO != want {
			t.Errorf("%s: sso %q", pp.Username, pp.SSO)
		}
	}
	// Back to the client it was made with: the link counts again, and bob's password sessions end.
	h.use([3]string{})
	if code := login("bob", "bob watches a lot"); code != http.StatusOK {
		t.Fatal(code)
	}
	h.use([3]string{})
	h.do("POST", "/api/v1/auth/login", map[string]any{"username": "bob", "password": "bob watches a lot"})
	bobPassword := h.browser()
	h.use(admin)
	h.enableSSO(p)
	h.use(bobPassword)
	if rec := h.do("GET", "/api/v1/session", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("bob's password session after SSO came back: %d", rec.Code)
	}
	h.use(bobSSO)
	if rec := h.do("GET", "/api/v1/session", nil); rec.Code != http.StatusOK {
		t.Errorf("bob's SSO session: %d", rec.Code)
	}

	// Break-glass: SSO off (the command's store call); every stored password works; the link stays.
	if was, err := h.st.DisableSSO(context.Background()); err != nil || !was {
		t.Fatal(was, err)
	}
	if code := login("bob", "bob watches a lot"); code != http.StatusOK {
		t.Errorf("bob after sso disable: %d", code)
	}
	if m := decode(h.do("GET", "/api/v1/setup", nil)); m["sso"] != nil {
		t.Errorf("setup status %v", m)
	}
	if _, err := h.st.SSOLinkOf(context.Background(), bobID); err != nil {
		t.Errorf("the link went: %v", err)
	}

	// An admin unlinks bob (People, under "Confirm it's you"); audited.
	h.use(admin)
	h.enableSSO(p)
	if rec := h.do("DELETE", "/api/v1/users/"+strconv.FormatInt(bobID, 10)+"/sso", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink: %d %s", rec.Code, rec.Body)
	}
	if action, target, _ := lastAudit(t, h); action != "user.sso.unlink" || target != "bob" {
		t.Errorf("audit %s %s", action, target)
	}
	if rec := h.do("DELETE", "/api/v1/users/"+strconv.FormatInt(bobID, 10)+"/sso", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unlinking twice: %d", rec.Code)
	}
	if code := login("bob", "bob watches a lot"); code != http.StatusOK {
		t.Errorf("bob after unlink: %d", code)
	}

	// People unlink themselves.
	h.use([3]string{carol[0], carol[1], ""})
	if rec, _ := h.ssoRound(p, "/api/v1/account/sso/link", "carol-sub"); rec.Code != http.StatusOK {
		t.Fatalf("carol links: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do("DELETE", "/api/v1/account/sso", nil); rec.Code != http.StatusNoContent {
		t.Errorf("self unlink: %d %s", rec.Code, rec.Body)
	}
	if code := login("carol", "carol watches a lot"); code != http.StatusOK {
		t.Errorf("carol after unlinking: %d", code)
	}
	var links []store.SSOLink
	links, _ = h.st.SSOLinks(context.Background())
	if len(links) != 0 {
		t.Errorf("links left %+v", links)
	}
}
