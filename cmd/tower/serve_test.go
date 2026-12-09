package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/sim"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testidp"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// startServer runs `tower serve` in the background and returns its base URL and a stop function that waits for it.
func startServer(t *testing.T, env map[string]string) (base string, stop func() (int, string)) {
	t.Helper()
	return startServerOn(t, testdb.New(t), env)
}

func startServerOn(t *testing.T, d *db.DB, env map[string]string) (base string, stop func() (int, string)) {
	t.Helper()
	addr := freeAddr(t)
	base = "http://" + addr
	all := map[string]string{
		"TOWER_DATABASE_URL": d.Pool().Config().ConnString(), "TOWER_ADDR": addr, "TOWER_OTLP_ADDR": freeAddr(t), "TOWER_BASE_URL": base,
		"TOWER_SECRET": strings.Repeat("s", 40), "TOWER_DEV_LOG_MAIL": "1",
	}
	for k, v := range env {
		all[k] = v
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	var mu sync.Mutex
	done := make(chan int, 1)
	go func() {
		code := run(ctx, []string{"serve", "-migrate"}, func(k string) string { return all[k] }, io.Discard, &syncWriter{&mu, &out})
		done <- code
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("the server never came up: %v\n%s", err, out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	return base, func() (int, string) {
		cancel()
		select {
		case code := <-done:
			mu.Lock()
			defer mu.Unlock()
			return code, out.String()
		case <-time.After(20 * time.Second):
			t.Fatal("the server did not shut down")
			return 0, ""
		}
	}
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestServeRunsAndStopsCleanly(t *testing.T) {
	base, stop := startServer(t, nil)
	if code, body := get(t, base+"/readyz"); code != 200 || !strings.Contains(body, "ready") {
		t.Errorf("readyz: %d %s", code, body)
	}
	if code, body := get(t, base+"/signin"); code != 200 || strings.Contains(body, "single sign-on") {
		t.Errorf("signin: %d", code)
	}
	code, logs := stop()
	if code != 0 {
		t.Errorf("exit code %d\n%s", code, logs)
	}
	for _, want := range []string{"listening", "shutting down", "written to the log"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log lacks %q:\n%s", want, logs)
		}
	}
}

func TestServeWithSingleSignOn(t *testing.T) {
	idp := testidp.New(t)
	base, stop := startServer(t, map[string]string{
		"TOWER_OIDC_ISSUER": idp.URL(), "TOWER_OIDC_CLIENT_ID": testidp.ClientID, "TOWER_OIDC_CLIENT_SECRET": testidp.ClientSecret,
	})
	if code, body := get(t, base+"/signin"); code != 200 || !strings.Contains(body, "single sign-on") {
		t.Errorf("signin: %d %s", code, body)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(base + "/auth/oidc/start")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != 302 || !strings.HasPrefix(loc, idp.URL()+"/authorize") ||
		!strings.Contains(loc, "redirect_uri="+neturl.QueryEscape(base+"/auth/oidc/callback")) {
		t.Errorf("start: %d %s", resp.StatusCode, loc)
	}
	if code, logs := stop(); code != 0 || !strings.Contains(logs, "sso=true") {
		t.Errorf("exit %d\n%s", code, logs)
	}
}

func TestServeRefusesToStartWithABrokenConfig(t *testing.T) {
	d := testdb.New(t)
	url := d.Pool().Config().ConnString()
	var out, errOut bytes.Buffer
	env := map[string]string{"TOWER_DATABASE_URL": url, "TOWER_BASE_URL": "http://localhost:1", "TOWER_SECRET": "short"}
	code := run(context.Background(), []string{"serve"}, func(k string) string { return env[k] }, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "TOWER_SECRET") || !strings.Contains(errOut.String(), "TOWER_SMTP_ADDR") {
		t.Errorf("exit %d: %s", code, errOut.String())
	}
	if code := run(context.Background(), []string{"serve", "-nope"}, func(string) string { return "" }, &out, &errOut); code != 1 {
		t.Errorf("a bad flag: %d", code)
	}
	fmt.Fprint(io.Discard, out.String())
}

// TestTelemetryFlowsFromTheReceiverToUsage runs the real program: an agent's export is accepted on the OTLP port and
// a moment later is usage for the member whose email it carried.
func TestTelemetryFlowsFromTheReceiverToUsage(t *testing.T) {
	d := testdb.New(t)
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	o, err := org.CreateOrganization(ctx, d, "acme", "Acme", "USD")
	if err != nil {
		t.Fatal(err)
	}
	op := org.Op{OrgID: o.ID, Actor: audit.System("test")}
	var token string
	if err := d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		unit, err := org.CreateUnit(ctx, tx, op, org.UnitInput{Name: "Company", Kind: "company"})
		if err != nil {
			return err
		}
		if _, err := org.CreateMember(ctx, tx, op, org.MemberInput{Email: "ann@acme.test", Name: "Ann", UnitID: unit.ID}); err != nil {
			return err
		}
		if err := org.EnableTool(ctx, tx, op, "claude_code"); err != nil {
			return err
		}
		_, token, err = ingest.CreateSource(ctx, tx, op, "claude_code", "laptops")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	otlpAddr := freeAddr(t)
	_, stop := startServerOn(t, d, map[string]string{"TOWER_OTLP_ADDR": otlpAddr})
	body, err := os.ReadFile("../../internal/otlp/testdata/claude_code_logs.json")
	if err != nil {
		t.Fatal(err)
	}
	post := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, "http://"+otlpAddr+"/v1/logs", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(o.ID + "." + strings.Repeat("x", 43)); code != 401 {
		t.Errorf("an unknown token: %d", code)
	}
	if code := post(token); code != 200 {
		t.Fatalf("export: %d", code)
	}
	count := func() (n int) {
		_ = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM usage_records WHERE member_id IS NOT NULL`).Scan(&n)
		})
		return n
	}
	deadline := time.Now().Add(15 * time.Second)
	for count() != 2 {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the export never became usage")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, out := stop(); code != 0 {
		t.Errorf("exit %d: %s", code, out)
	}
}

func TestSimulateSendsTelemetryToARunningServer(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := sim.DefaultConfig()
	cfg.People = 60
	company, err := sim.Generate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	o, err := sim.Load(ctx, d, company)
	if err != nil {
		t.Fatal(err)
	}
	otlpAddr := freeAddr(t)
	_, stop := startServerOn(t, d, map[string]string{"TOWER_OTLP_ADDR": otlpAddr})
	env := map[string]string{"TOWER_DATABASE_URL": d.Pool().Config().ConnString()}
	getenv := func(k string) string { return env[k] }

	var out, errOut bytes.Buffer
	args := []string{"simulate", "-org", o.Slug, "-endpoint", "http://" + otlpAddr, "-days", "4", "-scale", "0.2"}
	if code := run(ctx, args, getenv, &out, &errOut); code != 0 {
		stop()
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "sent ") || !strings.Contains(out.String(), "created a source") {
		t.Errorf("output: %s", out.String())
	}
	total := func() (n int) {
		_ = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COALESCE(sum(requests), 0)::int FROM usage_records`).Scan(&n)
		})
		return n
	}
	deadline := time.Now().Add(20 * time.Second)
	for total() == 0 {
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the simulated telemetry never became usage")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code, log := stop(); code != 0 {
		t.Errorf("exit %d: %s", code, log)
	}

	// The command refuses what it cannot do.
	for name, args := range map[string][]string{
		"no org":       {"simulate"},
		"unknown org":  {"simulate", "-org", "nobody"},
		"bad days":     {"simulate", "-org", o.Slug, "-days", "0"},
		"unreachable":  {"simulate", "-org", o.Slug, "-endpoint", "http://127.0.0.1:1", "-days", "1"},
		"unknown flag": {"simulate", "-nope"},
		"bad token":    {"simulate", "-org", o.Slug, "-endpoint", "http://" + otlpAddr, "-token", "nope", "-days", "1"},
	} {
		var o2, e2 bytes.Buffer
		if code := run(ctx, args, getenv, &o2, &e2); code == 0 {
			t.Errorf("%s: succeeded: %s", name, o2.String())
		}
	}
}
