package server_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

func TestSignInWithAnEmailLink(t *testing.T) {
	h := newHarness(t)
	c := h.newClient()

	if r := c.get("/api/v1/me"); r.StatusCode != 401 {
		t.Fatalf("me without a session: %d", r.StatusCode)
	}
	r := c.do("POST", "/auth/email", map[string]string{"email": "Pat@Acme.test"}, nil)
	if r.StatusCode != 202 {
		t.Fatalf("request: %d %s", r.StatusCode, r.body)
	}
	link := h.lastLink("pat@acme.test")

	// Opening the link (what a mail scanner does) shows a button and uses nothing up.
	for i := 0; i < 2; i++ {
		page := c.get(strings.TrimPrefix(link, h.ts.URL))
		if page.StatusCode != 200 || !strings.Contains(string(page.body), "Sign in") {
			t.Fatalf("confirm page %d: %d", i, page.StatusCode)
		}
	}
	page := c.get(strings.TrimPrefix(link, h.ts.URL))
	token := tokenPattern.FindSubmatch(page.body)[1]
	confirm := confirmField.FindSubmatch(page.body)[1]

	t.Run("posting the token without the confirm cookie fails", func(t *testing.T) {
		other := h.newClient()
		v := other.do("POST", "/auth/email/verify", url.Values{"token": {string(token)}, "confirm": {string(confirm)}}, nil)
		if v.StatusCode != 400 {
			t.Errorf("got %d", v.StatusCode)
		}
	})
	t.Run("a post claiming to come from another site fails", func(t *testing.T) {
		v := c.do("POST", "/auth/email/verify", url.Values{"token": {string(token)}, "confirm": {string(confirm)}},
			map[string]string{"Origin": "http://evil.test"})
		if v.StatusCode != 403 {
			t.Errorf("got %d", v.StatusCode)
		}
	})

	v := c.do("POST", "/auth/email/verify", url.Values{"token": {string(token)}, "confirm": {string(confirm)}}, nil)
	if v.StatusCode != 303 || v.Header.Get("Location") != "/" {
		t.Fatalf("verify: %d %s", v.StatusCode, v.body)
	}
	var sessionCookie *http.Cookie
	for _, ck := range v.Cookies() {
		if ck.Name == "tower_session" {
			sessionCookie = ck
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode || sessionCookie.MaxAge <= 0 {
		t.Fatalf("session cookie: %+v", sessionCookie)
	}

	var me struct {
		Member       org.Member       `json:"member"`
		Organization org.Organization `json:"organization"`
		Permissions  []string         `json:"permissions"`
		CSRF         string           `json:"csrf_token"`
	}
	r = c.get("/api/v1/me")
	r.json(t, &me)
	if r.StatusCode != 200 || me.Member.Email != "pat@acme.test" || me.Organization.Slug != "acme" || me.CSRF == "" ||
		len(me.Permissions) != 1 || me.Permissions[0] != "units.read" {
		t.Errorf("me: %d %s", r.StatusCode, r.body)
	}

	t.Run("the same token cannot be used again", func(t *testing.T) {
		again := h.newClient()
		page := again.get(strings.TrimPrefix(link, h.ts.URL))
		tok, conf := tokenPattern.FindSubmatch(page.body), confirmField.FindSubmatch(page.body)
		v := again.do("POST", "/auth/email/verify", url.Values{"token": {string(tok[1])}, "confirm": {string(conf[1])}}, nil)
		if v.StatusCode != 400 {
			t.Errorf("a used link gave %d", v.StatusCode)
		}
	})

	t.Run("the home page greets the signed-in member", func(t *testing.T) {
		r := c.get("/")
		if r.StatusCode != 200 || !strings.Contains(string(r.body), "Hello, Pat") {
			t.Errorf("home: %d %s", r.StatusCode, r.body)
		}
		if r := h.newClient().get("/"); r.StatusCode != 303 || r.Header.Get("Location") != "/signin" {
			t.Errorf("home without a session: %d", r.StatusCode)
		}
	})
}

func TestUnknownEmailsAreIndistinguishable(t *testing.T) {
	h := newHarness(t)
	c := h.newClient()
	known := c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test"}, nil)
	unknown := c.do("POST", "/auth/email", map[string]string{"email": "ghost@acme.test"}, nil)
	h.srv.Wait()
	if known.StatusCode != unknown.StatusCode || string(known.body) != string(unknown.body) {
		t.Errorf("answers differ:\n%d %s\n%d %s", known.StatusCode, known.body, unknown.StatusCode, unknown.body)
	}
	for _, m := range h.mail.Sent() {
		if m.To == "ghost@acme.test" {
			t.Error("an email went to an address that is not a member")
		}
	}
	for _, bad := range []string{"", "not an email", "a@b.c, d@e.f"} {
		if r := c.do("POST", "/auth/email", map[string]string{"email": bad}, nil); r.StatusCode != 400 {
			t.Errorf("%q: %d", bad, r.StatusCode)
		}
	}
	// The sign-in form works without scripts and answers the same way.
	form := c.do("POST", "/auth/email", url.Values{"email": {"pat@acme.test"}}, nil)
	if form.StatusCode != 202 || !strings.Contains(string(form.body), "Check your email") {
		t.Errorf("form: %d %s", form.StatusCode, form.body)
	}
	if page := c.get("/signin"); page.StatusCode != 200 || !strings.Contains(string(page.body), "Email me a link") ||
		strings.Contains(string(page.body), "single sign-on") {
		t.Errorf("signin page: %d %s", page.StatusCode, page.body)
	}
}

func TestStateChangesNeedTheCSRFToken(t *testing.T) {
	h := newHarness(t)
	adam := h.as("adam")
	body := map[string]any{"parent_id": h.units["eng"].ID, "name": "Data"}

	if r := adam.do("POST", "/api/v1/units", body, nil); r.StatusCode != 403 || !strings.Contains(string(r.body), "csrf") {
		t.Errorf("no token: %d %s", r.StatusCode, r.body)
	}
	if r := adam.do("POST", "/api/v1/units", body, map[string]string{"X-CSRF-Token": "wrong"}); r.StatusCode != 403 {
		t.Errorf("wrong token: %d", r.StatusCode)
	}
	if r := adam.do("POST", "/api/v1/units", body, map[string]string{"X-CSRF-Token": adam.csrf, "Origin": "http://evil.test"}); r.StatusCode != 403 {
		t.Errorf("foreign origin: %d", r.StatusCode)
	}
	if r := adam.do("POST", "/api/v1/units", body, map[string]string{"X-CSRF-Token": adam.csrf, "Origin": h.ts.URL}); r.StatusCode != 201 {
		t.Errorf("right token and origin: %d %s", r.StatusCode, r.body)
	}
	// Reads need no token.
	if r := adam.get("/api/v1/units"); r.StatusCode != 200 {
		t.Errorf("read: %d", r.StatusCode)
	}
}

func TestSigningOutEndsTheSession(t *testing.T) {
	h := newHarness(t)
	c := h.signIn("pat")
	if r := c.do("POST", "/auth/signout", nil, nil); r.StatusCode != 403 {
		t.Errorf("sign out without a token: %d", r.StatusCode)
	}
	if r := c.send("POST", "/auth/signout", nil); r.StatusCode != 204 {
		t.Fatalf("sign out: %d %s", r.StatusCode, r.body)
	}
	if r := c.get("/api/v1/me"); r.StatusCode != 401 {
		t.Errorf("after sign out: %d", r.StatusCode)
	}
}

func TestSessionEndsWhenTheMemberIsDeactivated(t *testing.T) {
	h := newHarness(t)
	pat := h.signIn("pat")
	adam := h.as("adam")
	if r := adam.send("PATCH", "/api/v1/members/"+h.people["pat"].ID, map[string]any{"status": "inactive"}); r.StatusCode != 200 {
		t.Fatalf("deactivate: %d %s", r.StatusCode, r.body)
	}
	if r := pat.get("/api/v1/me"); r.StatusCode != 401 {
		t.Errorf("a deactivated member's session still works: %d", r.StatusCode)
	}
}

func TestSignInEndpointsAreRateLimited(t *testing.T) {
	h := newHarness(t)
	c := h.newClient()
	var last int
	for i := 0; i < 31; i++ {
		last = c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test"}, nil).StatusCode
	}
	if last != 429 {
		t.Errorf("the 31st request in a minute got %d", last)
	}
	h.clock.advance(61 * time.Second)
	if r := c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test"}, nil); r.StatusCode != 202 {
		t.Errorf("after the window: %d", r.StatusCode)
	}
}

func TestResponsesCarrySecurityHeaders(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/healthz", "/signin", "/api/v1/me"} {
		r := h.newClient().get(path)
		for k, want := range map[string]string{"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer",
			"X-Frame-Options": "DENY", "Cache-Control": "no-store"} {
			if got := r.Header.Get(k); got != want {
				t.Errorf("%s %s = %q, want %q", path, k, got, want)
			}
		}
		if !strings.Contains(r.Header.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s has no strict CSP", path)
		}
	}
	if r := h.newClient().get("/readyz"); r.StatusCode != 200 {
		t.Errorf("readyz: %d", r.StatusCode)
	}
}
