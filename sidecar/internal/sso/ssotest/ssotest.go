// Package ssotest is a small OpenID Connect provider for tests: discovery, keys, an authorization endpoint that signs
// in whoever the test names, and a token endpoint that enforces what a real provider does (single-use codes, PKCE S256,
// the client and redirect URI the code was issued to). Knobs make it misbehave for the refusal tests.
package ssotest

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Loopback resolves every host to 127.0.0.1: the sso client's resolver in tests, where the provider listens on
// loopback (which netguard refuses).
type Loopback struct{}

// Resolve implements sso.Resolver.
func (Loopback) Resolve(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
}

// Provider is the mock provider.
type Provider struct {
	Issuer   string
	ClientID string // the only client it knows

	srv *httptest.Server
	key *rsa.PrivateKey

	mu         sync.Mutex
	codes      map[string]grant
	TokenCalls int
	// Knobs: what the next tokens get wrong.
	WrongNonce    bool
	WrongAudience bool
	WrongIssuer   bool
	Expired       bool
	OtherKey      bool // signed with a key the provider does not publish
	// Requests records the authorization requests' query parameters.
	Requests []url.Values
	// Profiles are the people's preferred_username and email claims, by subject; the ID token carries them only
	// when the sign-in asked for the profile and email scopes, as real providers do.
	Profiles map[string]Profile
}

// Profile is what the provider says about a person beyond the subject.
type Profile struct {
	Username string
	Email    string
}

type grant struct {
	clientID, redirect, challenge, method, nonce, subject, scope string
}

// New starts a provider; it stops with the test.
func New(t *testing.T) *Provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{ClientID: "mtxui", key: key, codes: map[string]grant{}, Profiles: map[string]Profile{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	p.srv = httptest.NewServer(mux)
	p.Issuer = p.srv.URL
	t.Cleanup(p.srv.Close)
	return p
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": p.Issuer, "authorization_endpoint": p.Issuer + "/authorize", "token_endpoint": p.Issuer + "/token",
		"jwks_uri": p.Issuer + "/keys", "response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"}, "code_challenge_methods_supported": []string{"S256"},
	})
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	pub := p.key.PublicKey
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
		"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

// authorize signs in the subject in the "login_hint" parameter (the test's stand-in for a person at the provider) and
// redirects to the client's callback.
func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	p.Requests = append(p.Requests, q)
	p.mu.Unlock()
	if q.Get("client_id") != p.ClientID || q.Get("response_type") != "code" || q.Get("redirect_uri") == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := random()
	p.mu.Lock()
	p.codes[code] = grant{
		clientID: q.Get("client_id"), redirect: q.Get("redirect_uri"), challenge: q.Get("code_challenge"),
		method: q.Get("code_challenge_method"), nonce: q.Get("nonce"), subject: q.Get("login_hint"), scope: q.Get("scope"),
	}
	p.mu.Unlock()
	cb, _ := url.Parse(q.Get("redirect_uri"))
	v := url.Values{"code": {code}, "state": {q.Get("state")}}
	cb.RawQuery = v.Encode()
	http.Redirect(w, r, cb.String(), http.StatusFound) //nolint:gosec // a test provider: it redirects where the test asked
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.TokenCalls++
	g, ok := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code")) // single use
	p.mu.Unlock()
	fail := func(code string) { writeJSON(w, http.StatusBadRequest, map[string]string{"error": code}) }
	switch {
	case r.PostForm.Get("grant_type") != "authorization_code" || !ok:
		fail("invalid_grant")
		return
	case r.PostForm.Get("client_id") != g.clientID || r.PostForm.Get("redirect_uri") != g.redirect:
		fail("invalid_client")
		return
	case r.PostForm.Get("client_secret") != "":
		fail("invalid_client") // a public client has no secret
		return
	case g.method != "S256" || g.challenge == "" || s256(r.PostForm.Get("code_verifier")) != g.challenge:
		fail("invalid_grant")
		return
	}
	idt, err := p.IDToken(g.subject, g.nonce, strings.Fields(g.scope)...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": random(), "token_type": "Bearer", "expires_in": 300, "id_token": idt})
}

// IDToken signs an ID token for subject with nonce, as the knobs say, with the profile claims the scopes ask for.
func (p *Provider) IDToken(subject, nonce string, scopes ...string) (string, error) {
	p.mu.Lock()
	wrongNonce, wrongAud, wrongIss, expired, otherKey := p.WrongNonce, p.WrongAudience, p.WrongIssuer, p.Expired, p.OtherKey
	prof := p.Profiles[subject]
	p.mu.Unlock()
	now := time.Now()
	claims := map[string]any{
		"iss": p.Issuer, "sub": subject, "aud": p.ClientID, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"nonce": nonce, "auth_time": now.Unix(),
	}
	if slices.Contains(scopes, "profile") && prof.Username != "" {
		claims["preferred_username"] = prof.Username
	}
	if slices.Contains(scopes, "email") && prof.Email != "" {
		claims["email"] = prof.Email
	}
	if wrongNonce {
		claims["nonce"] = "another"
	}
	if wrongAud {
		claims["aud"] = "someone-else"
	}
	if wrongIss {
		claims["iss"] = "https://evil.example"
	}
	if expired {
		claims["exp"] = now.Add(-time.Hour).Unix()
	}
	key := p.key
	if otherKey {
		var err error
		if key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			return "", err
		}
	}
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	signing := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64(sig), nil
}

// SignIn plays the browser at the provider: it follows authURL with subject signed in, and returns the callback's
// code and state.
func (p *Provider) SignIn(authURL, subject string) (code, state string, err error) {
	u, err := url.Parse(authURL)
	if err != nil {
		return "", "", err
	}
	q := u.Query()
	q.Set("login_hint", subject)
	u.RawQuery = q.Encode()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u.String(), nil)
	if err != nil {
		return "", "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return "", "", fmt.Errorf("authorize: %s", resp.Status)
	}
	cb, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		return "", "", err
	}
	if cb.Query().Get("code") == "" {
		return "", "", errors.New("no code")
	}
	return cb.Query().Get("code"), cb.Query().Get("state"), nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func s256(v string) string {
	sum := sha256.Sum256([]byte(v))
	return b64(sum[:])
}

func random() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return b64(b)
}
