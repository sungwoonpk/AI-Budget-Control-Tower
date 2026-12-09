package ingest

import (
	"os"
	"testing"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
)

func claudeEvents(t testing.TB) []otlp.Fact {
	t.Helper()
	b, err := os.ReadFile("../otlp/testdata/claude_code_logs.json")
	if err != nil {
		t.Fatal(err)
	}
	req, err := otlp.DecodeLogs(otlp.JSON, b)
	if err != nil {
		t.Fatal(err)
	}
	return otlp.MapLogs(req).Facts
}

func claudeMetrics(t testing.TB) []otlp.Fact {
	t.Helper()
	b, err := os.ReadFile("../otlp/testdata/claude_code_metrics.json")
	if err != nil {
		t.Fatal(err)
	}
	req, err := otlp.DecodeMetrics(otlp.JSON, b)
	if err != nil {
		t.Fatal(err)
	}
	return otlp.MapMetrics(req).Facts
}

func TestNormalizeClaudeCodeEvents(t *testing.T) {
	facts := claudeEvents(t)
	r, ok := Normalize(facts[0], FromEvents)
	if !ok {
		t.Fatal("api_request was not normalized")
	}
	if r.Model != "claude-haiku-5-5" || r.Input != 1174 || r.Output != 14 || r.Requests != 1 || r.Email != "ann@acme.test" {
		t.Errorf("%+v", r)
	}
	// The tool's own cost is kept, rounded from cost_usd (0.0001244), and the price table is not asked.
	if r.CostMicros == nil || *r.CostMicros != 124 || r.Priceable {
		t.Errorf("cost %v priceable %v", r.CostMicros, r.Priceable)
	}
	r2, _ := Normalize(facts[1], FromEvents)
	if r2.CacheRead != 21771 || r2.CacheWrite != 12256 || *r2.CostMicros != 2671 {
		t.Errorf("%+v", r2)
	}
	// An organization that counts metrics does not also count the events.
	if _, ok := Normalize(facts[0], FromMetrics); ok {
		t.Error("api_request counted in metrics mode")
	}
}

func TestNormalizeClaudeCodeMetrics(t *testing.T) {
	var tokens, cost, sessions int64
	for _, f := range claudeMetrics(t) {
		if r, ok := Normalize(f, FromEvents); ok {
			if r.Input+r.Output+r.CacheRead+r.CacheWrite != 0 || r.CostMicros != nil {
				t.Errorf("token or cost metric counted in events mode: %+v", r)
			}
			sessions += int64(r.Sessions)
		}
		r, ok := Normalize(f, FromMetrics)
		if !ok {
			continue
		}
		tokens += r.Tokens()
		if r.CostMicros != nil {
			cost += *r.CostMicros
		}
		if r.Priceable {
			t.Errorf("a metric record must not be priced when cost.usage carries the cost: %+v", r)
		}
	}
	if tokens != 1174+14+2+4+21771+12256 || cost != 2795 || sessions != 1 {
		t.Errorf("tokens %d cost %d sessions %d", tokens, cost, sessions)
	}
}

