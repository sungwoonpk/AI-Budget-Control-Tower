package server_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
)

func TestSeatsOverHTTP(t *testing.T) {
	h := newHarness(t)
	pat := h.people["pat"].ID
	adam := h.as("adam")

	var seat org.Seat
	r := adam.send("POST", "/api/v1/members/"+pat+"/seats", map[string]any{"tool_id": "cursor", "monthly_cost_cents": 4000, "started_on": "2026-11-01"})
	r.json(t, &seat)
	if r.StatusCode != 201 || seat.ToolID != "cursor" || seat.MonthlyCostCents != 4000 {
		t.Fatalf("open: %d %s", r.StatusCode, r.body)
	}

	t.Run("validation", func(t *testing.T) {
		for name, c := range map[string]struct {
			body any
			want int
		}{
			"no tool":          {map[string]any{"monthly_cost_cents": 1}, 400},
			"negative price":   {map[string]any{"tool_id": "cursor", "monthly_cost_cents": -1}, 400},
			"bad date":         {map[string]any{"tool_id": "cursor", "monthly_cost_cents": 1, "started_on": "11/01/2026"}, 400},
			"tool not enabled": {map[string]any{"tool_id": "codex", "monthly_cost_cents": 1}, 422},
			"second open seat": {map[string]any{"tool_id": "cursor", "monthly_cost_cents": 1}, 409},
		} {
			if r := adam.send("POST", "/api/v1/members/"+pat+"/seats", c.body); r.StatusCode != c.want {
				t.Errorf("%s: %d %s, want %d", name, r.StatusCode, r.body, c.want)
			}
		}
		if r := adam.send("POST", "/api/v1/members/not-an-id/seats", map[string]any{"tool_id": "cursor", "monthly_cost_cents": 1}); r.StatusCode != 404 {
			t.Errorf("bad member id: %d", r.StatusCode)
		}
	})
	t.Run("only seat managers change seats", func(t *testing.T) {
		for _, who := range []string{"maya", "pat", "fin"} {
			if r := h.as(who).send("POST", "/api/v1/seats/"+seat.ID+"/close", map[string]any{}); r.StatusCode != 403 {
				t.Errorf("%s closing a seat: %d", who, r.StatusCode)
			}
		}
	})
	t.Run("closing a seat", func(t *testing.T) {
		if r := adam.send("POST", "/api/v1/seats/"+seat.ID+"/close", map[string]any{"ended_on": "soon"}); r.StatusCode != 400 {
			t.Errorf("bad date: %d", r.StatusCode)
		}
		if r := adam.send("POST", "/api/v1/seats/not-an-id/close", map[string]any{}); r.StatusCode != 404 {
			t.Errorf("bad id: %d", r.StatusCode)
		}
		if r := adam.send("POST", "/api/v1/seats/00000000-0000-0000-0000-000000000000/close", map[string]any{}); r.StatusCode != 404 {
			t.Errorf("unknown seat: %d", r.StatusCode)
		}
		if r := adam.send("POST", "/api/v1/seats/"+seat.ID+"/close", map[string]any{"ended_on": "2026-12-01"}); r.StatusCode != 204 {
			t.Fatalf("close: %d %s", r.StatusCode, r.body)
		}
		if r := adam.send("POST", "/api/v1/seats/"+seat.ID+"/close", map[string]any{"ended_on": "2026-12-02"}); r.StatusCode != 409 {
			t.Errorf("closing twice: %d", r.StatusCode)
		}
		// With the seat closed, a new one can be opened.
		if r := adam.send("POST", "/api/v1/members/"+pat+"/seats", map[string]any{"tool_id": "cursor", "monthly_cost_cents": 4000}); r.StatusCode != 201 {
			t.Errorf("reopen: %d %s", r.StatusCode, r.body)
		}
	})
}

