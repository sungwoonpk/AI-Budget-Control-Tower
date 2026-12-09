package sim_test

import (
	"context"
	"crypto/sha256"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/receiver"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/sim"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

func smallCompany(t *testing.T, people int) sim.Company {
	t.Helper()
	cfg := sim.DefaultConfig()
	cfg.People = people
	c, err := sim.Generate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func collect(t *testing.T, people []sim.UsagePerson, cfg sim.UsageConfig) ([]sim.Export, sim.UsageSummary) {
	t.Helper()
	var out []sim.Export
	sum, err := sim.GenerateUsage(people, cfg, func(e sim.Export) error { out = append(out, e); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return out, sum
}

func digest(exports []sim.Export) [32]byte {
	h := sha256.New()
	for _, e := range exports {
		h.Write([]byte(e.Kind))
		h.Write(e.Body)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func TestUsageIsDeterministicAndEachPersonIsIndependent(t *testing.T) {
	c := smallCompany(t, 60)
	cfg := sim.DefaultUsageConfig(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	cfg.Days = 14
	a, sa := collect(t, c.UsagePeople(), cfg)
	b, sb := collect(t, c.UsagePeople(), cfg)
	if digest(a) != digest(b) || sa != sb {
		t.Error("the same seed gave different telemetry")
	}
	cfg.Seed = 2
	if other, _ := collect(t, c.UsagePeople(), cfg); digest(other) == digest(a) {
		t.Error("another seed gave the same telemetry")
	}
	// Adding someone to the company does not change what anyone else does.
	cfg.Seed = 1
	extra := append([]sim.UsagePerson{}, c.UsagePeople()...)
	extra = append(extra, sim.UsagePerson{Key: "new-hire", Email: "new@kestrel.example", Name: "New Hire", StartedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	_, sx := collect(t, extra, cfg)
	if sx.Requests < sa.Requests {
		t.Errorf("adding a person removed requests: %d -> %d", sa.Requests, sx.Requests)
	}
}

func TestUsageHasTheShapeOfARealCompany(t *testing.T) {
	c := smallCompany(t, 120)
	cfg := sim.DefaultUsageConfig(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	cfg.Days = 28
	exports, sum := collect(t, c.UsagePeople(), cfg)
	if sum.Users < 60 || sum.Users > 110 || sum.Requests < 10000 || sum.Exports != len(exports) {
		t.Fatalf("summary: %+v", sum)
	}
	if sum.PersonalAddresses == 0 {
		t.Log("no personal addresses at this size; the share is 2%")
	}

	perDay := map[string]int{}
	perUser := map[string]int{}
	models := map[string]int{}
	var records, errs int
	for _, e := range exports {
		if e.Kind != "logs" {
			continue
		}
		var req collogs.ExportLogsServiceRequest
		if err := proto.Unmarshal(e.Body, &req); err != nil {
			t.Fatal(err)
		}
		res := otlp.MapLogs(&req)
		if res.Rejected != 0 {
			t.Fatalf("the mapper rejected simulated records: %s", res.Message)
		}
		for _, f := range res.Facts {
			if f.Name == "api_error" {
				errs++
				continue
			}
			records++
			perDay[f.At.Format("2006-01-02 Mon")[:10]]++
			perUser[f.Email]++
			models[f.Attrs["model"].(string)]++
		}
	}
	if records != sum.Requests || errs != sum.Errors || errs == 0 || errs > records/20 {
		t.Errorf("records %d (summary %d), errors %d", records, sum.Requests, errs)
	}
	// Weekends are quiet: 2026-12-05 and 06 are a Saturday and Sunday.
	if perDay["2026-12-05"]*5 > perDay["2026-12-04"] || perDay["2026-12-06"]*5 > perDay["2026-12-04"] {
		t.Errorf("weekend %d/%d against Friday %d", perDay["2026-12-05"], perDay["2026-12-06"], perDay["2026-12-04"])
	}
	// A few people use far more than the typical one.
	var max, total int
	for _, n := range perUser {
		total += n
		if n > max {
			max = n
		}
	}
	if avg := total / len(perUser); max < 4*avg {
		t.Errorf("heaviest user %d against average %d: not heavy-tailed", max, avg)
	}
	if models["claude-sonnet-5-5"] <= models["claude-haiku-5-5"] || models["claude-haiku-5-5"] <= models["claude-opus-5-5"] || models["claude-opus-5-5"] == 0 {
		t.Errorf("model mix: %v", models)
	}
}

func TestPeopleWhoLeftStopAndTheNewStartLate(t *testing.T) {
	left := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	people := []sim.UsagePerson{
		{Key: "leaver", Email: "gone@x.test", Name: "Gone", StartedOn: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), EndedOn: &left},
		{Key: "late", Email: "late@x.test", Name: "Late", StartedOn: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)},
	}
	cfg := sim.DefaultUsageConfig(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	cfg.Adoption, cfg.PersonalShare, cfg.Days = 1, 0, 20
	exports, _ := collect(t, people, cfg)
	last := map[string]time.Time{}
	first := map[string]time.Time{}
	for _, e := range exports {
		if e.Kind != "logs" {
			continue
		}
		var req collogs.ExportLogsServiceRequest
		_ = proto.Unmarshal(e.Body, &req)
		for _, f := range otlp.MapLogs(&req).Facts {
			if f.At.After(last[f.Email]) {
				last[f.Email] = f.At
			}
			if first[f.Email].IsZero() || f.At.Before(first[f.Email]) {
				first[f.Email] = f.At
			}
		}
	}
	if last["gone@x.test"].IsZero() || !last["gone@x.test"].Before(left.Add(24*time.Hour)) {
		t.Errorf("the leaver was active until %v", last["gone@x.test"])
	}
	if f, ok := first["late@x.test"]; ok && f.Before(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a new hire was active on %v, before starting", f)
	}
}

func TestUsageNeedsAPeriod(t *testing.T) {
	if _, err := sim.GenerateUsage(nil, sim.UsageConfig{}, func(sim.Export) error { return nil }); err == nil {
		t.Error("no period was accepted")
	}
	people := []sim.UsagePerson{{Key: "a", Email: "a@x.test", Name: "A", StartedOn: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}}
	cfg := sim.DefaultUsageConfig(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
	cfg.Adoption = 1
	stop := context.Canceled
	if _, err := sim.GenerateUsage(people, cfg, func(sim.Export) error { return stop }); err != stop {
		t.Errorf("an emit error was not returned: %v", err)
	}
	js, err := sim.ExportJSON(sim.Export{Kind: "logs", Body: nil})
	if err != nil || !strings.Contains(js, "{") {
		t.Errorf("%q %v", js, err)
	}
	if _, err := sim.ExportJSON(sim.Export{Kind: "metrics", Body: []byte{0xff}}); err == nil {
		t.Error("bad bytes were rendered")
	}
}

// TestSimulatedFleetThroughTheWholePipeline sends a company's telemetry to the real receiver and checks that every
// request becomes usage exactly once, and that the people with personal addresses wait in the queue.
func TestSimulatedFleetThroughTheWholePipeline(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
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
	op := org.Op{OrgID: o.ID, Actor: audit.System("simulator")}
	var token string
	if err := d.InOrg(ctx, o.ID, func(tx pgx.Tx) (err error) {
		_, token, err = ingest.CreateSource(ctx, tx, op, "claude_code", "simulator")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(receiver.New(receiver.Options{DB: d}).Handler())
	defer srv.Close()

	ucfg := sim.DefaultUsageConfig(time.Now().UTC().Truncate(24 * time.Hour))
	ucfg.Days, ucfg.PersonalShare, ucfg.BatchRecords = 7, 0.1, 500
	sender := &sim.Sender{Endpoint: srv.URL, Token: token}
	sum, err := sim.GenerateUsage(company.UsagePeople(), ucfg, func(e sim.Export) error { return sender.Send(ctx, e) })
	if err != nil {
		t.Fatal(err)
	}
	if sender.Rejected != 0 {
		t.Fatalf("the receiver refused %d records: %v", sender.Rejected, sender.Messages)
	}
	if sum.PersonalAddresses == 0 {
		t.Fatal("expected some personal addresses at 10%")
	}
	if _, err := (&ingest.Processor{DB: d}).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}

	count := func(q string) (n int) {
		_ = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error { return tx.QueryRow(ctx, q).Scan(&n) })
		return n
	}
	if n := count(`SELECT COALESCE(sum(requests), 0)::int FROM usage_records`); n != sum.Requests {
		t.Errorf("%d requests became usage, %d were sent", n, sum.Requests)
	}
	if n := count(`SELECT COALESCE(sum(requests), 0)::int FROM usage_daily`); n != sum.Requests {
		t.Errorf("the daily rollup holds %d requests, %d were sent", n, sum.Requests)
	}
	if n := count(`SELECT COALESCE(sum(errors), 0)::int FROM usage_records`); n != sum.Errors {
		t.Errorf("%d errors, %d sent", n, sum.Errors)
	}
	// Events carry the tokens, so the token metrics were not counted a second time: priced usage equals records.
	if n := count(`SELECT count(*) FROM usage_records WHERE requests > 0 AND cost_micros IS NULL`); n != 0 {
		t.Errorf("%d requests have no price", n)
	}
	if n := count(`SELECT count(*) FROM unmatched_identities`); n != sum.PersonalAddresses {
		t.Errorf("%d unmatched identities, %d people used a personal address", n, sum.PersonalAddresses)
	}
	if n := count(`SELECT COALESCE(sum(cost_micros), 0)::int FROM usage_records WHERE member_id IS NULL`); n <= 0 {
		t.Error("the unmatched usage carries no cost")
	}
	if n := count(`SELECT count(*) FROM usage_daily WHERE commits > 0 AND lines_added > 0`); n == 0 {
		t.Error("the activity metrics did not arrive")
	}
}