func TestNormalizeOtherMeasures(t *testing.T) {
	at := claudeEvents(t)[0].At
	metric := func(tool, name string, v float64, kv map[string]any) otlp.Fact {
		return otlp.Fact{Tool: tool, Kind: otlp.KindMetric, Name: name, At: at, Value: v, Attrs: kv, RecordID: "x"}
	}
	cc := otlp.ToolClaudeCode
	for _, tc := range []struct {
		f    otlp.Fact
		want func(Record) bool
	}{
		{metric(cc, "lines_of_code.count", 7, map[string]any{"type": "added"}), func(r Record) bool { return r.LinesAdded == 7 }},
		{metric(cc, "lines_of_code.count", 3, map[string]any{"type": "removed"}), func(r Record) bool { return r.LinesRemoved == 3 }},
		{metric(cc, "commit.count", 1, nil), func(r Record) bool { return r.Commits == 1 }},
		{metric(cc, "pull_request.count", 2, nil), func(r Record) bool { return r.PullRequests == 2 }},
		{metric(cc, "code_edit_tool.decision", 4, map[string]any{"decision": "accept"}), func(r Record) bool { return r.EditsAccepted == 4 }},
		{metric(cc, "code_edit_tool.decision", 5, map[string]any{"decision": "reject"}), func(r Record) bool { return r.EditsRejected == 5 }},
		{metric(cc, "active_time.total", 2.5, map[string]any{"type": "cli"}), func(r Record) bool { return r.ActiveMillis == 2500 }},
		{metric(otlp.ToolGeminiCLI, "lines.changed", 9, map[string]any{"type": "added"}), func(r Record) bool { return r.LinesAdded == 9 }},
		{metric(otlp.ToolGeminiCLI, "session.count", 1, nil), func(r Record) bool { return r.Sessions == 1 }},
		{metric(otlp.ToolGeminiCLI, "token.usage", 8, map[string]any{"type": "thought", "model": "m"}), func(r Record) bool { return r.Reasoning == 8 && r.Priceable }},
		{metric(otlp.ToolGeminiCLI, "api.request.count", 6, map[string]any{"model": "m"}), func(r Record) bool { return r.Requests == 6 }},
	} {
		r, ok := Normalize(tc.f, FromMetrics)
		if !ok || !tc.want(r) {
			t.Errorf("%s %v: %+v ok=%v", tc.f.Name, tc.f.Attrs, r, ok)
		}
	}
	// Facts that carry nothing the product keeps.
	for _, f := range []otlp.Fact{
		metric(cc, "lines_of_code.count", 1, map[string]any{"type": "other"}),
		metric(cc, "token.usage", 1, map[string]any{"type": "mystery"}),
		metric(otlp.ToolGeminiCLI, "token.usage", 1, map[string]any{"type": "tool"}),
		metric("unknown_tool", "token.usage", 1, nil),
		{Tool: cc, Kind: otlp.KindEvent, Name: "tool_result"},
		{Tool: otlp.ToolGeminiCLI, Kind: otlp.KindEvent, Name: "chat_compression"},
	} {
		if _, ok := Normalize(f, FromMetrics); ok {
			t.Errorf("%s %v was normalized", f.Name, f.Attrs)
		}
	}
	// Errors count in both modes; they exist only as events.
	for _, mode := range []string{FromEvents, FromMetrics} {
		r, ok := Normalize(otlp.Fact{Tool: cc, Kind: otlp.KindEvent, Name: "api_error", Attrs: map[string]any{"model": "M"}}, mode)
		if !ok || r.Errors != 1 || r.Model != "m" {
			t.Errorf("%s: %+v", mode, r)
		}
		r, ok = Normalize(otlp.Fact{Tool: cc, Kind: otlp.KindEvent, Name: "api_retries_exhausted"}, mode)
		if !ok || r.RetriesExhausted != 1 {
			t.Errorf("%s: %+v", mode, r)
		}
	}
	// Negative or absurd values never become negative counts.
	if r, _ := Normalize(metric(cc, "commit.count", -4, nil), FromEvents); r.Commits != 0 {
		t.Errorf("negative metric: %+v", r)
	}
	if r, _ := Normalize(otlp.Fact{Tool: cc, Kind: otlp.KindEvent, Name: "api_request", Attrs: map[string]any{"input_tokens": int64(-5)}}, FromEvents); r.Input != 0 {
		t.Errorf("negative tokens: %+v", r)
	}
	// Without cost_usd the micros figure is used, and without either the record waits for a price.
	r, _ := Normalize(otlp.Fact{Tool: cc, Kind: otlp.KindEvent, Name: "api_request", Attrs: map[string]any{"cost_usd_micros": int64(77)}}, FromEvents)
	if r.CostMicros == nil || *r.CostMicros != 77 {
		t.Errorf("%+v", r)
	}
	r, _ = Normalize(otlp.Fact{Tool: cc, Kind: otlp.KindEvent, Name: "api_request"}, FromEvents)
	if r.CostMicros != nil || !r.Priceable {
		t.Errorf("%+v", r)
	}
}

