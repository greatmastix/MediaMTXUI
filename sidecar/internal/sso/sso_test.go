package sso_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"mtxui/internal/netguard"
	"mtxui/internal/sso"
	"mtxui/internal/sso/ssotest"
)

// The issuer an admin types: https (http only on a private network), no user info, query or fragment, and at an
// address netguard allows.
func TestCheckIssuer(t *testing.T) {
	c := sso.New(netguard.New(netip.MustParsePrefix("172.29.42.0/24")), "https://mtx.example.com")
	ctx := context.Background()
	for _, tc := range []struct {
		issuer string
		ok     bool
	}{
		{"https://203.0.113.9", true},
		{"https://203.0.113.9/application/o/mtx/", true},
		{"http://192.168.1.20:5556/dex", true}, // a LAN provider over plain http
		{"http://203.0.113.9", false},          // plain http on the internet
		{"https://127.0.0.1", false},           // loopback
		{"https://localhost", false},
		{"https://169.254.169.254", false},     // cloud metadata
		{"https://172.29.42.5", false},         // the stack's own network
		{"https://user:pw@203.0.113.9", false}, // user info
		{"https://203.0.113.9/?a=b", false},    // query
		{"https://203.0.113.9/#x", false},      // fragment
		{"ftp://203.0.113.9", false},           // scheme
		{"203.0.113.9", false},                 // not absolute
		{"", false},
		{"https://" + strings.Repeat("a", 600) + ".example", false},
	} {
		err := c.CheckIssuer(ctx, tc.issuer)
		if (err == nil) != tc.ok {
			t.Errorf("%q: %v", tc.issuer, err)
		}
	}
}

func begin(t *testing.T, c *sso.Client, p *ssotest.Provider, fresh bool) (sso.Flow, string) {
	t.Helper()
	f, err := sso.NewFlow()
	if err != nil {
		t.Fatal(err)
	}
	u, err := c.AuthURL(context.Background(), p.Issuer, p.ClientID, f, sso.AuthOptions{Fresh: fresh})
	if err != nil {
		t.Fatal(err)
	}
	return f, u
}

// The round trip: the authorization URL carries state, nonce and an S256 challenge (never the verifier), and the
// code turns into the subject only with the flow's verifier and nonce, once.
func TestRoundTrip(t *testing.T) {
	p := ssotest.New(t)
	c := sso.New(ssotest.Loopback{}, "https://mtx.example.com/")
	if c.RedirectURL() != "https://mtx.example.com/sso/callback" {
		t.Errorf("redirect %s", c.RedirectURL())
	}
	f, authURL := begin(t, c, p, false)
	u, _ := url.Parse(authURL)
	q := u.Query()
	if q.Get("state") != f.State || q.Get("nonce") != f.Nonce || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" || q.Get("redirect_uri") != c.RedirectURL() || q.Get("prompt") != "" {
		t.Errorf("authorization request %v", q)
	}
	if strings.Contains(authURL, f.Verifier) {
		t.Error("the verifier is in the URL")
	}
	code, state, err := p.SignIn(authURL, "alice-sub")
	if err != nil || state != f.State {
		t.Fatalf("sign-in %v %q", err, state)
	}
	id, err := c.Exchange(context.Background(), p.Issuer, p.ClientID, f, code)
	if err != nil || id.Subject != "alice-sub" || id.Issuer != p.Issuer || id.AuthTime.IsZero() {
		t.Fatalf("exchange %+v %v", id, err)
	}
	if _, err := c.Exchange(context.Background(), p.Issuer, p.ClientID, f, code); err == nil {
		t.Error("a code worked twice")
	}

	// "Confirm it's you" asks the provider to authenticate again.
	_, authURL = begin(t, c, p, true)
	u, _ = url.Parse(authURL)
	if u.Query().Get("prompt") != "login" || u.Query().Get("max_age") != "0" {
		t.Errorf("fresh %v", u.Query())
	}
}

// Every way an answer can be wrong is refused.
func TestExchangeRefusals(t *testing.T) {
	cases := map[string]func(p *ssotest.Provider, f *sso.Flow){
		"wrong verifier": func(_ *ssotest.Provider, f *sso.Flow) { f.Verifier = strings.Repeat("x", 43) },
		"wrong nonce":    func(p *ssotest.Provider, _ *sso.Flow) { p.WrongNonce = true },
		"wrong audience": func(p *ssotest.Provider, _ *sso.Flow) { p.WrongAudience = true },
		"wrong issuer":   func(p *ssotest.Provider, _ *sso.Flow) { p.WrongIssuer = true },
		"expired":        func(p *ssotest.Provider, _ *sso.Flow) { p.Expired = true },
		"unknown key":    func(p *ssotest.Provider, _ *sso.Flow) { p.OtherKey = true },
		"another flow's nonce": func(_ *ssotest.Provider, f *sso.Flow) {
			other, _ := sso.NewFlow()
			f.Nonce = other.Nonce
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			p := ssotest.New(t)
			c := sso.New(ssotest.Loopback{}, "https://mtx.example.com")
			f, authURL := begin(t, c, p, false)
			code, _, err := p.SignIn(authURL, "alice-sub")
			if err != nil {
				t.Fatal(err)
			}
			spoil(p, &f)
			if id, err := c.Exchange(context.Background(), p.Issuer, p.ClientID, f, code); err == nil {
				t.Errorf("accepted %+v", id)
			}
		})
	}
}

// resolver maps test host names to loopback, and refuses the rest, as netguard would refuse a blocked address.
type resolver map[string]bool

func (r resolver) Resolve(_ context.Context, host string) ([]netip.Addr, error) {
	if r[host] {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	return nil, errors.New(host + " is refused")
}

// Every connection, redirects included, dials only what the guard allows; answers are size-capped.
func TestGuardedFetches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect/.well-known/openid-configuration":
			http.Redirect(w, r, "http://metadata.test"+r.URL.Path, http.StatusFound)
		case "/huge/.well-known/openid-configuration":
			// A valid document for this issuer, padded past the cap.
			iss := "http://" + r.Host + "/huge"
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + iss + `","authorization_endpoint":"` + iss + `/a","token_endpoint":"` + iss +
				`/t","jwks_uri":"` + iss + `/k","pad":"` + strings.Repeat("a", 2<<20) + `"}`))
		case "/small/.well-known/openid-configuration":
			iss := "http://" + r.Host + "/small"
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + iss + `","authorization_endpoint":"` + iss + `/a","token_endpoint":"` + iss +
				`/t","jwks_uri":"` + iss + `/k","pad":"` + strings.Repeat("a", 1000) + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	c := sso.New(resolver{"idp.test": true}, "https://mtx.example.com")
	for _, issuer := range []string{"http://idp.test" + port + "/redirect", "http://idp.test" + port + "/huge", "http://elsewhere.test" + port} {
		if _, err := c.Discover(context.Background(), issuer); err == nil {
			t.Errorf("%s: discovered", issuer)
		}
	}
	// The same document, small, is fine: the refusals above are the guard's and the cap's.
	if _, err := c.Discover(context.Background(), "http://idp.test"+port+"/small"); err != nil {
		t.Errorf("small: %v", err)
	}
}
