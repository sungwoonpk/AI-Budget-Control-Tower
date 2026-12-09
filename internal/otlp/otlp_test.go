package otlp

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func kvStr(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}

func kvNum(k string, v int64) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v}}}
}

func resourceOf(kvs []*common.KeyValue) *resourcepb.Resource {
	return &resourcepb.Resource{Attributes: kvs}
}

func logReq(resource []*common.KeyValue, recs ...*logs.LogRecord) *collogs.ExportLogsServiceRequest {
	return &collogs.ExportLogsServiceRequest{ResourceLogs: []*logs.ResourceLogs{{
		Resource: resourceOf(resource), ScopeLogs: []*logs.ScopeLogs{{LogRecords: recs}}}}}
}

func rec(body string, at time.Time, kvs ...*common.KeyValue) *logs.LogRecord {
	return &logs.LogRecord{TimeUnixNano: uint64(at.UnixNano()), Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: body}}, Attributes: kvs}
}

func TestClaudeCodeEventsFromARealCapture(t *testing.T) {
	// testdata/claude_code_logs.json was recorded from Claude Code 2.1.314 on 2026-12-09 and scrubbed of identities.
	req, err := DecodeLogs(JSON, fixture(t, "claude_code_logs.json"))
	if err != nil {
		t.Fatal(err)
	}
	res := MapLogs(req)
	if res.Rejected != 0 {
		t.Fatalf("rejected %d: %s", res.Rejected, res.Message)
	}
	if len(res.Facts) != 2 {
		t.Fatalf("%d facts, want the two api_request events: %+v", len(res.Facts), res.Facts)
	}
	f := res.Facts[0]
	if f.Tool != ToolClaudeCode || f.Kind != KindEvent || f.Name != "api_request" || f.Email != "ann@acme.test" ||
		f.AccountUUID != "11111111-2222-4333-8444-555555555555" || f.Org != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" {
		t.Errorf("fact: %+v", f)
	}
	if f.Attrs["model"] != "claude-haiku-5-5" || f.Attrs["input_tokens"] != int64(1174) || f.Attrs["output_tokens"] != int64(14) ||
		f.Attrs["cost_usd_micros"] != int64(124) || f.Attrs["request_id"] != "req_011ChrVfS5CABoJi6xFKCTCU" {
		t.Errorf("attrs: %+v", f.Attrs)
	}
	if got := res.Facts[1].Attrs["cache_read_tokens"]; got != int64(21771) {
		t.Errorf("cache read tokens: %v", got)
	}
	if f.RecordID == "" || f.RecordID == res.Facts[1].RecordID {
		t.Errorf("record ids: %q %q", f.RecordID, res.Facts[1].RecordID)
	}
	if len(f.SessionHash) != 16 || strings.Contains(f.SessionHash, "9999") {
		t.Errorf("the session id must be hashed: %q", f.SessionHash)
	}
	// The events the product does not use were counted and left out, not stored.
	if res.Dropped["event not used"] != 6 {
		t.Errorf("dropped: %v", res.Dropped)
	}
	raw, _ := json.Marshal(res.Facts)
	for _, secret := range []string{"99999999-8888", "REDACTED", "generate_session_title_x", "terminal.type"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("a fact contains %q: %s", secret, raw)
		}
	}
}

