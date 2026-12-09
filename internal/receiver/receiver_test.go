package receiver_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/receiver"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
)

var (
	ctx = context.Background()
	now = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
)

type env struct {
	d     *db.DB
	orgID string
	src   ingest.Source
	token string
	srv   *httptest.Server
}

func setup(t *testing.T, opts receiver.Options) *env {
	t.Helper()
	d := testdb.New(t)
	o, err := org.CreateOrganization(ctx, d, "acme", "Acme", "USD")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{d: d, orgID: o.ID}
	op := org.Op{OrgID: o.ID, Actor: audit.System("test")}
	err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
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
		e.src, e.token, err = ingest.CreateSource(ctx, tx, op, "claude_code", "laptops")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	opts.DB, opts.Now = d, func() time.Time { return now }
	if opts.Now == nil {
		opts.Now = func() time.Time { return now }
	}
	e.srv = httptest.NewServer(receiver.New(opts).Handler())
	t.Cleanup(e.srv.Close)
	return e
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../otlp/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type reply struct {
	status int
	header http.Header
	body   string
}

func (e *env) post(t *testing.T, path, contentType string, body []byte, hdr map[string]string) reply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return reply{resp.StatusCode, resp.Header, buf.String()}
}

func count(t *testing.T, e *env, q string) int {
	t.Helper()
	var n int
	if err := e.d.InOrg(ctx, e.orgID, func(tx pgx.Tx) error { return tx.QueryRow(ctx, q).Scan(&n) }); err != nil {
		t.Fatal(err)
	}
	return n
}

func process(t *testing.T, e *env) {
	t.Helper()
	p := &ingest.Processor{DB: e.d, Now: func() time.Time { return now }}
	if _, err := p.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
}

const jsonType = "application/json"

func TestLogsInJSONProtobufAndGzip(t *testing.T) {
	e := setup(t, receiver.Options{})
	logs := fixture(t, "claude_code_logs.json")

	r := e.post(t, "/v1/logs", jsonType, logs, nil)
	if r.status != 200 || strings.TrimSpace(r.body) != "{}" || r.header.Get("Content-Type") != jsonType {
		t.Fatalf("json: %d %q %v", r.status, r.body, r.header)
	}
	if n := count(t, e, `SELECT count(*) FROM inbox`); n != 2 {
		t.Fatalf("inbox has %d", n)
	}

	// The same facts as protobuf, and gzip-compressed, are the same facts: nothing new is stored.
	msg, err := otlp.DecodeLogs(otlp.JSON, logs)
	if err != nil {
		t.Fatal(err)
	}
	wire, _ := proto.Marshal(msg)
	r = e.post(t, "/v1/logs", "application/x-protobuf", wire, nil)
	if r.status != 200 || r.header.Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("protobuf: %d %q", r.status, r.body)
	}
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(wire)
	_ = w.Close()
	r = e.post(t, "/v1/logs", "application/x-protobuf", gz.Bytes(), map[string]string{"Content-Encoding": "gzip"})
	if r.status != 200 {
		t.Fatalf("gzip: %d %q", r.status, r.body)
	}
	if n := count(t, e, `SELECT count(*) FROM inbox`); n != 2 {
		t.Errorf("a retry stored more: %d", n)
	}

	process(t, e)
	if n := count(t, e, `SELECT count(*) FROM usage_records WHERE member_id IS NOT NULL`); n != 2 {
		t.Errorf("%d usage records", n)
	}
	if n := count(t, e, `SELECT count(*) FROM sources WHERE last_received_at IS NOT NULL AND last_problem IS NULL`); n != 1 {
		t.Errorf("delivery was not noted: %d", n)
	}
}

func TestMetrics(t *testing.T) {
	e := setup(t, receiver.Options{})
	if r := e.post(t, "/v1/metrics", jsonType, fixture(t, "claude_code_metrics.json"), nil); r.status != 200 || strings.TrimSpace(r.body) != "{}" {
		t.Fatalf("%d %q", r.status, r.body)
	}
	process(t, e)
	// Events are the default, so only the activity metrics were kept (sessions here).
	if n := count(t, e, `SELECT sum(sessions)::int FROM usage_records`); n != 1 {
		t.Errorf("sessions %d", n)
	}
}

func TestPartialSuccessIsReportedNotRetried(t *testing.T) {
	e := setup(t, receiver.Options{})

	// Cumulative metrics: refused with the setting that fixes it.
	msg, _ := otlp.DecodeMetrics(otlp.JSON, fixture(t, "claude_code_metrics.json"))
	for _, rm := range msg.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				m.GetSum().AggregationTemporality = metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
			}
		}
	}
	wire, _ := proto.Marshal(msg)
	r := e.post(t, "/v1/metrics", "application/x-protobuf", wire, nil)
	if r.status != 200 || !strings.Contains(r.body, "TEMPORALITY_PREFERENCE=delta") {
		t.Fatalf("cumulative: %d %q", r.status, r.body)
	}
	if n := count(t, e, `SELECT count(*) FROM sources WHERE last_problem LIKE '%TEMPORALITY_PREFERENCE=delta%'`); n != 1 {
		t.Errorf("the problem was not noted on the source")
	}

	// Another tool's events sent with this source's token.
	other := strings.ReplaceAll(string(fixture(t, "claude_code_logs.json")), "claude_code.api_request", "gemini_cli.api_response")
	r = e.post(t, "/v1/logs", jsonType, []byte(other), nil)
	var out struct {
		PartialSuccess struct {
			RejectedLogRecords string `json:"rejectedLogRecords"`
			ErrorMessage       string `json:"errorMessage"`
		} `json:"partialSuccess"`
	}
	if err := json.Unmarshal([]byte(r.body), &out); err != nil || r.status != 200 {
		t.Fatalf("%d %q %v", r.status, r.body, err)
	}
	if out.PartialSuccess.RejectedLogRecords != "2" || !strings.Contains(out.PartialSuccess.ErrorMessage, "another tool") {
		t.Errorf("%+v", out)
	}
	if n := count(t, e, `SELECT count(*) FROM inbox`); n != 0 {
		t.Errorf("another tool's facts were stored: %d", n)
	}
}

