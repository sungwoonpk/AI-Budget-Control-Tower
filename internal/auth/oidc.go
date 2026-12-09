package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// OIDCConfig describes one identity provider (Keycloak in the local stack).
type OIDCConfig struct {
	Issuer string
	// DiscoveryURL is where to fetch the provider's configuration when that differs from the issuer's own address.
	// In the local stack the browser reaches Keycloak at localhost:8081 and the server at keycloak:8080; the issuer
	// in every token is the first, and the server discovers through the second. Empty means use the issuer.
	DiscoveryURL string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	// Secret signs the short-lived cookie that carries state across the redirect. At least 32 bytes.
	Secret []byte
}

// OIDC runs the authorization code flow with PKCE and checks the ID token.
type OIDC struct {
	cfg      oauth2.Config
	verifier *oidc.IDTokenVerifier
	secret   []byte
	now      func() time.Time
}

// stateTTL is how long a person has to finish signing in at the provider.
const stateTTL = 10 * time.Minute

// NewOIDC discovers the provider's endpoints and keys.
func NewOIDC(ctx context.Context, c OIDCConfig, now func() time.Time) (*OIDC, error) {
	if len(c.Secret) < 32 {
		return nil, errors.New("auth: the OIDC state secret must be at least 32 bytes")
	}
	discover := c.Issuer
	if c.DiscoveryURL != "" {
		// The configuration document names the issuer; accept that it is not the address we fetched it from.
		ctx = oidc.InsecureIssuerURLContext(ctx, c.Issuer)
		discover = c.DiscoveryURL
	}
	provider, err := oidc.NewProvider(ctx, discover)
	if err != nil {
		return nil, fmt.Errorf("auth: discover %s: %w", discover, err)
	}
	if now == nil {
		now = time.Now
	}
	return &OIDC{
		cfg: oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Endpoint: provider.Endpoint(),
			RedirectURL: c.RedirectURL, Scopes: []string{oidc.ScopeOpenID, "email", "profile"}},
		verifier: provider.Verifier(&oidc.Config{ClientID: c.ClientID, Now: now}),
		secret:   c.Secret,
		now:      now,
	}, nil
}

type flowState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Expires  int64  `json:"e"`
}

// Start returns the URL to send the browser to and the signed value to keep in a cookie until the callback.
func (o *OIDC) Start() (redirect, cookie string, err error) {
	state, err := newSecret()
	if err != nil {
		return "", "", err
	}
	nonce, err := newSecret()
	if err != nil {
		return "", "", err
	}
	verifier := oauth2.GenerateVerifier()
	redirect = o.cfg.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	raw, err := json.Marshal(flowState{State: state, Nonce: nonce, Verifier: verifier, Expires: o.now().Add(stateTTL).Unix()})
	if err != nil {
		return "", "", err
	}
	return redirect, o.sign(raw), nil
}

func (o *OIDC) sign(raw []byte) string {
	mac := hmac.New(sha256.New, o.secret)
	mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (o *OIDC) open(cookie string) (flowState, error) {
	payload, sig, ok := strings.Cut(cookie, ".")
	if !ok {
		return flowState{}, ErrBadToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return flowState{}, ErrBadToken
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return flowState{}, ErrBadToken
	}
	mac := hmac.New(sha256.New, o.secret)
	mac.Write(raw)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return flowState{}, ErrBadToken
	}
	var st flowState
	if err := json.Unmarshal(raw, &st); err != nil || o.now().Unix() > st.Expires {
		return flowState{}, ErrBadToken
	}
	return st, nil
}

// Claims are the parts of the ID token the product uses.
type Claims struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// ErrUnverifiedEmail is returned when the provider does not vouch for the email address.
var ErrUnverifiedEmail = errors.New("auth: the identity provider has not verified this email address")

// Finish completes the callback: it checks the state cookie against the returned state, exchanges the code, verifies
// the ID token (signature, issuer, audience, expiry and nonce) and returns its claims. An email the provider has not
// verified is refused, since the email is what ties the login to a member.
func (o *OIDC) Finish(ctx context.Context, cookie, returnedState, code string) (Claims, error) {
	st, err := o.open(cookie)
	if err != nil {
		return Claims{}, err
	}
	if returnedState == "" || !equal(st.State, returnedState) {
		return Claims{}, ErrBadToken
	}
	tok, err := o.cfg.Exchange(ctx, code, oauth2.VerifierOption(st.Verifier))
	if err != nil {
		return Claims{}, fmt.Errorf("auth: exchange the code: %w", err)
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return Claims{}, errors.New("auth: the provider returned no ID token")
	}
	idt, err := o.verifier.Verify(ctx, rawID)
	if err != nil {
		return Claims{}, fmt.Errorf("auth: verify the ID token: %w", err)
	}
	if !equal(idt.Nonce, st.Nonce) {
		return Claims{}, ErrBadToken
	}
	var c struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
	}
	if err := idt.Claims(&c); err != nil {
		return Claims{}, err
	}
	if c.Email == "" {
		return Claims{}, errors.New("auth: the ID token has no email claim")
	}
	if !c.EmailVerified {
		return Claims{}, ErrUnverifiedEmail
	}
	return Claims{Subject: idt.Subject, Email: c.Email, EmailVerified: true, Name: c.Name}, nil
}