func TestClaudeCodeMetricsFromARealCapture(t *testing.T) {
	req, err := DecodeMetrics(JSON, fixture(t, "claude_code_metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	res := MapMetrics(req)
	if res.Rejected != 0 || len(res.Facts) != 12 {
		t.Fatalf("%d facts, %d rejected (%s)", len(res.Facts), res.Rejected, res.Message)
	}
	var tokens, cacheRead, sessions float64
	types := map[string]bool{}
	ids := map[string]bool{}
	for _, f := range res.Facts {
		if ids[f.RecordID] {
			t.Errorf("two data points share an id: %+v", f)
		}
		ids[f.RecordID] = true
		switch f.Name {
		case "token.usage":
			types[f.Attrs["type"].(string)] = true
			tokens += f.Value
			if f.Attrs["type"] == "cacheRead" {
				cacheRead += f.Value
			}
		case "session.count":
			sessions += f.Value
		}
	}
	if tokens != 1174+14+0+0+2+4+21771+12256 || cacheRead != 21771 || sessions != 1 {
		t.Errorf("tokens %v cacheRead %v sessions %v", tokens, cacheRead, sessions)
	}
	if len(types) != 4 {
		t.Errorf("token types: %v", types)
	}
}

func TestProtobufAndJSONGiveTheSameFacts(t *testing.T) {
	asJSON, err := DecodeLogs(JSON, fixture(t, "claude_code_logs.json"))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := proto.Marshal(asJSON)
	if err != nil {
		t.Fatal(err)
	}
	asProto, err := DecodeLogs(Protobuf, wire)
	if err != nil {
		t.Fatal(err)
	}
	a, b := MapLogs(asJSON), MapLogs(asProto)
	ja, _ := json.Marshal(a.Facts)
	jb, _ := json.Marshal(b.Facts)
	if string(ja) != string(jb) || len(a.Facts) != 2 {
		t.Errorf("JSON and protobuf differ:\n%s\n%s", ja, jb)
	}
}

func TestSendingTheSameExportTwiceGivesTheSameIDs(t *testing.T) {
	req, _ := DecodeMetrics(JSON, fixture(t, "claude_code_metrics.json"))
	a, b := MapMetrics(req), MapMetrics(req)
	for i := range a.Facts {
		if a.Facts[i].RecordID != b.Facts[i].RecordID {
			t.Fatalf("ids differ for the same data point %d", i)
		}
	}
}

func TestCumulativeMetricsAreRejectedWithAnExplanation(t *testing.T) {
	req, _ := DecodeMetrics(JSON, fixture(t, "claude_code_metrics.json"))
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				m.GetSum().AggregationTemporality = metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
			}
		}
	}
	res := MapMetrics(req)
	if len(res.Facts) != 0 || res.Rejected != 12 || !strings.Contains(res.Message, "TEMPORALITY_PREFERENCE=delta") {
		t.Errorf("%d facts, rejected %d, %q", len(res.Facts), res.Rejected, res.Message)
	}
}

func TestOnlyAllowListedAttributesSurvive(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	// An api_request carrying every content attribute we know of, plus one we have never heard of. Each holds a
	// sentinel. Nothing with a sentinel may appear in any fact.
	attrs := []*common.KeyValue{kvStr("model", "m"), kvNum("input_tokens", 5), kvStr("request_id", "req_1")}
	var sentinels []string
	for _, k := range append(ContentAttributes(), "some.future.attribute", "custom.note") {
		s := "SENTINEL-" + strings.ReplaceAll(k, ".", "-")
		sentinels = append(sentinels, s)
		attrs = append(attrs, kvStr(k, s))
	}
	resource := []*common.KeyValue{kvStr("user.email", "ann@acme.test"), kvStr("host.name", "SENTINEL-host"), kvStr("os.version", "SENTINEL-os")}
	sentinels = append(sentinels, "SENTINEL-host", "SENTINEL-os")

	events := []string{"claude_code.api_request", "claude_code.api_error", "claude_code.tool_result", "claude_code.compaction",
		"claude_code.api_retries_exhausted", "gemini_cli.api_response", "gemini_cli.api_error", "gemini_cli.tool_call", "gemini_cli.chat_compression"}
	var recs []*logs.LogRecord
	for _, e := range events {
		recs = append(recs, rec(e, at, attrs...))
	}
	// And events the product does not use at all (the prompt itself among them) must vanish whole.
	for _, e := range []string{"claude_code.user_prompt", "claude_code.assistant_response", "claude_code.api_request_body",
		"claude_code.tool_decision", "gemini_cli.user_prompt", "gemini_cli.api_request", "gen_ai.client.inference.operation.details"} {
		recs = append(recs, rec(e, at, attrs...))
	}
	res := MapLogs(logReq(resource, recs...))
	if len(res.Facts) != len(events) {
		t.Fatalf("%d facts for %d used events; dropped %v", len(res.Facts), len(events), res.Dropped)
	}
	raw, _ := json.Marshal(res)
	for _, s := range sentinels {
		if strings.Contains(string(raw), s) {
			t.Errorf("content leaked through: %s", s)
		}
	}
	// What the allow-list permits still comes through.
	if res.Facts[0].Attrs["model"] != "m" || res.Facts[0].Attrs["input_tokens"] != int64(5) {
		t.Errorf("allowed attributes lost: %+v", res.Facts[0].Attrs)
	}

	// The same holds for metrics: data point attributes are filtered by the same rule.
	dp := &metrics.NumberDataPoint{TimeUnixNano: uint64(at.UnixNano()), Value: &metrics.NumberDataPoint_AsDouble{AsDouble: 3},
		Attributes: append([]*common.KeyValue{kvStr("type", "input"), kvStr("model", "m")}, attrs...)}
	mreq := &colmetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metrics.ResourceMetrics{{Resource: resourceOf(resource),
		ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: []*metrics.Metric{{Name: "claude_code.token.usage", Data: &metrics.Metric_Sum{
			Sum: &metrics.Sum{AggregationTemporality: metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, DataPoints: []*metrics.NumberDataPoint{dp}}}}}}}}}}
	mres := MapMetrics(mreq)
	if len(mres.Facts) != 1 {
		t.Fatalf("metric facts: %d", len(mres.Facts))
	}
	mraw, _ := json.Marshal(mres)
	for _, s := range sentinels {
		if strings.Contains(string(mraw), s) {
			t.Errorf("content leaked through a metric: %s", s)
		}
	}
}

