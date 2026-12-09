package server_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
)

func TestToolsSourcesAndPricesOverHTTP(t *testing.T) {
	h := newHarness(t)
	adam, fin := h.as("adam"), h.as("fin")

	var tools struct {
		Tools []ingest.ToolStatus `json:"tools"`
	}
	r := adam.get("/api/v1/tools")
	r.json(t, &tools)
	enabled := map[string]bool{}
	for _, tl := range tools.Tools {
		enabled[tl.ID] = tl.Enabled
		if tl.UsageSource != "events" {
			t.Errorf("%s counts %s by default", tl.ID, tl.UsageSource)
		}
	}
	if r.StatusCode != 200 || len(tools.Tools) != 6 || !enabled["cursor"] || enabled["claude_code"] {
		t.Fatalf("tools: %d %s", r.StatusCode, r.body)
	}

	// A source needs an enabled tool.
	if r := adam.send("POST", "/api/v1/sources", map[string]string{"tool_id": "claude_code", "name": "laptops"}); r.StatusCode != 422 {
		t.Errorf("tool not enabled: %d %s", r.StatusCode, r.body)
	}
	if r := adam.send("POST", "/api/v1/tools/claude_code/enable", nil); r.StatusCode != 204 {
		t.Fatalf("enable: %d %s", r.StatusCode, r.body)
	}
	if r := adam.send("POST", "/api/v1/tools/not_a_tool/enable", nil); r.StatusCode != 422 {
		t.Errorf("unknown tool: %d %s", r.StatusCode, r.body)
	}

	var created struct {
		Source ingest.Source `json:"source"`
		Token  string        `json:"token"`
	}
	r = adam.send("POST", "/api/v1/sources", map[string]string{"tool_id": "claude_code", "name": "laptops"})
	r.json(t, &created)
	if r.StatusCode != 201 || r.Header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(created.Token, h.org.ID+".") ||
		created.Source.Name != "laptops" || created.Source.UsageSource != "events" {
		t.Fatalf("create: %d %s", r.StatusCode, r.body)
	}
	for name, body := range map[string]any{"no name": map[string]string{"tool_id": "claude_code"}, "no tool": map[string]string{"name": "x"},
		"blank name": map[string]string{"tool_id": "claude_code", "name": "   "}} {
		if r := adam.send("POST", "/api/v1/sources", body); r.StatusCode != 400 && r.StatusCode != 422 {
			t.Errorf("%s: %d", name, r.StatusCode)
		}
	}

	// The token is shown once; listing never carries it.
	r = fin.get("/api/v1/sources")
	if r.StatusCode != 200 || strings.Contains(string(r.body), created.Token) || strings.Contains(string(r.body), "token_hash") ||
		!strings.Contains(string(r.body), created.Source.ID) {
		t.Errorf("list: %d %s", r.StatusCode, r.body)
	}

	// Finance can look, not change; managers and members cannot see how usage is collected.
	if r := fin.send("POST", "/api/v1/sources", map[string]string{"tool_id": "claude_code", "name": "x"}); r.StatusCode != 403 {
		t.Errorf("finance creating a source: %d", r.StatusCode)
	}
	if r := fin.send("PUT", "/api/v1/tools/claude_code/usage-source", map[string]string{"usage_source": "metrics"}); r.StatusCode != 403 {
		t.Errorf("finance changing the usage source: %d", r.StatusCode)
	}
	for _, who := range []string{"maya", "pat"} {
		for _, path := range []string{"/api/v1/sources", "/api/v1/tools", "/api/v1/prices", "/api/v1/identities/unmatched"} {
			if r := h.as(who).get(path); r.StatusCode != 403 {
				t.Errorf("%s reading %s: %d", who, path, r.StatusCode)
			}
		}
		if r := h.as(who).send("POST", "/api/v1/sources/"+created.Source.ID+"/revoke", nil); r.StatusCode != 403 {
			t.Errorf("%s revoking: %d", who, r.StatusCode)
		}
	}
	if r := h.newClient().get("/api/v1/sources"); r.StatusCode != 401 {
		t.Errorf("signed out: %d", r.StatusCode)
	}

	// Usage source.
	for body, want := range map[string]int{`{"usage_source":"bogus"}`: 400, `{}`: 400, `{"usage_source":"metrics"}`: 204} {
		if r := adam.send("PUT", "/api/v1/tools/claude_code/usage-source", body); r.StatusCode != want {
			t.Errorf("%s: %d %s", body, r.StatusCode, r.body)
		}
	}
	if r := adam.send("PUT", "/api/v1/tools/codex/usage-source", map[string]string{"usage_source": "events"}); r.StatusCode != 404 {
		t.Errorf("tool not enabled: %d", r.StatusCode)
	}

	// Revoking.
	if r := adam.send("POST", "/api/v1/sources/"+created.Source.ID+"/revoke", nil); r.StatusCode != 204 {
		t.Fatalf("revoke: %d %s", r.StatusCode, r.body)
	}
	if r := adam.send("POST", "/api/v1/sources/"+created.Source.ID+"/revoke", nil); r.StatusCode != 409 {
		t.Errorf("revoke twice: %d", r.StatusCode)
	}
	if r := adam.send("POST", "/api/v1/sources/not-an-id/revoke", nil); r.StatusCode != 404 {
		t.Errorf("bad id: %d", r.StatusCode)
	}
	if r := adam.send("POST", "/api/v1/sources/"+created.Source.ID+"/revoke", nil); r.StatusCode == 204 {
		t.Error("revoked twice")
	}
	acts := strings.Join(h.auditActions(), " ")
	for _, want := range []string{"source.create:" + created.Source.ID, "source.revoke:" + created.Source.ID, "tool.usage_source:claude_code"} {
		if !strings.Contains(acts, want) {
			t.Errorf("audit has no %s", want)
		}
	}

	var prices struct {
		Version   int  `json:"version"`
		Simulated bool `json:"simulated"`
		Prices    []struct {
			Model string `json:"model"`
		} `json:"prices"`
	}
	r = fin.get("/api/v1/prices")
	r.json(t, &prices)
	if r.StatusCode != 200 || prices.Version != 1 || !prices.Simulated || len(prices.Prices) != 6 || prices.Prices[0].Model != "claude-fable-5-2" {
		t.Errorf("prices: %d %s", r.StatusCode, r.body)
	}
}

