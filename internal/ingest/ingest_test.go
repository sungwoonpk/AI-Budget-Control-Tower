package ingest_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

var (
	ctx = context.Background()
	// The fixtures were captured on 9 December 2026.
	now = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
)

type env struct {
	d      *db.DB
	org    org.Organization
	op     org.Op
	unit   org.Unit
	source ingest.Source
	token  string
	proc   *ingest.Processor
}

func newEnv(t *testing.T, d *db.DB, slug string, tools ...string) *env {
	t.Helper()
	if d == nil {
		d = testdb.New(t)
	}
	o, err := org.CreateOrganization(ctx, d, slug, slug+" inc", "USD")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{d: d, org: o, op: org.Op{OrgID: o.ID, Actor: audit.System("test")}}
	e.proc = &ingest.Processor{DB: d, Now: func() time.Time { return now }}
	e.in(t, func(tx pgx.Tx) error {
		var err error
		if e.unit, err = org.CreateUnit(ctx, tx, e.op, org.UnitInput{Name: "Company", Kind: "company"}); err != nil {
			return err
		}
		for _, tool := range tools {
			if err := org.EnableTool(ctx, tx, e.op, tool); err != nil {
				return err
			}
		}
		e.source, e.token, err = ingest.CreateSource(ctx, tx, e.op, tools[0], "laptops")
		return err
	})
	return e
}

func (e *env) in(t *testing.T, fn func(tx pgx.Tx) error) {
	t.Helper()
	if err := e.d.InOrg(ctx, e.org.ID, fn); err != nil {
		t.Fatal(err)
	}
}

func (e *env) member(t *testing.T, email string) org.Member {
	t.Helper()
	var m org.Member
	e.in(t, func(tx pgx.Tx) error {
		var err error
		m, err = org.CreateMember(ctx, tx, e.op, org.MemberInput{Email: email, Name: email, UnitID: e.unit.ID})
		return err
	})
	return m
}

func (e *env) accept(t *testing.T, src ingest.Source, facts []otlp.Fact) ingest.Accepted {
	t.Helper()
	var acc ingest.Accepted
	e.in(t, func(tx pgx.Tx) error {
		var err error
		acc, err = ingest.Accept(ctx, tx, e.org.ID, src, facts, now, ingest.DefaultWindow)
		return err
	})
	return acc
}