func TestDroppedReasonsNeverCarryTheSendersNames(t *testing.T) {
	at := time.Now()
	var recs []*logs.LogRecord
	for i := 0; i < 50; i++ {
		recs = append(recs, rec("claude_code.SENTINEL_NAME_"+strings.Repeat("x", i), at))
	}
	res := MapLogs(logReq(nil, recs...))
	if len(res.Dropped) != 1 || res.Dropped["event not used"] != 50 {
		t.Errorf("dropped: %v", res.Dropped)
	}
}

func TestUnknownToolsAndBadRecords(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	res := MapLogs(logReq(nil,
		rec("someone_else.api_request", at),
		rec("api_request", at), // no tool prefix: api_request exists in two tools, so it cannot be used
		&logs.LogRecord{Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code.api_request"}}}, // no time
		&logs.LogRecord{ObservedTimeUnixNano: uint64(at.UnixNano()), Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code.api_request"}}},
	))
	if len(res.Facts) != 1 || res.Rejected != 1 || res.Dropped["event from an unknown tool"] != 2 {
		t.Errorf("%d facts, %d rejected, %v", len(res.Facts), res.Rejected, res.Dropped)
	}
	if !res.Facts[0].At.Equal(at) {
		t.Errorf("the observed time should stand in for a missing time: %v", res.Facts[0].At)
	}
	// The short name in event.name is used when it carries the prefix.
	res = MapLogs(logReq(nil, rec("", at, kvStr("event.name", "gemini_cli.api_response"))))
	if len(res.Facts) != 1 || res.Facts[0].Tool != ToolGeminiCLI {
		t.Errorf("event.name fallback: %+v", res.Facts)
	}
}

func TestGeminiMapping(t *testing.T) {
	// Built from the documentation (geminicli.com, 9 December 2026), not from a capture: unverified against a real CLI.
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	res := MapLogs(logReq([]*common.KeyValue{kvStr("user.email", "Bob@Acme.test"), kvStr("session.id", "s1"), kvStr("installation.id", "inst-1")},
		rec("gemini_cli.api_response", at, kvStr("model", "g"), kvNum("input_token_count", 100), kvNum("output_token_count", 20),
			kvNum("thoughts_token_count", 7), kvNum("cached_content_token_count", 50), kvStr("prompt_id", "p"), kvStr("response_text", "SECRET"))))
	if len(res.Facts) != 1 {
		t.Fatalf("%d facts", len(res.Facts))
	}
	f := res.Facts[0]
	if f.Tool != ToolGeminiCLI || f.Email != "bob@acme.test" || f.Device != "inst-1" || f.Attrs["input_token_count"] != int64(100) ||
		f.Attrs["thoughts_token_count"] != int64(7) {
		t.Errorf("%+v", f)
	}
	if _, ok := f.Attrs["response_text"]; ok {
		t.Error("response_text was kept")
	}
	if _, ok := f.Attrs["prompt_id"]; ok {
		t.Error("prompt_id was kept")
	}
}

func TestDecodingLimitsAndEncodings(t *testing.T) {
	good := fixture(t, "claude_code_logs.json")

	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write(good)
	_ = w.Close()
	if b, err := ReadBody(bytes.NewReader(gz.Bytes()), "gzip"); err != nil || !bytes.Equal(b, good) {
		t.Errorf("gzip: %v", err)
	}
	if _, err := ReadBody(strings.NewReader("not gzip"), "gzip"); err == nil {
		t.Error("a bad gzip body was accepted")
	}
	if _, err := ReadBody(bytes.NewReader(good), "br"); err == nil {
		t.Error("an unsupported encoding was accepted")
	}

	// A small compressed body that expands past the limit is refused, not read to the end.
	var bomb bytes.Buffer
	bw := gzip.NewWriter(&bomb)
	zeros := make([]byte, 1<<20)
	for i := 0; i < MaxBody/len(zeros)+2; i++ {
		_, _ = bw.Write(zeros)
	}
	_ = bw.Close()
	if bomb.Len() > 1<<16 {
		t.Fatalf("test setup: the bomb is %d bytes", bomb.Len())
	}
	if _, err := ReadBody(bytes.NewReader(bomb.Bytes()), "gzip"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a decompression bomb: %v", err)
	}

	if _, err := DecodeLogs(JSON, []byte("{nope")); err == nil {
		t.Error("bad JSON accepted")
	}
	if _, err := DecodeMetrics(Protobuf, []byte{0xff, 0xff, 0xff}); err == nil {
		t.Error("bad protobuf accepted")
	}
	// A newer sender may add fields.
	if _, err := DecodeLogs(JSON, []byte(`{"resourceLogs":[],"fieldFromTheFuture":1}`)); err != nil {
		t.Errorf("unknown fields: %v", err)
	}

	for ct, want := range map[string]Format{"application/x-protobuf": Protobuf, "application/json; charset=utf-8": JSON} {
		if f, err := FormatOf(ct); err != nil || f != want {
			t.Errorf("%q: %v %v", ct, f, err)
		}
	}
	for _, ct := range []string{"", "text/plain", "application/xml", "garbage;;"} {
		if _, err := FormatOf(ct); !errors.Is(err, ErrContentType) {
			t.Errorf("%q: %v", ct, err)
		}
	}
	if b, err := EncodeResponse(JSON, &colmetrics.ExportMetricsServiceResponse{}); err != nil || string(b) != "{}" {
		t.Errorf("json response: %s %v", b, err)
	}
	if _, err := EncodeResponse(Protobuf, &colmetrics.ExportMetricsServiceResponse{}); err != nil {
		t.Error(err)
	}
}

func TestTwoPeoplesIdenticalCountersAreTwoDataPoints(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	point := func(email string) *metrics.ResourceMetrics {
		dp := &metrics.NumberDataPoint{StartTimeUnixNano: uint64(at.Add(-time.Minute).UnixNano()), TimeUnixNano: uint64(at.UnixNano()),
			Value: &metrics.NumberDataPoint_AsDouble{AsDouble: 1}}
		return &metrics.ResourceMetrics{Resource: resourceOf([]*common.KeyValue{kvStr("user.email", email)}),
			ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: []*metrics.Metric{{Name: "claude_code.session.count", Data: &metrics.Metric_Sum{
				Sum: &metrics.Sum{AggregationTemporality: metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, DataPoints: []*metrics.NumberDataPoint{dp}}}}}}}}
	}
	res := MapMetrics(&colmetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metrics.ResourceMetrics{point("a@x.test"), point("b@x.test")}})
	if len(res.Facts) != 2 || res.Facts[0].RecordID == res.Facts[1].RecordID {
		t.Errorf("the second person's counter would be dropped as a duplicate: %+v", res.Facts)
	}
}

func TestAnAbsurdTimestampDoesNotWrapIntoThePast(t *testing.T) {
	res := MapLogs(logReq(nil, &logs.LogRecord{TimeUnixNano: ^uint64(0),
		Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code.api_request"}}}))
	if len(res.Facts) != 1 || res.Facts[0].At.Year() < 2200 {
		t.Errorf("%+v", res.Facts)
	}
}
