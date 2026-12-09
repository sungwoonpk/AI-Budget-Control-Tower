package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
)

// fakeIDP is a small identity provider: discovery, keys, and a token endpoint that checks PKCE. A test drives the
// browser's part by hand.
type fakeIDP struct {
	srv *httptest.Server
	key *rsa.PrivateKey

	mu    sync.Mutex
	codes map[string]issued // code -> what the authorize request asked for

	email    string
	verified bool
	nonceFor func(requested string) string // lets a test return the wrong nonce
}

type issued struct{ nonce, challenge string }

const clientID, clientSecret = "tower", "dev-secret"

func newFakeIDP(t *testing.T) *fakeIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIDP{key: key, codes: map[string]issued{}, email: "ann@acme.test", verified: true}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/authorize", "token_endpoint": f.srv.URL + "/token",
			"jwks_uri": f.srv.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		jwk := jose.JSONWebKey{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})
	mux.HandleFunc("/token", f.token)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// authorize plays the browser: it takes the redirect URL from Start and returns the code and state the provider
// would send back to the callback.
func (f *fakeIDP) authorize(t *testing.T, redirect string) (code, state string) {
	t.Helper()
	u, err := url.Parse(redirect)
	if err != nil || !strings.HasPrefix(redirect, f.srv.URL+"/authorize") {
		t.Fatalf("redirect %q does not go to the provider", redirect)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" ||
		q.Get("state") == "" || q.Get("response_type") != "code" || q.Get("client_id") != clientID {
		t.Fatalf("authorize request is missing parameters: %v", q)
	}
	code = "code-" + q.Get("state")[:8]
	f.mu.Lock()
	f.codes[code] = issued{nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
	f.mu.Unlock()
	return code, q.Get("state")
}

func (f *fakeIDP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != clientID || secret != clientSecret {
		http.Error(w, `{"error":"invalid_client"}`, 401)
		return
	}
	f.mu.Lock()
	is, ok := f.codes[r.PostForm.Get("code")]
	delete(f.codes, r.PostForm.Get("code")) // a code works once
	f.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != is.challenge {
		http.Error(w, `{"error":"invalid_grant"}`, 400)
		return
	}
	nonce := is.nonce
	if f.nonceFor != nil {
		nonce = f.nonceFor(nonce)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	now := time.Now()
	raw, err := jwt.Signed(signer).Claims(jwt.Claims{Issuer: f.srv.URL, Subject: "sub-1", Audience: jwt.Audience{clientID},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute))}).
		Claims(map[string]any{"nonce": nonce, "email": f.email, "email_verified": f.verified, "name": "Ann"}).Serialize()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw})
}

func newOIDC(t *testing.T, f *fakeIDP) *auth.OIDC {
	t.Helper()
	o, err := auth.NewOIDC(context.Background(), auth.OIDCConfig{Issuer: f.srv.URL, ClientID: clientID,
		ClientSecret: clientSecret, RedirectURL: "http://tower.test/auth/oidc/callback",
		Secret: []byte("0123456789abcdef0123456789abcdef")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOIDCSignInSucceeds(t *testing.T) {
	f := newFakeIDP(t)
	o := newOIDC(t, f)
	redirect, cookie, err := o.Start()
	if err != nil {
		t.Fatal(err)
	}
	code, state := f.authorize(t, redirect)
	claims, err := o.Finish(context.Background(), cookie, state, code)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Email != "ann@acme.test" || claims.Subject != "sub-1" || !claims.EmailVerified {
		t.Errorf("claims: %+v", claims)
	}
}

func TestOIDCRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("a state that does not match the cookie", func(t *testing.T) {
		f := newFakeIDP(t)
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, _ := f.authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, "some-other-state", code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
		if _, err := o.Finish(ctx, cookie, "", code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("empty state: %v", err)
		}
	})
	t.Run("a cookie that was changed", func(t *testing.T) {
		f := newFakeIDP(t)
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.authorize(t, redirect)
		payload, sig, _ := strings.Cut(cookie, ".")
		forged := base64.RawURLEncoding.EncodeToString([]byte(`{"s":"`+state+`","n":"x","v":"y","e":9999999999}`)) + "." + sig
		for _, c := range []string{forged, payload + ".", "", "nodot", cookie + "A"} {
			if _, err := o.Finish(ctx, c, state, code); !errors.Is(err, auth.ErrBadToken) {
				t.Errorf("cookie %.20q: got %v", c, err)
			}
		}
	})
	t.Run("a cookie signed with another secret", func(t *testing.T) {
		f := newFakeIDP(t)
		o := newOIDC(t, f)
		other, _ := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: f.srv.URL, ClientID: clientID, ClientSecret: clientSecret,
			RedirectURL: "http://tower.test/cb", Secret: []byte("ffffffffffffffffffffffffffffffff")}, nil)
		redirect, cookie, _ := other.Start()
		code, state := f.authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an expired flow", func(t *testing.T) {
		f := newFakeIDP(t)
		now := time.Now()
		o, _ := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: f.srv.URL, ClientID: clientID, ClientSecret: clientSecret,
			RedirectURL: "http://tower.test/cb", Secret: []byte("0123456789abcdef0123456789abcdef")}, func() time.Time { return now })
		redirect, cookie, _ := o.Start()
		code, state := f.authorize(t, redirect)
		now = now.Add(11 * time.Minute)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an ID token with the wrong nonce", func(t *testing.T) {
		f := newFakeIDP(t)
		f.nonceFor = func(string) string { return "replayed-nonce" }
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an email the provider has not verified", func(t *testing.T) {
		f := newFakeIDP(t)
		f.verified = false
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrUnverifiedEmail) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("a code that was already used", func(t *testing.T) {
		f := newFakeIDP(t)
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); err != nil {
			t.Fatal(err)
		}
		if _, err := o.Finish(ctx, cookie, state, code); err == nil {
			t.Error("a code worked twice")
		}
	})
	t.Run("a secret shorter than 32 bytes", func(t *testing.T) {
		f := newFakeIDP(t)
		if _, err := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: f.srv.URL, ClientID: clientID, Secret: []byte("short")}, nil); err == nil {
			t.Error("a short secret was accepted")
		}
	})
	t.Run("an issuer that cannot be reached", func(t *testing.T) {
		if _, err := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: "http://127.0.0.1:1", ClientID: clientID,
			Secret: []byte("0123456789abcdef0123456789abcdef")}, nil); err == nil {
			t.Error("an unreachable issuer was accepted")
		}
	})
}