func TestScopedSeatAdminsStayInTheirSubtree(t *testing.T) {
	h := newHarness(t)
	scope := h.units["platform"].ID
	h.as("olivia").send("POST", "/api/v1/members/"+h.people["maya"].ID+"/roles", map[string]any{"role": "admin", "scope_unit_id": scope})
	maya := h.signIn("maya")
	if r := maya.send("POST", "/api/v1/members/"+h.people["mia"].ID+"/seats", map[string]any{"tool_id": "cursor", "monthly_cost_cents": 1}); r.StatusCode != 404 {
		t.Errorf("a seat for someone outside the subtree: %d", r.StatusCode)
	}
	var seat org.Seat
	r := h.as("adam").send("POST", "/api/v1/members/"+h.people["mia"].ID+"/seats", map[string]any{"tool_id": "cursor", "monthly_cost_cents": 1})
	r.json(t, &seat)
	if r := maya.send("POST", "/api/v1/seats/"+seat.ID+"/close", map[string]any{}); r.StatusCode != 404 {
		t.Errorf("closing a seat outside the subtree: %d", r.StatusCode)
	}
}

func TestLinkPagesRefuseBadInput(t *testing.T) {
	h := newHarness(t)
	c := h.newClient()
	if r := c.get("/auth/email/confirm?token=nope"); r.StatusCode != 400 {
		t.Errorf("confirm with a bad token: %d", r.StatusCode)
	}
	if r := c.get("/auth/email/confirm"); r.StatusCode != 400 {
		t.Errorf("confirm without a token: %d", r.StatusCode)
	}
	if r := c.do("POST", "/auth/email/verify", url.Values{"token": {"x"}, "confirm": {"y"}}, nil); r.StatusCode != 400 {
		t.Errorf("verify without a cookie: %d", r.StatusCode)
	}
	// The page escapes what it shows.
	r := c.do("POST", "/auth/email", url.Values{"email": {`<script>alert(1)</script>@acme.test`}}, nil)
	if strings.Contains(string(r.body), "<script>alert") {
		t.Errorf("unescaped input in the page: %s", r.body)
	}
	if r := c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test"}, map[string]string{"Origin": "http://evil.test"}); r.StatusCode != 403 {
		t.Errorf("a sign-in request from another site: %d", r.StatusCode)
	}
	if r := c.do("POST", "/auth/email", `{"email":"pat@acme.test","extra":1}`, nil); r.StatusCode != 400 {
		t.Errorf("an unknown field: %d", r.StatusCode)
	}
}

func TestSeveralOrganizationsNeedToBeNamed(t *testing.T) {
	h := newHarness(t)
	if _, err := org.CreateOrganization(ctx, h.d, "birch", "Birch", "USD"); err != nil {
		t.Fatal(err)
	}
	c := h.newClient()
	if r := c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test"}, nil); r.StatusCode != 400 {
		t.Errorf("without an organization on a shared server: %d %s", r.StatusCode, r.body)
	}
	if r := c.do("POST", "/auth/email", url.Values{"email": {"pat@acme.test"}}, nil); r.StatusCode != 400 {
		t.Errorf("the form without an organization: %d", r.StatusCode)
	}
	if page := c.get("/signin"); !strings.Contains(string(page.body), `name="org"`) {
		t.Error("the sign-in page does not ask for the organization")
	}
	if r := c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test", "org": "acme"}, nil); r.StatusCode != 202 {
		t.Errorf("naming the organization: %d", r.StatusCode)
	}
	h.srv.Wait()
	if len(h.mail.Sent()) != 1 {
		t.Errorf("%d emails sent", len(h.mail.Sent()))
	}
	// Naming another organization neither sends nor says so.
	before := len(h.mail.Sent())
	if r := c.do("POST", "/auth/email", map[string]string{"email": "pat@acme.test", "org": "birch"}, nil); r.StatusCode != 202 {
		t.Errorf("another organization: %d", r.StatusCode)
	}
	h.srv.Wait()
	if len(h.mail.Sent()) != before {
		t.Error("an email was sent for a member of a different organization")
	}
}