func (e *env) process(t *testing.T) int {
	t.Helper()
	n, err := e.proc.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func scalar[T any](t *testing.T, e *env, query string, args ...any) T {
	t.Helper()
	var v T
	e.in(t, func(tx pgx.Tx) error { return tx.QueryRow(ctx, query, args...).Scan(&v) })
	return v
}

func claudeEvents(t *testing.T) []otlp.Fact {
	t.Helper()
	return load(t, "claude_code_logs.json", true)
}

func claudeMetrics(t *testing.T) []otlp.Fact {
	t.Helper()
	return load(t, "claude_code_metrics.json", false)
}

func load(t *testing.T, name string, logs bool) []otlp.Fact {
	t.Helper()
	b, err := os.ReadFile("../otlp/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if logs {
		req, err := otlp.DecodeLogs(otlp.JSON, b)
		if err != nil {
			t.Fatal(err)
		}
		return otlp.MapLogs(req).Facts
	}
	req, err := otlp.DecodeMetrics(otlp.JSON, b)
	if err != nil {
		t.Fatal(err)
	}
	return otlp.MapMetrics(req).Facts
}

// asPerson copies facts as if they came from someone else.
func asPerson(facts []otlp.Fact, email, account, suffix string) []otlp.Fact {
	out := make([]otlp.Fact, len(facts))
	for i, f := range facts {
		f.Email, f.AccountUUID, f.RecordID = email, account, f.RecordID+suffix
		out[i] = f
	}
	return out
}

func TestEventsBecomeUsageRecordsAndRollups(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	ann := e.member(t, "ann@acme.test")

	acc := e.accept(t, e.source, claudeEvents(t))
	if acc.Stored != 2 || acc.NotUsed != 0 || acc.Duplicates != 0 {
		t.Fatalf("accepted: %+v", acc)
	}
	// A retried export stores nothing new.
	if again := e.accept(t, e.source, claudeEvents(t)); again.Stored != 0 || again.Duplicates != 2 {
		t.Fatalf("retry: %+v", again)
	}
	if n := e.process(t); n != 2 {
		t.Fatalf("processed %d", n)
	}
	if n := e.process(t); n != 0 {
		t.Errorf("a second pass handled %d", n)
	}

	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE member_id = $1::uuid`, ann.ID); n != 2 {
		t.Fatalf("%d records for ann", n)
	}
	if cost := scalar[int64](t, e, `SELECT sum(cost_micros) FROM usage_records`); cost != 124+2671 {
		t.Errorf("cost %d", cost)
	}
	if p := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE price_version IS NOT NULL OR unpriced`); p != 0 {
		t.Errorf("%d records were priced although the tool reported cost", p)
	}
	// The rollups agree with the records.
	for _, table := range []string{"usage_hourly", "usage_daily"} {
		q := func(col string) int64 { return scalar[int64](t, e, `SELECT sum(`+col+`)::bigint FROM `+table) }
		if q("input_tokens") != 1176 || q("output_tokens") != 18 || q("cache_read_tokens") != 21771 || q("cache_write_tokens") != 12256 ||
			q("requests") != 2 || q("cost_micros") != 2795 {
			t.Errorf("%s: input %d output %d cost %d", table, q("input_tokens"), q("output_tokens"), q("cost_micros"))
		}
	}
	if d := scalar[string](t, e, `SELECT min(day)::text FROM usage_daily`); d != "2026-12-09" {
		t.Errorf("day %s", d)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM unmatched_identities`); n != 0 {
		t.Errorf("%d unmatched", n)
	}
	// Both records use the monthly partition for December.
	if n := scalar[int](t, e, `SELECT count(*) FROM pg_class WHERE relname = 'usage_records_2026_12'`); n != 1 {
		t.Error("the December partition is missing")
	}
	// The email was learned to belong to the account, so a record without an email finds the member.
	if n := scalar[int](t, e, `SELECT count(*) FROM identity_links WHERE kind = 'account_uuid' AND origin = 'auto' AND member_id = $1::uuid`, ann.ID); n != 1 {
		t.Errorf("auto links: %d", n)
	}
	noEmail := asPerson(claudeEvents(t)[:1], "", "11111111-2222-4333-8444-555555555555", "-b")
	e.accept(t, e.source, noEmail)
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE member_id = $1::uuid`, ann.ID); n != 3 {
		t.Errorf("a record with only the account id did not reach ann: %d", n)
	}
}

func TestSecondGuardAgainstDoubleCounting(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")
	e.accept(t, e.source, claudeEvents(t))
	e.process(t)
	// The inbox forgets after its retention; a very late retry must still not count twice.
	e.in(t, func(tx pgx.Tx) error { _, err := ingest.PurgeInbox(ctx, tx, 0); return err })
	if n := scalar[int](t, e, `SELECT count(*) FROM inbox`); n != 0 {
		t.Fatalf("inbox kept %d rows", n)
	}
	if acc := e.accept(t, e.source, claudeEvents(t)); acc.Stored != 2 {
		t.Fatalf("%+v", acc)
	}
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records`); n != 2 {
		t.Errorf("%d records after a late retry", n)
	}
	if c := scalar[int64](t, e, `SELECT sum(cost_micros)::bigint FROM usage_daily`); c != 2795 {
		t.Errorf("rollup cost %d", c)
	}
}

func TestUnmatchedUsageCountsThenMoves(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.accept(t, e.source, asPerson(claudeEvents(t), "bob@acme.test", "bbbbbbbb-2222-4333-8444-555555555555", "-bob"))
	e.process(t)

	var queue []ingest.Unmatched
	e.in(t, func(tx pgx.Tx) (err error) { queue, err = ingest.ListUnmatched(ctx, tx); return })
	if len(queue) != 1 || queue[0].Key != "email:bob@acme.test" || queue[0].Records != 2 || queue[0].CostMicro != 2795 ||
		queue[0].Status != "open" || len(queue[0].Tools) != 1 {
		t.Fatalf("queue: %+v", queue)
	}
	// Nothing is dropped: the usage is in the organization's totals with no member.
	if c := scalar[int64](t, e, `SELECT sum(cost_micros)::bigint FROM usage_daily WHERE member_id IS NULL`); c != 2795 {
		t.Errorf("unmatched cost in rollups: %d", c)
	}

	// Bob joins the directory. The next pass moves everything to him.
	bob := e.member(t, "bob@acme.test")
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM unmatched_identities`); n != 0 {
		t.Errorf("%d still queued", n)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE member_id = $1::uuid`, bob.ID); n != 2 {
		t.Errorf("%d records moved", n)
	}
	if c := scalar[int64](t, e, `SELECT COALESCE(sum(cost_micros), 0)::bigint FROM usage_daily WHERE member_id IS NULL`); c != 0 {
		t.Errorf("stale unmatched rollup: %d", c)
	}
	if c := scalar[int64](t, e, `SELECT sum(cost_micros)::bigint FROM usage_daily WHERE member_id = $1::uuid`, bob.ID); c != 2795 {
		t.Errorf("bob's rollup: %d", c)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM audit_log WHERE action = 'identity.resolve'`); n != 1 {
		t.Errorf("audit entries: %d", n)
	}
}

