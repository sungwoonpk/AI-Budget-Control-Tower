package server_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/server"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testidp"
)

// withOIDC points the server at a fake identity provider. The redirect URL must be the test server's own, which is
// only known after it is listening, so the provider is created first and the redirect is filled in by the option.
func withOIDC(t *testing.T, idp *testidp.IDP) opt {
	return func(o *server.Options) {
		oidc, err := auth.NewOIDC(context.Background(), auth.OIDCConfig{Issuer: idp.URL(), ClientID: testidp.ClientID,
			ClientSecret: testidp.ClientSecret, RedirectURL: o.BaseURL + "/auth/oidc/callback",
			Secret: []byte("0123456789abcdef0123456789abcdef")}, nil)
		if err != nil {
			t.Fatal(err)
		}
		o.OIDC = oidc
	}
}

// browse plays a browser through the provider: start, authorize, and the callback.
func browse(t *testing.T, h *harness, c *client, idp *testidp.IDP) response {
	t.Helper()
	start := c.get("/auth/oidc/start")
	if start.StatusCode != 302 {
		t.Fatalf("start: %d %s", start.StatusCode, start.body)
	}
	code, state := idp.Authorize(t, start.Header.Get("Location"))
	return c.get("/auth/oidc/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state))
}

func TestSingleSignOn(t *testing.T) {
	idp := testidp.New(t)
	h := newHarness(t, withOIDC(t, idp))

	t.Run("a member signs in and gets a session", func(t *testing.T) {
		idp.Email, idp.Verified = "Pat@Acme.test", true
		c := h.newClient()
		r := browse(t, h, c, idp)
		if r.StatusCode != 303 || r.Header.Get("Location") != "/" {
			t.Fatalf("callback: %d %s", r.StatusCode, r.body)
		}
		me := c.get("/api/v1/me")
		if me.StatusCode != 200 || !strings.Contains(string(me.body), `"email":"pat@acme.test"`) || !strings.Contains(string(me.body), `"method":"oidc"`) {
			t.Errorf("me: %d %s", me.StatusCode, me.body)
		}
		if page := c.get("/signin"); !strings.Contains(string(page.body), "single sign-on") {
			t.Error("the sign-in page does not offer single sign-on")
		}
	})
	t.Run("someone the provider knows but the directory does not is refused", func(t *testing.T) {
		idp.Email, idp.Verified = "stranger@acme.test", true
		c := h.newClient()
		r := browse(t, h, c, idp)
		if r.StatusCode != 403 || !strings.Contains(string(r.body), "directory") {
			t.Errorf("got %d %s", r.StatusCode, r.body)
		}
		if me := c.get("/api/v1/me"); me.StatusCode != 401 {
			t.Errorf("a session was created: %d", me.StatusCode)
		}
	})
	t.Run("an unverified email is refused even for a member", func(t *testing.T) {
		idp.Email, idp.Verified = "pat@acme.test", false
		c := h.newClient()
		if r := browse(t, h, c, idp); r.StatusCode != 403 {
			t.Errorf("got %d %s", r.StatusCode, r.body)
		}
		if me := c.get("/api/v1/me"); me.StatusCode != 401 {
			t.Errorf("a session was created: %d", me.StatusCode)
		}
	})
	t.Run("a deactivated member is refused", func(t *testing.T) {
		if r := h.as("adam").send("PATCH", "/api/v1/members/"+h.people["mia"].ID, map[string]any{"status": "inactive"}); r.StatusCode != 200 {
			t.Fatalf("deactivate: %d", r.StatusCode)
		}
		idp.Email, idp.Verified = "mia@acme.test", true
		c := h.newClient()
		if r := browse(t, h, c, idp); r.StatusCode != 403 {
			t.Errorf("got %d %s", r.StatusCode, r.body)
		}
	})
	t.Run("a callback without the cookie, with a wrong state, or with the provider's error is refused", func(t *testing.T) {
		idp.Email, idp.Verified = "pat@acme.test", true
		c := h.newClient()
		start := c.get("/auth/oidc/start")
		code, _ := idp.Authorize(t, start.Header.Get("Location"))
		if r := c.get("/auth/oidc/callback?code=" + code + "&state=forged"); r.StatusCode != 400 {
			t.Errorf("wrong state: %d", r.StatusCode)
		}
		// The cookie is cleared by every callback, so a retry needs a new start.
		if r := c.get("/auth/oidc/callback?code=" + code + "&state=forged"); r.StatusCode != 400 {
			t.Errorf("no cookie: %d", r.StatusCode)
		}
		if r := h.newClient().get("/auth/oidc/callback?error=access_denied"); r.StatusCode != 400 {
			t.Errorf("provider error: %d", r.StatusCode)
		}
		if me := c.get("/api/v1/me"); me.StatusCode != 401 {
			t.Errorf("a session was created: %d", me.StatusCode)
		}
	})
	t.Run("the state cookie is private to the flow", func(t *testing.T) {
		c := h.newClient()
		start := c.get("/auth/oidc/start")
		var found *http.Cookie
		for _, ck := range start.Cookies() {
			if ck.Name == "tower_oidc" {
				found = ck
			}
		}
		if found == nil || !found.HttpOnly || found.Path != "/auth/oidc" || found.SameSite != http.SameSiteLaxMode {
			t.Errorf("state cookie: %+v", found)
		}
	})
}

func TestSingleSignOnIsOffWhenNotConfigured(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/auth/oidc/start", "/auth/oidc/callback"} {
		if r := h.newClient().get(path); r.StatusCode != 404 {
			t.Errorf("%s: %d", path, r.StatusCode)
		}
	}
}
