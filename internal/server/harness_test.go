package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/mail"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/server"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// harness is a running server over a small company:
//
//	Company
//	  Engineering
//	    Platform   (maya manages, pat is a member)
//	    ML         (mia is a member)
//	olivia owns, adam administers, fin is finance, and nell (a manager of ML) is not used by every test.
type harness struct {
	t      *testing.T
	d      *db.DB
	srv    *server.Server
	ts     *httptest.Server
	mail   *mail.Memory
	clock  *clock
	org    org.Organization
	units  map[string]org.Unit
	people map[string]org.Member
	opts   server.Options
	svc    *auth.Service
	mu     sync.Mutex
	logins map[string]*client
}

type opt func(*server.Options)

func newHarness(t *testing.T, opts ...opt) *harness {
	t.Helper()
	d := testdb.New(t)
	o, err := org.CreateOrganization(ctx, d, "acme", "Acme", "USD")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, d: d, org: o, mail: &mail.Memory{}, clock: &clock{t: time.Now()},
		units: map[string]org.Unit{}, people: map[string]org.Member{}, logins: map[string]*client{}}
	op := org.Op{OrgID: o.ID, Actor: audit.System("test")}
	err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		mk := func(key, name, parent, kind string) error {
			in := org.UnitInput{Name: name, Kind: kind}
			if parent != "" {
				id := h.units[parent].ID
				in.ParentID = &id
			}
			u, err := org.CreateUnit(ctx, tx, op, in)
			h.units[key] = u
			return err
		}
		for _, u := range [][4]string{{"company", "Company", "", "company"}, {"eng", "Engineering", "company", "department"},
			{"platform", "Platform", "eng", "team"}, {"ml", "ML", "eng", "team"}} {
			if err := mk(u[0], u[1], u[2], u[3]); err != nil {
				return err
			}
		}
		person := func(key, unit string, roles ...org.Grant) error {
			m, err := org.CreateMember(ctx, tx, op, org.MemberInput{Email: key + "@acme.test", Name: strings.ToUpper(key[:1]) + key[1:], UnitID: h.units[unit].ID})
			if err != nil {
				return err
			}
			h.people[key] = m
			for _, g := range roles {
				if _, err := org.GrantRole(ctx, tx, op, m.ID, g.Role, g.ScopeUnitID); err != nil {
					return err
				}
			}
			return nil
		}
		scope := func(unit string) *string { id := h.units[unit].ID; return &id }
		for _, p := range []struct {
			key, unit string
			roles     []org.Grant
		}{
			{"olivia", "company", []org.Grant{{Role: org.RoleOwner}}},
			{"adam", "company", []org.Grant{{Role: org.RoleAdmin}}},
			{"fin", "company", []org.Grant{{Role: org.RoleFinance}}},
			{"maya", "platform", []org.Grant{{Role: org.RoleManager, ScopeUnitID: scope("platform")}}},
			{"pat", "platform", nil},
			{"mia", "ml", nil},
			{"nell", "ml", []org.Grant{{Role: org.RoleManager, ScopeUnitID: scope("ml")}}},
		} {
			if err := person(p.key, p.unit, p.roles...); err != nil {
				return err
			}
		}
		return org.EnableTool(ctx, tx, op, "cursor")
	})
	if err != nil {
		t.Fatal(err)
	}

	h.ts = httptest.NewUnstartedServer(nil)
	h.opts = server.Options{DB: d, Mail: h.mail, BaseURL: "http://" + h.ts.Listener.Addr().String(), Now: h.clock.now}
	h.svc = auth.NewService(d)
	h.svc.Now = h.clock.now
	h.opts.Auth = h.svc
	for _, o := range opts {
		o(&h.opts)
	}
	h.srv, err = server.New(h.opts)
	if err != nil {
		t.Fatal(err)
	}
	h.ts.Config.Handler = h.srv.Handler()
	h.ts.Start()
	t.Cleanup(h.ts.Close)
	return h
}

// client is a browser: it keeps cookies and, once signed in, the CSRF token.
type client struct {
	h    *harness
	http *http.Client
	csrf string
}