func TestAdministratorMapsAndUnmapsAnIdentity(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	ann := e.member(t, "ann@acme.test")
	other := e.member(t, "zed@acme.test")
	account := "cccccccc-2222-4333-8444-555555555555"
	e.accept(t, e.source, asPerson(claudeEvents(t), "", account, "-c"))
	e.process(t)
	key := "account_uuid:" + account

	if n := scalar[int](t, e, `SELECT count(*) FROM unmatched_identities WHERE identity_key = $1`, key); n != 1 {
		t.Fatalf("queue has %d", n)
	}
	// A bad key, a bad member, and an identity that is not queued are all refused.
	e.in(t, func(tx pgx.Tx) error {
		if _, err := ingest.MapIdentity(ctx, tx, e.op, "nonsense", ann.ID); !errors.Is(err, org.ErrInvalid) {
			t.Errorf("bad key: %v", err)
		}
		if _, err := ingest.MapIdentity(ctx, tx, e.op, key, "not-a-uuid"); !errors.Is(err, org.ErrInvalid) {
			t.Errorf("bad member: %v", err)
		}
		if _, err := ingest.MapIdentity(ctx, tx, e.op, "account_uuid:nobody", ann.ID); !errors.Is(err, org.ErrNotFound) {
			t.Errorf("unknown identity: %v", err)
		}
		return nil
	})

	var moved int
	e.in(t, func(tx pgx.Tx) (err error) { moved, err = ingest.MapIdentity(ctx, tx, e.op, key, ann.ID); return })
	if moved != 2 {
		t.Fatalf("moved %d", moved)
	}
	if c := scalar[int64](t, e, `SELECT sum(cost_micros)::bigint FROM usage_daily WHERE member_id = $1::uuid`, ann.ID); c != 2795 {
		t.Errorf("ann's rollup: %d", c)
	}
	// Later records from the account go straight to ann.
	e.accept(t, e.source, asPerson(claudeEvents(t)[:1], "", account, "-d"))
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE member_id = $1::uuid`, ann.ID); n != 3 {
		t.Errorf("ann has %d records", n)
	}

	// A mistake is undone: the records go back to the queue, and ann's totals shrink with them.
	e.in(t, func(tx pgx.Tx) (err error) { moved, err = ingest.UnmapIdentity(ctx, tx, e.op, key); return })
	if moved != 3 {
		t.Errorf("unmapped %d", moved)
	}
	if c := scalar[int64](t, e, `SELECT COALESCE(sum(cost_micros), 0)::bigint FROM usage_daily WHERE member_id = $1::uuid`, ann.ID); c != 0 {
		t.Errorf("ann still has %d", c)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM unmatched_identities WHERE identity_key = $1`, key); n != 1 {
		t.Errorf("not queued again: %d", n)
	}
	e.in(t, func(tx pgx.Tx) error {
		if _, err := ingest.UnmapIdentity(ctx, tx, e.op, key); !errors.Is(err, org.ErrNotFound) {
			t.Errorf("unmapping twice: %v", err)
		}
		_, err := ingest.MapIdentity(ctx, tx, e.op, key, other.ID)
		return err
	})
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE member_id = $1::uuid`, other.ID); n != 3 {
		t.Errorf("the second mapping moved %d", n)
	}

	// Ignoring keeps the usage and silences the queue entry.
	e.accept(t, e.source, asPerson(claudeEvents(t)[:1], "", "dddddddd-2222-4333-8444-555555555555", "-e"))
	e.process(t)
	e.in(t, func(tx pgx.Tx) error {
		if err := ingest.SetIdentityStatus(ctx, tx, e.op, "account_uuid:dddddddd-2222-4333-8444-555555555555", "ignored"); err != nil {
			return err
		}
		if err := ingest.SetIdentityStatus(ctx, tx, e.op, "account_uuid:nope", "ignored"); !errors.Is(err, org.ErrNotFound) {
			t.Errorf("ignore unknown: %v", err)
		}
		if err := ingest.SetIdentityStatus(ctx, tx, e.op, key, "bogus"); !errors.Is(err, org.ErrInvalid) {
			t.Errorf("bad status: %v", err)
		}
		return nil
	})
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE member_id IS NULL`); n != 1 {
		t.Errorf("ignored identity lost its usage: %d", n)
	}
}