func TestGeminiEventsAreMappedFromTheDocumentation(t *testing.T) {
	f := otlp.Fact{Tool: otlp.ToolGeminiCLI, Kind: otlp.KindEvent, Name: "api_response", Email: "b@acme.test", Attrs: map[string]any{
		"model": "gemini-2.5-flash", "input_token_count": float64(100), "output_token_count": float64(20),
		"cached_content_token_count": float64(50), "thoughts_token_count": float64(7)}}
	r, ok := Normalize(f, FromEvents)
	if !ok || r.Input != 100 || r.Output != 20 || r.CacheRead != 50 || r.Reasoning != 7 || !r.Priceable || r.Requests != 1 {
		t.Errorf("%+v", r)
	}
	r, ok = Normalize(otlp.Fact{Tool: otlp.ToolGeminiCLI, Kind: otlp.KindEvent, Name: "api_error", Attrs: map[string]any{"model_name": "Gemini-2.5-Pro"}}, FromEvents)
	if !ok || r.Errors != 1 || r.Model != "gemini-2.5-pro" {
		t.Errorf("%+v", r)
	}
}

func TestWanted(t *testing.T) {
	facts := claudeEvents(t)
	if !Wanted(facts[0], FromEvents) || Wanted(facts[0], FromMetrics) {
		t.Error("an api_request is wanted exactly when events count")
	}
}

func TestNormalizeModel(t *testing.T) {
	for in, want := range map[string]string{
		"claude-haiku-5-5":            "claude-haiku-5-5",
		"Claude-Haiku-5-5":            "claude-haiku-5-5",
		"claude-opus-5-5[1m]":         "claude-opus-5-5",
		"anthropic/claude-sonnet-5-5": "claude-sonnet-5-5",
		"claude-haiku-5-5-20260101":   "claude-haiku-5-5",
		"models/gemini-2.5-pro":       "gemini-2.5-pro",
		"  gemini-2.5-flash ":         "gemini-2.5-flash",
		"":                            "",
		"some-unknown_model:v2":       "some-unknown_model:v2",
	} {
		if got := NormalizeModel(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestKeyOf(t *testing.T) {
	for _, tc := range []struct {
		r    Record
		want string
	}{
		{Record{Email: "a@x.test", AccountUUID: "u", Device: "d"}, "email:a@x.test"},
		{Record{AccountUUID: "u", Device: "d"}, "account_uuid:u"},
		{Record{Device: "d"}, "device:d"},
		{Record{}, "device:unknown"},
	} {
		if got := KeyOf(tc.r); got != tc.want {
			t.Errorf("%+v -> %q", tc.r, got)
		}
		if _, _, ok := splitKey(KeyOf(tc.r)); !ok {
			t.Errorf("%q does not split", KeyOf(tc.r))
		}
	}
	for _, bad := range []string{"", "email", "email:", "phone:123", ":x"} {
		if _, _, ok := splitKey(bad); ok {
			t.Errorf("%q split", bad)
		}
	}
}

func TestPriceBookCost(t *testing.T) {
	b := NewPriceBook(1, map[string]Price{"m": {Input: 3_000_000, Output: 15_000_000, CacheRead: 300_000, CacheWrite: 3_750_000}})
	got, ok := b.Cost(Record{Model: "m", Input: 1_000_000, Output: 100_000, CacheRead: 2_000_000, CacheWrite: 400_000, Reasoning: 100_000})
	// 3.00 + (0.2M output x 15) + 0.6 + 1.5 = 8.10 dollars
	if !ok || got != 8_100_000 {
		t.Errorf("cost %d ok=%v", got, ok)
	}
	if got, _ := b.Cost(Record{Model: "m", Input: 1}); got != 3 {
		t.Errorf("one token costs %d micros", got)
	}
	// Rounds to the nearest micro: 0.4 -> 0, 0.5 -> 1.
	if got, _ := b.Cost(Record{Model: "m", CacheRead: 1}); got != 0 {
		t.Errorf("0.3 micros rounded to %d", got)
	}
	if got, _ := b.Cost(Record{Model: "m", Output: 1, CacheRead: 0}); got != 15 {
		t.Errorf("%d", got)
	}
	// A month of a very large organization must not overflow: 10^13 output tokens at 5e7 micros per million.
	big := NewPriceBook(1, map[string]Price{"m": {Output: 50_000_000}})
	if got, ok := big.Cost(Record{Model: "m", Output: 10_000_000_000_000}); !ok || got != 500_000_000_000_000 {
		t.Errorf("large cost %d ok=%v", got, ok)
	}
	if _, ok := b.Cost(Record{Model: "unknown", Input: 5}); ok {
		t.Error("an unknown model was priced")
	}
	if len(b.Models()) != 1 {
		t.Error("models")
	}
}