func TestUnmatchedIdentitiesOverHTTP(t *testing.T) {
	h := newHarness(t)
	adam := h.as("adam")
	pat := h.people["pat"].ID

	// Usage from someone nobody knows arrives through the pipeline.
	if r := adam.send("POST", "/api/v1/tools/claude_code/enable", nil); r.StatusCode != 204 {
		t.Fatal(r.StatusCode)
	}
	var created struct {
		Source ingest.Source `json:"source"`
	}
	adam.send("POST", "/api/v1/sources", map[string]string{"tool_id": "claude_code", "name": "laptops"}).json(t, &created)
	raw, err := os.ReadFile("../otlp/testdata/claude_code_logs.json")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := otlp.DecodeLogs(otlp.JSON, raw)
	if err != nil {
		t.Fatal(err)
	}
	facts := otlp.MapLogs(msg).Facts
	for i := range facts {
		facts[i].Email, facts[i].AccountUUID = "", "99999999-2222-4333-8444-555555555555"
	}
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	if err := h.d.InOrg(ctx, h.org.ID, func(tx pgx.Tx) error {
		_, err := ingest.Accept(ctx, tx, h.org.ID, created.Source, facts, now, ingest.DefaultWindow)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := (&ingest.Processor{DB: h.d, Now: func() time.Time { return now }}).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}

	var queue struct {
		Identities []ingest.Unmatched `json:"identities"`
	}
	r := h.as("fin").get("/api/v1/identities/unmatched")
	r.json(t, &queue)
	key := "account_uuid:99999999-2222-4333-8444-555555555555"
	if r.StatusCode != 200 || len(queue.Identities) != 1 || queue.Identities[0].Key != key || queue.Identities[0].Records != 2 {
		t.Fatalf("queue: %d %s", r.StatusCode, r.body)
	}

	// Finance sees the queue but cannot assign.
	if r := h.as("fin").send("POST", "/api/v1/identities/map", map[string]string{"identity_key": key, "member_id": pat}); r.StatusCode != 403 {
		t.Errorf("finance mapping: %d", r.StatusCode)
	}
	for name, c := range map[string]struct {
		path string
		body any
		want int
	}{
		"map without key":       {"/api/v1/identities/map", map[string]string{"member_id": pat}, 400},
		"map without member":    {"/api/v1/identities/map", map[string]string{"identity_key": key}, 400},
		"map to a bad member":   {"/api/v1/identities/map", map[string]string{"identity_key": key, "member_id": "x"}, 422},
		"map an unknown key":    {"/api/v1/identities/map", map[string]string{"identity_key": "account_uuid:none", "member_id": pat}, 404},
		"unmap nothing":         {"/api/v1/identities/unmap", map[string]string{"identity_key": key}, 404},
		"status without value":  {"/api/v1/identities/status", map[string]string{"identity_key": key}, 400},
		"status of an unknown":  {"/api/v1/identities/status", map[string]string{"identity_key": "account_uuid:none", "status": "ignored"}, 404},
		"status with a bad one": {"/api/v1/identities/status", map[string]string{"identity_key": key, "status": "x"}, 400},
	} {
		if r := adam.send("POST", c.path, c.body); r.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", name, r.StatusCode, r.body, c.want)
		}
	}

	var out struct {
		Moved int `json:"records_moved"`
	}
	r = adam.send("POST", "/api/v1/identities/status", map[string]string{"identity_key": key, "status": "ignored"})
	if r.StatusCode != 200 {
		t.Errorf("ignore: %d %s", r.StatusCode, r.body)
	}
	r = adam.send("POST", "/api/v1/identities/map", map[string]string{"identity_key": key, "member_id": pat})
	r.json(t, &out)
	if r.StatusCode != 200 || out.Moved != 2 {
		t.Fatalf("map: %d %s", r.StatusCode, r.body)
	}
	r = adam.get("/api/v1/identities/unmatched")
	r.json(t, &queue)
	if len(queue.Identities) != 0 {
		t.Errorf("still queued: %s", r.body)
	}
	r = adam.send("POST", "/api/v1/identities/unmap", map[string]string{"identity_key": key})
	r.json(t, &out)
	if r.StatusCode != 200 || out.Moved != 2 {
		t.Errorf("unmap: %d %s", r.StatusCode, r.body)
	}
	acts := strings.Join(h.auditActions(), " ")
	for _, want := range []string{"identity.map:" + key, "identity.unmap:" + key, "identity.ignored:" + key} {
		if !strings.Contains(acts, want) {
			t.Errorf("audit has no %s", want)
		}
	}
}