func TestEventsWithoutAnyIdentityStillCount(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	facts := asPerson(claudeEvents(t)[:1], "", "", "-x")
	facts[0].Device = ""
	e.accept(t, e.source, facts)
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM unmatched_identities WHERE identity_key = 'device:unknown'`); n != 1 {
		t.Errorf("queue: %d", n)
	}
}

func TestPricingFillsInWhereTheToolReportsNoCost(t *testing.T) {
	e := newEnv(t, nil, "acme", "gemini_cli")
	e.member(t, "bob@acme.test")
	at := now.Add(-time.Hour)
	fact := func(id, model string, in, out int64) otlp.Fact {
		return otlp.Fact{Tool: otlp.ToolGeminiCLI, Kind: otlp.KindEvent, Name: "api_response", At: at, Email: "bob@acme.test",
			RecordID: id, Attrs: map[string]any{"model": model, "input_token_count": in, "output_token_count": out}}
	}
	e.accept(t, e.source, []otlp.Fact{fact("a", "gemini-2.5-flash", 1_000_000, 200_000), fact("b", "gemini-9-future", 500, 5)})
	e.process(t)

	var cost, version *int64
	var basis *string
	e.in(t, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT cost_micros, cost_basis, price_version FROM usage_records WHERE record_id = 'a'`).Scan(&cost, &basis, &version)
	})
	// 1M input at 0.30 + 0.2M output at 2.50 = 0.80, from the simulated table version 1.
	if cost == nil || *cost != 800_000 || basis == nil || *basis != "estimated" || version == nil || *version != 1 {
		t.Errorf("priced record: %v %v %v", cost, basis, version)
	}
	var unpriced bool
	var c2 *int64
	e.in(t, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT unpriced, cost_micros FROM usage_records WHERE record_id = 'b'`).Scan(&unpriced, &c2)
	})
	if !unpriced || c2 != nil {
		t.Errorf("a model without a price: unpriced=%v cost=%v", unpriced, c2)
	}
	if n := scalar[int](t, e, `SELECT sum(unpriced_records)::int FROM usage_daily`); n != 1 {
		t.Errorf("unpriced in rollup: %d", n)
	}
	if label := scalar[string](t, e, `SELECT label FROM price_versions WHERE version = 1`); !strings.Contains(label, "simulated") {
		t.Errorf("the seeded prices must say they are simulated: %q", label)
	}
	e.in(t, func(tx pgx.Tx) error {
		b, err := ingest.LoadPrices(ctx, tx)
		if err != nil {
			return err
		}
		if !b.Simulated || b.Version != 1 || len(b.Models()) != 6 {
			t.Errorf("price book: %+v", b)
		}
		return nil
	})
}

func TestMetricsModeCountsMetricsOnce(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")

	// Counting events (the default): the token and cost metrics are not used, the rest is.
	acc := e.accept(t, e.source, claudeMetrics(t))
	if acc.NotUsed == 0 || acc.Stored == 0 {
		t.Fatalf("events mode: %+v", acc)
	}
	e.process(t)
	if n := scalar[int64](t, e, `SELECT COALESCE(sum(input_tokens + output_tokens), 0)::bigint FROM usage_records`); n != 0 {
		t.Errorf("token metrics counted in events mode: %d", n)
	}

	e.in(t, func(tx pgx.Tx) error {
		if err := ingest.SetUsageSource(ctx, tx, e.op, "claude_code", "bogus"); !errors.Is(err, org.ErrInvalid) {
			t.Errorf("bad usage source: %v", err)
		}
		if err := ingest.SetUsageSource(ctx, tx, e.op, "cursor", "metrics"); !errors.Is(err, org.ErrNotFound) {
			t.Errorf("tool not enabled: %v", err)
		}
		if err := ingest.SetUsageSource(ctx, tx, e.op, "claude_code", "events"); err != nil { // no change, no audit entry
			t.Error(err)
		}
		return ingest.SetUsageSource(ctx, tx, e.op, "claude_code", "metrics")
	})
	// The same export again now counts tokens and cost from the metrics; the retry only adds what events mode skipped.
	var src ingest.Source
	e.in(t, func(tx pgx.Tx) (err error) { src, err = ingest.GetSource(ctx, tx, e.source.ID); return })
	if src.UsageSource != "metrics" {
		t.Fatalf("usage source %q", src.UsageSource)
	}
	e.accept(t, src, claudeMetrics(t))
	e.accept(t, src, claudeEvents(t)) // events are not counted any more
	e.process(t)
	if n := scalar[int64](t, e, `SELECT sum(input_tokens + output_tokens + cache_read_tokens + cache_write_tokens)::bigint FROM usage_records`); n != 35221 {
		t.Errorf("tokens %d", n)
	}
	if c := scalar[int64](t, e, `SELECT sum(cost_micros)::bigint FROM usage_records`); c != 2795 {
		t.Errorf("cost %d, counted from events and metrics both?", c)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE requests > 0`); n != 0 {
		t.Errorf("%d request counts in metrics mode", n)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM audit_log WHERE action = 'tool.usage_source'`); n != 1 {
		t.Errorf("audit entries: %d", n)
	}
}

func TestChangingTheUsageSourceSkipsWhatIsStillQueued(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")
	e.accept(t, e.source, claudeEvents(t))
	e.in(t, func(tx pgx.Tx) error { return ingest.SetUsageSource(ctx, tx, e.op, "claude_code", "metrics") })
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records`); n != 0 {
		t.Errorf("%d records", n)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM inbox WHERE outcome = 'skipped'`); n != 2 {
		t.Errorf("skipped %d", n)
	}
}

func TestTimestampWindowAndPartitions(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")
	one := func(id string, at time.Time) []otlp.Fact {
		f := claudeEvents(t)[0]
		f.At, f.RecordID = at, id
		return []otlp.Fact{f}
	}
	old, future := now.AddDate(-1, 0, 0), now.Add(3*24*time.Hour)
	if acc := e.accept(t, e.source, append(one("old", old), one("future", future)...)); acc.OutOfWindow != 2 || acc.Stored != 0 {
		t.Errorf("window: %+v", acc)
	}
	// A backfill (the simulator's history) widens the window, and the partitions appear as needed.
	e.in(t, func(tx pgx.Tx) error {
		acc, err := ingest.Accept(ctx, tx, e.org.ID, e.source, append(one("old", old), one("older", now.AddDate(0, -3, 0))...), now,
			ingest.Window{MaxAge: 3 * 365 * 24 * time.Hour, MaxAhead: time.Hour})
		if acc.Stored != 2 {
			t.Errorf("backfill: %+v", acc)
		}
		return err
	})
	e.process(t)
	for _, part := range []string{"usage_records_2025_12", "usage_records_2026_09"} {
		if n := scalar[int](t, e, `SELECT count(*) FROM pg_class WHERE relname = $1`, part); n != 1 {
			t.Errorf("missing partition %s", part)
		}
	}
	// The database refuses to make a partition for an absurd timestamp, whatever the caller.
	for _, ts := range []string{"1999-01-01", "2090-01-01"} {
		err := e.d.InOrg(ctx, e.org.ID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT ensure_usage_partition($1::timestamptz)`, ts)
			return err
		})
		if err == nil {
			t.Errorf("a partition for %s was made", ts)
		}
	}
	// A fact that slipped past the window with a nonsensical time is refused by the processor, not fatal to the batch.
	e.in(t, func(tx pgx.Tx) error {
		f := claudeEvents(t)[0]
		f.At, f.RecordID = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), "ancient"
		_, err := ingest.Accept(ctx, tx, e.org.ID, e.source, []otlp.Fact{f}, now, ingest.Window{MaxAge: 100 * 365 * 24 * time.Hour, MaxAhead: time.Hour})
		return err
	})
	e.process(t)
	if n := scalar[int](t, e, `SELECT count(*) FROM inbox WHERE outcome = 'refused'`); n != 1 {
		t.Errorf("refused %d", n)
	}
}