func (h *harness) newClient() *client {
	jar, _ := cookiejar.New(nil)
	return &client{h: h, http: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type response struct {
	*http.Response
	body []byte
}

func (r response) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("response is not JSON (%d): %s", r.StatusCode, r.body)
	}
}

func (c *client) do(method, path string, body any, headers map[string]string) response {
	c.h.t.Helper()
	var rd io.Reader
	contentType := ""
	switch b := body.(type) {
	case nil:
	case url.Values:
		rd, contentType = strings.NewReader(b.Encode()), "application/x-www-form-urlencoded"
	case string:
		rd, contentType = strings.NewReader(b), "application/json"
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			c.h.t.Fatal(err)
		}
		rd, contentType = bytes.NewReader(raw), "application/json"
	}
	req, err := http.NewRequest(method, c.h.ts.URL+path, rd)
	if err != nil {
		c.h.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return response{resp, raw}
}

func (c *client) get(path string) response { return c.do("GET", path, nil, nil) }

// send makes a state-changing request with the page's CSRF token, as the interface will.
func (c *client) send(method, path string, body any) response {
	return c.do(method, path, body, map[string]string{"X-CSRF-Token": c.csrf})
}

var (
	linkPattern  = regexp.MustCompile(`http://[^\s]+/auth/email/confirm\?token=[^\s]+`)
	tokenPattern = regexp.MustCompile(`name="token" value="([^"]+)"`)
	confirmField = regexp.MustCompile(`name="confirm" value="([^"]+)"`)
)

// lastLink returns the sign-in link in the latest email to an address.
func (h *harness) lastLink(email string) string {
	h.t.Helper()
	h.srv.Wait()
	sent := h.mail.Sent()
	for i := len(sent) - 1; i >= 0; i-- {
		if sent[i].To == email {
			if l := linkPattern.FindString(sent[i].Body); l != "" {
				return l
			}
		}
	}
	h.t.Fatalf("no sign-in email to %s", email)
	return ""
}

// signIn runs the whole email flow over HTTP and returns the signed-in browser.
func (h *harness) signIn(key string) *client {
	h.t.Helper()
	email := key + "@acme.test"
	c := h.newClient()
	if r := c.do("POST", "/auth/email", map[string]string{"email": email}, nil); r.StatusCode != 202 {
		h.t.Fatalf("request link: %d %s", r.StatusCode, r.body)
	}
	link := h.lastLink(email)
	page := c.get(strings.TrimPrefix(link, h.ts.URL))
	if page.StatusCode != 200 {
		h.t.Fatalf("confirm page: %d %s", page.StatusCode, page.body)
	}
	tok, conf := tokenPattern.FindSubmatch(page.body), confirmField.FindSubmatch(page.body)
	if tok == nil || conf == nil {
		h.t.Fatalf("confirm page has no form: %s", page.body)
	}
	v := c.do("POST", "/auth/email/verify", url.Values{"token": {string(tok[1])}, "confirm": {string(conf[1])}}, nil)
	if v.StatusCode != 303 {
		h.t.Fatalf("verify: %d %s", v.StatusCode, v.body)
	}
	var me struct {
		CSRF string `json:"csrf_token"`
	}
	r := c.get("/api/v1/me")
	if r.StatusCode != 200 {
		h.t.Fatalf("me: %d %s", r.StatusCode, r.body)
	}
	r.json(h.t, &me)
	c.csrf = me.CSRF
	return c
}

// as signs in once per person and reuses the browser.
func (h *harness) as(key string) *client {
	h.t.Helper()
	h.mu.Lock()
	c := h.logins[key]
	h.mu.Unlock()
	if c != nil {
		return c
	}
	c = h.signIn(key)
	h.mu.Lock()
	h.logins[key] = c
	h.mu.Unlock()
	return c
}

func (h *harness) auditActions() []string {
	h.t.Helper()
	var out []string
	_ = h.d.InOrg(ctx, h.org.ID, func(tx pgx.Tx) error {
		recs, err := audit.List(ctx, tx, h.org.ID, 500, 0)
		for _, r := range recs {
			out = append(out, r.Action+":"+r.TargetID)
		}
		return err
	})
	return out
}
