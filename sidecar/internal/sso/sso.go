// Package sso signs people in with an OpenID Connect provider (D15): a public client using the authorization code
// flow with PKCE (S256), no client secret. Every request to the provider (discovery, its keys, the token exchange)
// dials through netguard, checked again on each connection and redirect, so a provider's address cannot be turned
// against the stack or a metadata service; plain http is accepted only for a provider on a private network.
package sso

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"mtxui/internal/netguard"
)

// Limits on what the provider may send and how long it may take.
const (
	maxBody      = 1 << 20 // discovery, keys and token answers are a few KiB
	fetchTimeout = 10 * time.Second
	maxRedirects = 3
	// providerTTL is how long a fetched discovery document is reused; a failed fetch is not kept.
	providerTTL = time.Hour
	// MaxIssuerLen and MaxClientIDLen bound the settings.
	MaxIssuerLen   = 512
	MaxClientIDLen = 256
)

// Client talks to the configured provider.
type Client struct {
	guard    Resolver
	http     *http.Client
	redirect string // the callback URL registered at the provider: PUBLIC_URL + /sso/callback

	mu     sync.Mutex
	cached map[string]cachedProvider // by issuer
}

type cachedProvider struct {
	p   *oidc.Provider
	at  time.Time
	err error
}

// Resolver resolves a host to addresses it has checked (netguard.Guard.Resolve).
type Resolver interface {
	Resolve(ctx context.Context, host string) ([]netip.Addr, error)
}

var _ Resolver = (*netguard.Guard)(nil)

// New returns a client whose callback is publicOrigin + "/sso/callback". guard is netguard's Guard; tests pass one that
// lets them reach a provider on loopback.
func New(guard Resolver, publicOrigin string) *Client {
	c := &Client{guard: guard, redirect: strings.TrimSuffix(publicOrigin, "/") + "/sso/callback", cached: map[string]cachedProvider{}}
	c.http = c.newHTTPClient()
	return c
}

// RedirectURL is the callback URL to register at the provider.
func (c *Client) RedirectURL() string { return c.redirect }

func (c *Client) newHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy: nil, // never through a proxy from the environment: the guard checks the address actually dialled
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			addrs, err := c.guard.Resolve(ctx, host)
			if err != nil {
				return nil, err
			}
			var last error
			for _, a := range addrs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.String(), port))
				if err == nil {
					return conn, nil
				}
				last = err
			}
			return nil, last
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: fetchTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: limitBody{tr},
		Timeout:   fetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("redirected from https to http")
			}
			return nil
		},
	}
}

// limitBody caps every answer's body.
type limitBody struct{ next http.RoundTripper }

func (l limitBody) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = &capped{ReadCloser: resp.Body, left: maxBody}
	return resp, nil
}

type capped struct {
	io.ReadCloser
	left int64
}

func (c *capped) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("the provider's answer is too large")
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.ReadCloser.Read(p)
	c.left -= int64(n)
	return n, err
}