func TestSourcesAuthenticateAndRevoke(t *testing.T) {
	d := testdb.New(t)
	a := newEnv(t, d, "acme", "claude_code")
	b := newEnv(t, d, "beta", "claude_code")

	orgID, src, err := ingest.Authenticate(ctx, d, a.token)
	if err != nil || orgID != a.org.ID || src.ID != a.source.ID || src.ToolID != "claude_code" || src.UsageSource != "events" {
		t.Fatalf("%v %v %+v", err, orgID, src)
	}
	if len(a.token) < 80 || !strings.HasSuffix(a.token, src.TokenHint) || strings.Contains(a.token, src.ID) {
		t.Errorf("token %q hint %q", a.token, src.TokenHint)
	}
	secretA := a.token[strings.Index(a.token, ".")+1:]
	for name, tok := range map[string]string{
		"empty":            "",
		"no dot":           "abc",
		"wrong secret":     a.org.ID + "." + strings.Repeat("a", 43),
		"short secret":     a.org.ID + ".abc",
		"other org prefix": b.org.ID + "." + secretA,
		"not a uuid":       "zzzz." + secretA,
	} {
		if _, _, err := ingest.Authenticate(ctx, d, tok); !errors.Is(err, ingest.ErrBadSourceToken) {
			t.Errorf("%s: %v", name, err)
		}
	}

	a.in(t, func(tx pgx.Tx) error {
		if err := ingest.RevokeSource(ctx, tx, a.op, a.source.ID); err != nil {
			return err
		}
		if err := ingest.RevokeSource(ctx, tx, a.op, a.source.ID); !errors.Is(err, org.ErrConflict) {
			t.Errorf("revoke twice: %v", err)
		}
		if err := ingest.RevokeSource(ctx, tx, a.op, "not-a-uuid"); !errors.Is(err, org.ErrNotFound) {
			t.Errorf("revoke unknown: %v", err)
		}
		list, err := ingest.ListSources(ctx, tx)
		if err != nil || len(list) != 1 || list[0].RevokedAt == nil {
			t.Errorf("list: %v %+v", err, list)
		}
		return nil
	})
	// Sources need an enabled tool (a failed statement ends its transaction, so this has one of its own).
	err = a.d.InOrg(ctx, a.org.ID, func(tx pgx.Tx) error {
		_, _, err := ingest.CreateSource(ctx, tx, a.op, "cursor", "x")
		return err
	})
	if !errors.Is(err, org.ErrInvalid) {
		t.Errorf("tool not enabled: %v", err)
	}
	if _, _, err := ingest.Authenticate(ctx, d, a.token); !errors.Is(err, ingest.ErrBadSourceToken) {
		t.Errorf("revoked token: %v", err)
	}
	// Revoking one organization's source did not touch the other's.
	if _, _, err := ingest.Authenticate(ctx, d, b.token); err != nil {
		t.Errorf("other organization: %v", err)
	}
	a.in(t, func(tx pgx.Tx) error {
		if _, _, err := ingest.CreateSource(ctx, tx, a.op, "claude_code", "  "); !errors.Is(err, org.ErrInvalid) {
			t.Errorf("blank name: %v", err)
		}
		return nil
	})
}

