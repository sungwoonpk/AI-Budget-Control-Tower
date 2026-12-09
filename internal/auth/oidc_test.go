package auth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testidp"
)

func newOIDC(t *testing.T, f *testidp.IDP) *auth.OIDC {
	t.Helper()
	o, err := auth.NewOIDC(context.Background(), auth.OIDCConfig{Issuer: f.URL(), ClientID: testidp.ClientID,
		ClientSecret: testidp.ClientSecret, RedirectURL: "http://tower.test/auth/oidc/callback",
		Secret: []byte("0123456789abcdef0123456789abcdef")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOIDCSignInSucceeds(t *testing.T) {
	f := testidp.New(t)
	o := newOIDC(t, f)
	redirect, cookie, err := o.Start()
	if err != nil {
		t.Fatal(err)
	}
	code, state := f.Authorize(t, redirect)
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
		f := testidp.New(t)
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, _ := f.Authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, "some-other-state", code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
		if _, err := o.Finish(ctx, cookie, "", code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("empty state: %v", err)
		}
	})
	t.Run("a cookie that was changed", func(t *testing.T) {
		f := testidp.New(t)
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.Authorize(t, redirect)
		payload, sig, _ := strings.Cut(cookie, ".")
		forged := base64.RawURLEncoding.EncodeToString([]byte(`{"s":"`+state+`","n":"x","v":"y","e":9999999999}`)) + "." + sig
		for _, c := range []string{forged, payload + ".", "", "nodot", cookie + "A"} {
			if _, err := o.Finish(ctx, c, state, code); !errors.Is(err, auth.ErrBadToken) {
				t.Errorf("cookie %.20q: got %v", c, err)
			}
		}
	})
	t.Run("a cookie signed with another secret", func(t *testing.T) {
		f := testidp.New(t)
		o := newOIDC(t, f)
		other, _ := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: f.URL(), ClientID: testidp.ClientID, ClientSecret: testidp.ClientSecret,
			RedirectURL: "http://tower.test/cb", Secret: []byte("ffffffffffffffffffffffffffffffff")}, nil)
		redirect, cookie, _ := other.Start()
		code, state := f.Authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an expired flow", func(t *testing.T) {
		f := testidp.New(t)
		now := time.Now()
		o, _ := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: f.URL(), ClientID: testidp.ClientID, ClientSecret: testidp.ClientSecret,
			RedirectURL: "http://tower.test/cb", Secret: []byte("0123456789abcdef0123456789abcdef")}, func() time.Time { return now })
		redirect, cookie, _ := o.Start()
		code, state := f.Authorize(t, redirect)
		now = now.Add(11 * time.Minute)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an ID token with the wrong nonce", func(t *testing.T) {
		f := testidp.New(t)
		f.NonceFor = func(string) string { return "replayed-nonce" }
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.Authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrBadToken) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("an email the provider has not verified", func(t *testing.T) {
		f := testidp.New(t)
		f.Verified = false
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.Authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); !errors.Is(err, auth.ErrUnverifiedEmail) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("a code that was already used", func(t *testing.T) {
		f := testidp.New(t)
		o := newOIDC(t, f)
		redirect, cookie, _ := o.Start()
		code, state := f.Authorize(t, redirect)
		if _, err := o.Finish(ctx, cookie, state, code); err != nil {
			t.Fatal(err)
		}
		if _, err := o.Finish(ctx, cookie, state, code); err == nil {
			t.Error("a code worked twice")
		}
	})
	t.Run("a secret shorter than 32 bytes", func(t *testing.T) {
		f := testidp.New(t)
		if _, err := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: f.URL(), ClientID: testidp.ClientID, Secret: []byte("short")}, nil); err == nil {
			t.Error("a short secret was accepted")
		}
	})
	t.Run("an issuer that cannot be reached", func(t *testing.T) {
		if _, err := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: "http://127.0.0.1:1", ClientID: testidp.ClientID,
			Secret: []byte("0123456789abcdef0123456789abcdef")}, nil); err == nil {
			t.Error("an unreachable issuer was accepted")
		}
	})
}

func TestOIDCDiscoversThroughAnotherAddress(t *testing.T) {
	f := testidp.New(t)
	// The provider answers on 127.0.0.1; fetch its configuration through "localhost" while the issuer stays as it is.
	other := strings.Replace(f.URL(), "127.0.0.1", "localhost", 1)
	if other == f.URL() {
		t.Skip("the test server is not on 127.0.0.1")
	}
	o, err := auth.NewOIDC(context.Background(), auth.OIDCConfig{Issuer: f.URL(), DiscoveryURL: other, ClientID: testidp.ClientID,
		ClientSecret: testidp.ClientSecret, RedirectURL: "http://tower.test/cb", Secret: []byte("0123456789abcdef0123456789abcdef")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	redirect, cookie, _ := o.Start()
	code, state := f.Authorize(t, redirect)
	if _, err := o.Finish(context.Background(), cookie, state, code); err != nil {
		t.Errorf("sign-in through a separate discovery address: %v", err)
	}
}
