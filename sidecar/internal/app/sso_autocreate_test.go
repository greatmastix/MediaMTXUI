package app

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"mtxui/internal/sso"
	"mtxui/internal/sso/ssotest"
	"mtxui/internal/store"
)

// Automatic registration (D16): off by default; when on, a first sign-in by an unknown subject creates an account
// with the chosen role (never admin), named from the provider without ever joining an existing account, and later
// sign-ins use it. Only sign-ins ask the provider for the profile and email scopes.
func TestSSOAutoCreate(t *testing.T) {
	h := newHarness(t, nil, fast)
	h.completeSetup()
	p := ssotest.New(t)
	p.Profiles["admin-sub"] = ssotest.Profile{Username: "admin", Email: "admin@example.com"}
	p.Profiles["mike-sub"] = ssotest.Profile{Email: "Mike Smith+tv@example.com"}
	s := h.enableSSO(p)
	if s.AutoCreate || s.AutoRole != "streamer" {
		t.Errorf("defaults %+v", s)
	}
	admin := h.browser()

	// Off: an unknown subject is refused, and the provider was not asked for more than openid.
	h.use([3]string{})
	if rec, _ := h.ssoRound(p, "/api/v1/auth/sso/begin", "admin-sub"); rec.Code != http.StatusUnauthorized || decode(rec)["error"] != "sso_unknown" {
		t.Errorf("off: %d %s", rec.Code, rec.Body)
	}
	if scope := p.Requests[len(p.Requests)-1].Get("scope"); scope != "openid" {
		t.Errorf("scope while off %q", scope)
	}

	// The role: never admin; saving is audited.
	h.use(admin)
	on := map[string]any{"issuer": p.Issuer, "clientId": p.ClientID, "enabled": true, "autoCreate": true, "autoRole": "admin"}
	if rec := h.do("PUT", "/api/v1/sso", on); rec.Code != http.StatusBadRequest {
		t.Errorf("admin role: %d %s", rec.Code, rec.Body)
	}
	on["autoRole"] = "nobody"
	if rec := h.do("PUT", "/api/v1/sso", on); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown role: %d %s", rec.Code, rec.Body)
	}
	delete(on, "autoRole") // empty means streamer
	if rec := h.do("PUT", "/api/v1/sso", on); rec.Code != http.StatusOK || decode(rec)["autoRole"] != "streamer" {
		t.Fatalf("switching on: %d %s", rec.Code, rec.Body)
	}
	if action, _, details := lastAudit(t, h); action != "sso.settings" || details["to"].(map[string]any)["autoCreate"] != true ||
		details["to"].(map[string]any)["autoRole"] != "streamer" || details["from"].(map[string]any)["autoCreate"] != false {
		t.Errorf("audit %s %v", action, details)
	}

	// Someone whose provider username is "admin" gets a new streamer account "admin-2", never the admin's.
	h.use([3]string{})
	rec, f := h.ssoRound(p, "/api/v1/auth/sso/begin", "admin-sub")
	if rec.Code != http.StatusOK || f.Session == nil || f.Session.User.Username != "admin-2" || f.Session.User.Role != "streamer" || f.Session.AuthMethod != "sso" {
		t.Fatalf("first sign-in: %d %s", rec.Code, rec.Body)
	}
	if scope := p.Requests[len(p.Requests)-1].Get("scope"); scope != "openid profile email" {
		t.Errorf("scope %q", scope)
	}
	if action, target, details := lastAudit(t, h); action != "auth.login" || target != "admin-2" || details["created"] != true ||
		details["role"] != "streamer" || details["result"] != "ok" {
		t.Errorf("audit %s %s %v", action, target, details)
	}
	// Step-up never asks for the profile.
	u, err := url.Parse(h.ssoBegin("/api/v1/auth/step-up/sso", "/"))
	if err != nil || u.Query().Get("scope") != "openid" {
		t.Errorf("step-up %v %v", u, err)
	}
	if rec := h.do("GET", "/api/v1/users", nil); rec.Code != http.StatusForbidden {
		t.Errorf("the new streamer sees People: %d", rec.Code)
	}

	// The second sign-in uses the same account.
	h.use([3]string{})
	if rec, f := h.ssoRound(p, "/api/v1/auth/sso/begin", "admin-sub"); rec.Code != http.StatusOK || f.Session.User.Username != "admin-2" {
		t.Errorf("second sign-in: %d %s", rec.Code, rec.Body)
	}
	users, _ := h.st.Users(context.Background())
	if len(users) != 2 {
		t.Errorf("%d users", len(users))
	}

	// A name from the email, made valid; the admin's account is untouched and still signs in with its password.
	if rec, f := h.ssoRound(p, "/api/v1/auth/sso/begin", "mike-sub"); rec.Code != http.StatusOK || f.Session.User.Username != "Mike-Smith-tv" {
		t.Errorf("from the email: %d %s", rec.Code, rec.Body)
	}
	if rec, f := h.ssoRound(p, "/api/v1/auth/sso/begin", "anonymous-sub"); rec.Code != http.StatusOK || f.Session.User.Username != "sso-user" {
		t.Errorf("no name: %d %s", rec.Code, rec.Body)
	}
	h.use([3]string{})
	if rec := h.do("POST", "/api/v1/auth/login", map[string]any{"username": "admin", "password": adminPassword}); rec.Code != http.StatusOK {
		t.Errorf("the admin's password: %d %s", rec.Code, rec.Body)
	}

	// People: the new account signs in with SSO, it is not waiting to join; the admin changes its role as usual.
	h.use(admin)
	var people []Person
	h.json(h.do("GET", "/api/v1/users", nil), &people)
	var id int64
	for _, pp := range people {
		if pp.Username == "admin-2" {
			id = pp.ID
			if pp.Pending || pp.SSO != "active" || pp.Role != "streamer" {
				t.Errorf("person %+v", pp)
			}
		}
	}
	if id == 0 {
		t.Fatal("admin-2 not on People")
	}

	// Disabled by an admin: refused, and no second account is made for the subject.
	if rec := h.do("PATCH", "/api/v1/users/"+strconv.FormatInt(id, 10), map[string]any{"disabled": true}); rec.Code != http.StatusNoContent {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body)
	}
	h.use([3]string{})
	if rec, _ := h.ssoRound(p, "/api/v1/auth/sso/begin", "admin-sub"); rec.Code != http.StatusUnauthorized {
		t.Errorf("disabled: %d %s", rec.Code, rec.Body)
	}
	before := len(users)
	users, _ = h.st.Users(context.Background())
	if len(users) != before+2 { // mike and sso-user, nobody new for admin-sub
		t.Errorf("%d users", len(users))
	}

	// A link made under other settings (another client id) belongs to someone here: never a second account.
	h.use(admin)
	if rec := h.do("PUT", "/api/v1/sso", map[string]any{"issuer": p.Issuer, "clientId": "another", "enabled": false, "autoCreate": true}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	if rec := h.do("PUT", "/api/v1/sso", on); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	var mike store.User
	mike, err = h.st.UserByName(context.Background(), "Mike-Smith-tv")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.LinkSSO(context.Background(), store.SSOLink{UserID: mike.ID, Issuer: p.Issuer, ClientID: "old-client", Subject: "mike-sub"}); err != nil {
		t.Fatal(err)
	}
	h.use([3]string{})
	if rec, _ := h.ssoRound(p, "/api/v1/auth/sso/begin", "mike-sub"); rec.Code != http.StatusUnauthorized || decode(rec)["error"] != "sso_unknown" {
		t.Errorf("detached link: %d %s", rec.Code, rec.Body)
	}
	users, _ = h.st.Users(context.Background())
	if len(users) != before+2 {
		t.Errorf("%d users after a detached sign-in", len(users))
	}
}

// ssoUsername names new accounts from the provider's claims; whatever arrives, the result is a valid username.
func TestSSOUsername(t *testing.T) {
	for _, c := range []struct {
		id   sso.Identity
		want string
	}{
		{sso.Identity{Username: "michael"}, "michael"},
		{sso.Identity{Username: "michael", Email: "other@example.com"}, "michael"},
		{sso.Identity{Email: "jane.doe@example.com"}, "jane.doe"},
		{sso.Identity{Username: "Jürgen Müller"}, "J-rgen-M-ller"},
		{sso.Identity{Username: "__x"}, "sso-user"}, // one character left: too short
		{sso.Identity{Username: "../../etc", Email: "@example.com"}, "etc"},
		{sso.Identity{Username: "a-very-long-name-that-goes-on-and-on-and-on"}, "a-very-long-name-that-goes-o"},
		{sso.Identity{Username: "<script>"}, "script"},
		{sso.Identity{}, "sso-user"},
	} {
		if got := ssoUsername(c.id); got != c.want {
			t.Errorf("%+v: %q, want %q", c.id, got, c.want)
		}
	}
}