// CheckIssuer vets an issuer URL as typed by an admin: an absolute https URL (http only to a private address), no
// user info, query or fragment, at an address netguard allows.
func (c *Client) CheckIssuer(ctx context.Context, issuer string) error {
	if issuer == "" || len(issuer) > MaxIssuerLen {
		return errors.New("enter the issuer URL")
	}
	u, err := url.Parse(issuer)
	if err != nil || !u.IsAbs() || u.Host == "" || u.Opaque != "" {
		return errors.New("the issuer must be an absolute URL, such as https://id.example.com")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(issuer, "#") || strings.Contains(issuer, "?") {
		return errors.New("the issuer URL must not contain a user name, query or fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		addrs, err := c.guard.Resolve(ctx, u.Hostname())
		if err != nil {
			return err
		}
		for _, a := range addrs {
			if !private(a) {
				return errors.New("the issuer must use https (plain http only for a provider on a private network)")
			}
		}
	default:
		return errors.New("the issuer must be an https URL")
	}
	_, err = c.guard.Resolve(ctx, u.Hostname())
	return err
}

// private reports a LAN address. Loopback counts too, though netguard refuses it before this is asked in the
// sidecar; tests reach their provider there.
func private(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsPrivate() || a.IsLoopback()
}

// Discover fetches (or reuses) the provider's discovery document and checks that it names this issuer.
func (c *Client) Discover(ctx context.Context, issuer string) (*oidc.Provider, error) {
	c.mu.Lock()
	if e, ok := c.cached[issuer]; ok && e.err == nil && time.Since(e.at) < providerTTL {
		c.mu.Unlock()
		return e.p, nil
	}
	c.mu.Unlock()
	if err := c.CheckIssuer(ctx, issuer); err != nil {
		return nil, err
	}
	// The provider keeps this context for fetching its keys later: it must outlive the request, and carry the
	// guarded client.
	pctx := oidc.ClientContext(context.WithoutCancel(ctx), c.http)
	fctx, cancel := context.WithTimeout(pctx, fetchTimeout)
	defer cancel()
	p, err := oidc.NewProvider(fctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("the provider's discovery document: %w", err)
	}
	// NewProvider ties the key set to the context it was given, which is cancelled when this returns; rebuild the
	// provider from its document with the long-lived context instead.
	var doc struct {
		Issuer        string   `json:"issuer"`
		AuthURL       string   `json:"authorization_endpoint"`
		TokenURL      string   `json:"token_endpoint"`
		DeviceAuthURL string   `json:"device_authorization_endpoint"`
		UserInfoURL   string   `json:"userinfo_endpoint"`
		JWKSURL       string   `json:"jwks_uri"`
		Algorithms    []string `json:"id_token_signing_alg_values_supported"`
		PKCEMethods   []string `json:"code_challenge_methods_supported"`
	}
	if err := p.Claims(&doc); err != nil {
		return nil, fmt.Errorf("the provider's discovery document: %w", err)
	}
	if doc.AuthURL == "" || doc.TokenURL == "" || doc.JWKSURL == "" {
		return nil, errors.New("the provider's discovery document lacks an endpoint")
	}
	if len(doc.PKCEMethods) > 0 && !contains(doc.PKCEMethods, "S256") {
		return nil, errors.New("the provider does not support PKCE with S256")
	}
	p = (&oidc.ProviderConfig{
		IssuerURL: doc.Issuer, AuthURL: doc.AuthURL, TokenURL: doc.TokenURL, DeviceAuthURL: doc.DeviceAuthURL,
		UserInfoURL: doc.UserInfoURL, JWKSURL: doc.JWKSURL, Algorithms: doc.Algorithms,
	}).NewProvider(pctx)
	c.mu.Lock()
	c.cached[issuer] = cachedProvider{p: p, at: time.Now()}
	c.mu.Unlock()
	return p, nil
}

// Forget drops what was fetched about an issuer (its settings changed).
func (c *Client) Forget(issuer string) {
	c.mu.Lock()
	delete(c.cached, issuer)
	c.mu.Unlock()
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// Flow is what a sign-in keeps between the redirect to the provider and the callback. None of it may be logged; only
// State and the PKCE challenge (derived from Verifier) and Nonce travel, in the provider's own URL.
type Flow struct {
	State    string
	Nonce    string
	Verifier string
}

// NewFlow makes a flow's random values.
func NewFlow() (Flow, error) {
	var f Flow
	for _, p := range []*string{&f.State, &f.Nonce} {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return Flow{}, err
		}
		*p = base64.RawURLEncoding.EncodeToString(b)
	}
	f.Verifier = oauth2.GenerateVerifier()
	return f, nil
}

func (c *Client) oauth(p *oidc.Provider, clientID string, scopes ...string) *oauth2.Config {
	ep := p.Endpoint()
	ep.AuthStyle = oauth2.AuthStyleInParams // a public client: client_id in the body, no secret
	return &oauth2.Config{ClientID: clientID, Endpoint: ep, RedirectURL: c.redirect, Scopes: append([]string{oidc.ScopeOpenID}, scopes...)}
}

// AuthOptions are a sign-in's extras.
type AuthOptions struct {
	// Fresh asks the provider to authenticate again even if it has a session (prompt=login, max_age=0), for
	// "Confirm it's you".
	Fresh bool
	// Profile also asks for the profile and email scopes, so the ID token names the person (automatic registration).
	Profile bool
}

// AuthURL is where the browser goes to sign in.
func (c *Client) AuthURL(ctx context.Context, issuer, clientID string, f Flow, o AuthOptions) (string, error) {
	p, err := c.Discover(ctx, issuer)
	if err != nil {
		return "", err
	}
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(f.Verifier), oidc.Nonce(f.Nonce)}
	if o.Fresh {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	}
	var scopes []string
	if o.Profile {
		scopes = []string{"profile", "email"}
	}
	return c.oauth(p, clientID, scopes...).AuthCodeURL(f.State, opts...), nil
}

// Identity is who the provider says signed in.
type Identity struct {
	Issuer   string
	Subject  string
	AuthTime time.Time // zero when the provider did not say
	// Username and Email are the ID token's preferred_username and email claims, when the provider sent them. They
	// only name a new account (automatic registration); they never identify anyone.
	Username string
	Email    string
}

// Exchange trades the callback's code for an ID token, with the flow's PKCE verifier, and verifies the token: its
// signature against the provider's keys, issuer, audience (this client), expiry and the flow's nonce.
func (c *Client) Exchange(ctx context.Context, issuer, clientID string, f Flow, code string) (Identity, error) {
	p, err := c.Discover(ctx, issuer)
	if err != nil {
		return Identity{}, err
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, c.http), fetchTimeout)
	defer cancel()
	tok, err := c.oauth(p, clientID).Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return Identity{}, fmt.Errorf("the provider refused the code: %w", redactOAuthError(err))
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		return Identity{}, errors.New("the provider sent no ID token")
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: clientID}).Verify(ctx, raw)
	if err != nil {
		return Identity{}, fmt.Errorf("the ID token: %w", err)
	}
	if idt.Nonce == "" || idt.Nonce != f.Nonce {
		return Identity{}, errors.New("the ID token's nonce does not match this sign-in")
	}
	if idt.Subject == "" || len(idt.Subject) > 255 {
		return Identity{}, errors.New("the ID token has no usable subject")
	}
	var claims struct {
		AuthTime int64  `json:"auth_time"`
		Username string `json:"preferred_username"`
		Email    string `json:"email"`
	}
	_ = idt.Claims(&claims)
	id := Identity{Issuer: issuer, Subject: idt.Subject, Username: claims.Username, Email: claims.Email}
	if claims.AuthTime > 0 {
		id.AuthTime = time.Unix(claims.AuthTime, 0)
	}
	return id, nil
}

// redactOAuthError keeps the provider's error code and drops the rest: oauth2's RetrieveError carries the whole
// response body, which a provider could fill with anything.
func redactOAuthError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		if re.ErrorCode != "" {
			return fmt.Errorf("%s", re.ErrorCode)
		}
		if re.Response != nil {
			return fmt.Errorf("status %d", re.Response.StatusCode)
		}
	}
	return err
}