func TestDeliveryNotesAreThrottled(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.in(t, func(tx pgx.Tx) error {
		if err := ingest.RecordDelivery(ctx, tx, e.source.ID, ""); err != nil {
			return err
		}
		var first time.Time
		if err := tx.QueryRow(ctx, `SELECT last_received_at FROM sources`).Scan(&first); err != nil {
			return err
		}
		if err := ingest.RecordDelivery(ctx, tx, e.source.ID, ""); err != nil {
			return err
		}
		var second time.Time
		if err := tx.QueryRow(ctx, `SELECT last_received_at FROM sources`).Scan(&second); err != nil {
			return err
		}
		if !first.Equal(second) {
			t.Error("a second delivery within 30 seconds rewrote the row")
		}
		return ingest.RecordDelivery(ctx, tx, e.source.ID, strings.Repeat("x", 900))
	})
	if n := scalar[int](t, e, `SELECT length(last_problem) FROM sources`); n != 500 {
		t.Errorf("problem text kept %d characters", n)
	}
}

func TestOrganizationsSeeOnlyTheirOwnUsage(t *testing.T) {
	d := testdb.New(t)
	a := newEnv(t, d, "acme", "claude_code")
	b := newEnv(t, d, "beta", "claude_code")
	a.member(t, "ann@acme.test")
	a.accept(t, a.source, claudeEvents(t))
	if n := a.process(t); n != 2 {
		t.Fatalf("processed %d", n)
	}
	for _, table := range []string{"usage_records", "usage_hourly", "usage_daily", "inbox", "sources", "identity_links"} {
		if n := scalar[int](t, b, `SELECT count(*) FROM `+table); table != "sources" && n != 0 {
			t.Errorf("beta sees %d rows of %s", n, table)
		}
	}
	// Beta cannot write into Acme's usage, even by naming the organization.
	err := d.InOrg(ctx, b.org.ID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO inbox (org_id, source_id, record_id, fact) VALUES ($1::uuid, $2::uuid, 'x', '{}')`, a.org.ID, a.source.ID)
		return err
	})
	if err == nil {
		t.Error("an organization wrote into another's inbox")
	}
}

func TestApplicationRoleCannotRewriteUsage(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")
	e.accept(t, e.source, claudeEvents(t))
	e.process(t)
	for _, q := range []string{
		`UPDATE usage_records SET cost_micros = 0`,
		`UPDATE usage_records SET identity_key = 'email:x@y.test'`,
		`DELETE FROM usage_records`,
		`SELECT count(*) FROM usage_records_2026_12`,
		`UPDATE prices SET input_micros_per_mtok = 0`,
		`INSERT INTO price_versions VALUES (2, 'x', false, now())`,
	} {
		err := e.d.InOrg(ctx, e.org.ID, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, q); return err })
		if err == nil {
			t.Errorf("allowed: %s", q)
		}
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records WHERE cost_micros > 0`); n != 2 {
		t.Errorf("usage changed: %d", n)
	}
}