func TestTimestampsOutsideTheWindowAreRefusedWithAReason(t *testing.T) {
	e := setup(t, receiver.Options{Window: ingest.Window{MaxAge: 24 * time.Hour, MaxAhead: time.Hour}})
	// The fixture is from 9 December 08:49 UTC; "now" is the 10th at 08:00 and the window is a day: still inside.
	if r := e.post(t, "/v1/logs", jsonType, fixture(t, "claude_code_logs.json"), nil); strings.Contains(r.body, "partialSuccess") {
		t.Fatalf("inside the window: %q", r.body)
	}
	e2 := setup(t, receiver.Options{Window: ingest.Window{MaxAge: time.Hour, MaxAhead: time.Hour}})
	r := e2.post(t, "/v1/logs", jsonType, fixture(t, "claude_code_logs.json"), nil)
	if !strings.Contains(r.body, "outside the accepted window") || !strings.Contains(r.body, `"2"`) {
		t.Errorf("outside the window: %q", r.body)
	}
}

func TestRefusals(t *testing.T) {
	e := setup(t, receiver.Options{BadTokensPerMinute: 3, RequestsPerMinute: 1000})
	logs := fixture(t, "claude_code_logs.json")
	good := e.token

	for name, hdr := range map[string]map[string]string{
		"no header":    {"Authorization": ""},
		"wrong scheme": {"Authorization": "Basic " + good},
		"empty bearer": {"Authorization": "Bearer "},
	} {
		r := e.post(t, "/v1/logs", jsonType, logs, hdr)
		if r.status != 401 || r.header.Get("WWW-Authenticate") == "" || strings.Contains(r.body, good) {
			t.Errorf("%s: %d %q", name, r.status, r.body)
		}
	}
	// An unknown token is the fourth miss, one more than the address is allowed; the next attempt, even with a good
	// token, waits.
	e.token = e.orgID + "." + strings.Repeat("a", 43)
	if r := e.post(t, "/v1/logs", jsonType, logs, nil); r.status != 401 {
		t.Errorf("unknown token: %d", r.status)
	}
	e.token = good
	if r := e.post(t, "/v1/logs", jsonType, logs, nil); r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Errorf("after repeated misses: %d %v", r.status, r.header)
	}

	// A fresh receiver for the content checks, so the miss counter does not get in the way.
	e = setup(t, receiver.Options{})
	if r := e.post(t, "/v1/logs", "text/plain", logs, nil); r.status != 415 {
		t.Errorf("content type: %d", r.status)
	}
	if r := e.post(t, "/v1/logs", jsonType, []byte("{nope"), nil); r.status != 400 || strings.Contains(r.body, "nope") {
		t.Errorf("bad json: %d %q", r.status, r.body)
	}
	if r := e.post(t, "/v1/metrics", "application/x-protobuf", []byte{0xff, 0xff}, nil); r.status != 400 {
		t.Errorf("bad protobuf: %d", r.status)
	}
	if r := e.post(t, "/v1/logs", jsonType, logs, map[string]string{"Content-Encoding": "gzip"}); r.status != 400 {
		t.Errorf("claimed gzip: %d", r.status)
	}
	big := append([]byte(`{"resourceLogs":[],"pad":"`), bytes.Repeat([]byte("a"), otlp.MaxBody+10)...)
	if r := e.post(t, "/v1/logs", jsonType, big, nil); r.status != 413 {
		t.Errorf("too large: %d", r.status)
	}
	resp, err := http.Get(e.srv.URL + "/v1/logs")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", resp.StatusCode)
	}
	if resp, err := http.Get(e.srv.URL + "/healthz"); err != nil || resp.StatusCode != 200 {
		t.Errorf("healthz: %v", err)
	} else {
		_ = resp.Body.Close()
	}
}

func TestRevokedTokenAndRateLimitPerSource(t *testing.T) {
	e := setup(t, receiver.Options{RequestsPerMinute: 2})
	logs := fixture(t, "claude_code_logs.json")
	for i := 0; i < 2; i++ {
		if r := e.post(t, "/v1/logs", jsonType, logs, nil); r.status != 200 {
			t.Fatalf("request %d: %d", i, r.status)
		}
	}
	if r := e.post(t, "/v1/logs", jsonType, logs, nil); r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Errorf("third request: %d", r.status)
	}

	e = setup(t, receiver.Options{})
	err := e.d.InOrg(ctx, e.orgID, func(tx pgx.Tx) error {
		return ingest.RevokeSource(ctx, tx, org.Op{OrgID: e.orgID, Actor: audit.System("test")}, e.src.ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := e.post(t, "/v1/logs", jsonType, logs, nil); r.status != 401 {
		t.Errorf("revoked: %d", r.status)
	}
}

func TestDatabaseOutageIsRetryable(t *testing.T) {
	e := setup(t, receiver.Options{})
	e.d.Close()
	r := e.post(t, "/v1/logs", jsonType, fixture(t, "claude_code_logs.json"), nil)
	if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") == "" {
		t.Errorf("%d %v", r.status, r.header)
	}
}