func TestSeveralProcessorsShareTheWork(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")
	var facts []otlp.Fact
	for i := 0; i < 25; i++ {
		facts = append(facts, asPerson(claudeEvents(t), "ann@acme.test", "11111111-2222-4333-8444-555555555555", string(rune('a'+i)))...)
	}
	e.accept(t, e.source, facts)
	p1 := &ingest.Processor{DB: e.d, Batch: 7, Now: func() time.Time { return now }}
	p2 := &ingest.Processor{DB: e.d, Batch: 7, Now: func() time.Time { return now }}
	errs := make(chan error, 2)
	for _, p := range []*ingest.Processor{p1, p2} {
		go func() { _, err := p.RunOnce(ctx); errs <- err }()
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	// Whatever one processor skipped because the other held the organization is picked up by the next pass.
	if _, err := p1.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM usage_records`); n != 50 {
		t.Errorf("%d records, want 50", n)
	}
	if n := scalar[int](t, e, `SELECT count(*) FROM inbox WHERE processed_at IS NULL`); n != 0 {
		t.Errorf("%d unprocessed", n)
	}
	if c := scalar[int64](t, e, `SELECT sum(cost_micros)::bigint FROM usage_daily`); c != 50*2795/2 {
		t.Errorf("rollup cost %d", c)
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	e := newEnv(t, nil, "acme", "claude_code")
	e.member(t, "ann@acme.test")
	e.accept(t, e.source, claudeEvents(t))
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.proc.Run(runCtx, 20*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for scalar[int](t, e, `SELECT count(*) FROM usage_records`) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("the running processor did not handle the inbox")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
