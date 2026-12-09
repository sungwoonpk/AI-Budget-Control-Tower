package sim

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// UsagePerson is someone who may use Claude Code. Key is any stable string; the same key and seed give the same person.
type UsagePerson struct {
	Key       string
	Email     string
	Name      string
	StartedOn time.Time
	EndedOn   *time.Time
}

// UsagePeople lists a generated company's people for GenerateUsage.
func (c Company) UsagePeople() []UsagePerson {
	out := make([]UsagePerson, len(c.People))
	for i, p := range c.People {
		out[i] = UsagePerson{Key: p.Key, Email: p.Email, Name: p.Name, StartedOn: p.StartedOn, EndedOn: p.EndedOn}
	}
	return out
}

// UsageConfig shapes the simulated telemetry.
type UsageConfig struct {
	Seed uint64
	// End is the day after the last simulated day (UTC midnight). Days is how many days come before it.
	End  time.Time
	Days int
	// Scale multiplies requests per active day.
	Scale float64
	// Adoption is the share of people who use Claude Code at all.
	Adoption float64
	// PersonalShare is the share of users whose telemetry carries a personal address instead of their company one:
	// they end up in the unmatched queue until someone maps them.
	PersonalShare float64
	// BatchRecords is how many records go into one export.
	BatchRecords int
}

// DefaultUsageConfig is a month of a company where most people have Claude Code.
func DefaultUsageConfig(end time.Time) UsageConfig {
	return UsageConfig{Seed: 1, End: end, Days: 30, Scale: 1, Adoption: 0.7, PersonalShare: 0.02, BatchRecords: 2000}
}

// Export is one OTLP request body (protobuf).
type Export struct {
	Kind    string // "logs" or "metrics"
	Body    []byte
	Records int
}

// UsageSummary says what was generated. Users counts the people who produced any telemetry in the period.
type UsageSummary struct {
	Users, PersonalAddresses int
	Requests, Errors         int
	Exports                  int
	From, To                 time.Time
}

// The models a simulated user mixes. Names are the real ones Claude Code reports.
const (
	modelSonnet = "claude-sonnet-5-5"
	modelHaiku  = "claude-haiku-5-5"
	modelOpus   = "claude-opus-5-5"
)

type user struct {
	p         UsagePerson
	email     string
	account   string
	device    string
	rng       *rand.Rand
	intensity float64
	active    float64 // share of workdays with any use
	opus      float64 // share of requests on the largest model
	first     time.Time
	personal  bool // telemetry carries a personal address
	seen      bool // has produced telemetry
}

// GenerateUsage produces the telemetry of the people over the period, one export at a time and oldest first, as the
// agents would send it. It is deterministic: each person's behavior comes from the seed and their own key, so adding
// a person does not change anyone else's.
func GenerateUsage(people []UsagePerson, cfg UsageConfig, emit func(Export) error) (UsageSummary, error) {
	if cfg.Days <= 0 || cfg.End.IsZero() {
		return UsageSummary{}, errors.New("sim: a period is needed (End and Days)")
	}
	if cfg.Scale <= 0 {
		cfg.Scale = 1
	}
	if cfg.BatchRecords <= 0 {
		cfg.BatchRecords = 2000
	}
	end := time.Date(cfg.End.Year(), cfg.End.Month(), cfg.End.Day(), 0, 0, 0, 0, time.UTC)
	start := end.AddDate(0, 0, -cfg.Days)
	sum := UsageSummary{From: start, To: end}
	vendorOrg := uuidFrom(rand.New(rand.NewPCG(cfg.Seed, 0xA11CE))) // #nosec G404 -- simulated data, not a secret

	var users []*user
	for _, p := range people {
		h := fnv.New64a()
		_, _ = h.Write([]byte(p.Key))
		rng := rand.New(rand.NewPCG(cfg.Seed, h.Sum64())) // #nosec G404 -- simulated data, not a secret
		if rng.Float64() >= cfg.Adoption {
			continue
		}
		u := &user{p: p, rng: rng, email: strings.ToLower(p.Email)}
		u.intensity = math.Min(9, math.Max(0.15, lognormal(rng, 1, 0.9)))
		u.active = 0.55 + 0.4*rng.Float64()
		u.opus = 0.03 + 0.25*math.Min(u.intensity/9, 1)
		u.account = uuidFrom(rng)
		sumID := sha256.Sum256([]byte(fmt.Sprintf("%d|%s", cfg.Seed, p.Key)))
		u.device = hex.EncodeToString(sumID[:])
		// Rollout is staggered: people start within two weeks of the period or of being hired, whichever is later.
		begin := start
		if p.StartedOn.After(begin) {
			begin = p.StartedOn
		}
		u.first = begin.AddDate(0, 0, rng.IntN(14))
		if rng.Float64() < cfg.PersonalShare {
			// Derived from the company address, which is unique, so two people never share a personal one.
			local, _, _ := strings.Cut(u.email, "@")
			u.email = local + "@personal.example"
			u.personal = true
		}
		users = append(users, u)
	}

	b := &batcher{cfg: cfg, emit: emit, sum: &sum}
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		for _, u := range users {
			if err := u.simulateDay(day, cfg, vendorOrg, b); err != nil {
				return sum, err
			}
		}
	}
	return sum, b.flush()
}

type batcher struct {
	cfg  UsageConfig
	emit func(Export) error
	sum  *UsageSummary

	logs    []*logs.ResourceLogs
	nLogs   int
	metrics []*metrics.ResourceMetrics
	nPoints int
}

func (b *batcher) addLogs(rl *logs.ResourceLogs, n int) error {
	b.logs, b.nLogs = append(b.logs, rl), b.nLogs+n
	if b.nLogs >= b.cfg.BatchRecords {
		return b.flushLogs()
	}
	return nil
}

func (b *batcher) addMetrics(rm *metrics.ResourceMetrics, n int) error {
	b.metrics, b.nPoints = append(b.metrics, rm), b.nPoints+n
	if b.nPoints >= b.cfg.BatchRecords {
		return b.flushMetrics()
	}
	return nil
}

func (b *batcher) flushLogs() error {
	if len(b.logs) == 0 {
		return nil
	}
	body, err := proto.Marshal(&collogs.ExportLogsServiceRequest{ResourceLogs: b.logs})
	if err != nil {
		return err
	}
	ex := Export{Kind: "logs", Body: body, Records: b.nLogs}
	b.logs, b.nLogs = nil, 0
	b.sum.Exports++
	return b.emit(ex)
}

func (b *batcher) flushMetrics() error {
	if len(b.metrics) == 0 {
		return nil
	}
	body, err := proto.Marshal(&colmetrics.ExportMetricsServiceRequest{ResourceMetrics: b.metrics})
	if err != nil {
		return err
	}
	ex := Export{Kind: "metrics", Body: body, Records: b.nPoints}
	b.metrics, b.nPoints = nil, 0
	b.sum.Exports++
	return b.emit(ex)
}

func (b *batcher) flush() error {
	if err := b.flushLogs(); err != nil {
		return err
	}
	return b.flushMetrics()
}

var holidays = [][2]int{{12, 24}, {12, 25}, {12, 26}, {12, 31}, {1, 1}}

func (u *user) simulateDay(day time.Time, cfg UsageConfig, vendorOrg string, b *batcher) error {
	if day.Before(u.first) || (u.p.EndedOn != nil && !day.Before(*u.p.EndedOn)) {
		return nil
	}
	p := u.active
	switch {
	case day.Weekday() == time.Saturday || day.Weekday() == time.Sunday:
		p *= 0.08
	case isHoliday(day):
		p *= 0.1
	}
	if u.rng.Float64() >= p {
		return nil
	}
	if !u.seen {
		u.seen = true
		b.sum.Users++
		if u.personal {
			b.sum.PersonalAddresses++
		}
	}
	// Every tool call and every turn is an API request, so a working day is a hundred or so; the heaviest users many
	// times that. The first three weeks are lighter while people learn the tool.
	ramp := math.Min(1, 0.25+0.75*day.Sub(u.first).Hours()/24/21)
	requests := int(math.Max(1, math.Round(lognormal(u.rng, 120*cfg.Scale*u.intensity*ramp, 0.5))))
	sessions := min(10, 1+requests/25)

	var recs []*logs.LogRecord
	var points []*metrics.Metric
	left := requests
	for s := 0; s < sessions; s++ {
		n := left / (sessions - s)
		left -= n
		session := uuidFrom(u.rng)
		at := day.Add(time.Duration(8*3600+u.rng.IntN(10*3600)) * time.Second)
		sessionStart := at
		tokens := map[string]*[4]int64{} // model -> input, output, cacheRead, cacheWrite
		seq := 0
		for r := 0; r < n; r++ {
			if u.rng.Float64() < 0.01 {
				seq++
				recs = append(recs, u.event(vendorOrg, session, "api_error", seq, at, map[string]any{"model": modelSonnet, "status_code": int64(529), "attempt": int64(1)}))
				b.sum.Errors++
				at = at.Add(3 * time.Second)
			}
			model := modelSonnet
			switch x := u.rng.Float64(); {
			case x < u.opus:
				model = modelOpus
			case x < u.opus+0.22:
				model = modelHaiku
			}
			in := int64(clamp(lognormal(u.rng, 90, 0.9), 1, 8000))
			out := int64(clamp(lognormal(u.rng, 380, 1.0), 1, 16000))
			var cr, cw int64
			if r == 0 {
				cw = int64(clamp(lognormal(u.rng, 18000, 0.5), 4000, 60000))
			} else {
				cr = int64(clamp(lognormal(u.rng, 30000, 0.8), 2000, 180000))
				if u.rng.Float64() < 0.25 {
					cw = int64(clamp(lognormal(u.rng, 4000, 0.9), 200, 40000))
				}
			}
			seq++
			recs = append(recs, u.event(vendorOrg, session, "api_request", seq, at, map[string]any{
				"model": model, "input_tokens": in, "output_tokens": out, "cache_read_tokens": cr, "cache_creation_tokens": cw,
				"duration_ms": int64(clamp(lognormal(u.rng, 2500, 0.7), 200, 60000)), "speed": "normal", "query_source": "sdk",
				"request_id": "req_" + randHex(u.rng, 12)}))
			t := tokens[model]
			if t == nil {
				t = &[4]int64{}
				tokens[model] = t
			}
			t[0], t[1], t[2], t[3] = t[0]+in, t[1]+out, t[2]+cr, t[3]+cw
			b.sum.Requests++
			at = at.Add(time.Duration(20+u.rng.IntN(280)) * time.Second)
		}
		points = append(points, u.sessionMetrics(session, sessionStart, at, n, tokens)...)
	}
	if err := b.addLogs(&logs.ResourceLogs{Resource: &resourcepb.Resource{Attributes: []*common.KeyValue{kv("service.name", "claude-code")}},
		ScopeLogs: []*logs.ScopeLogs{{Scope: &common.InstrumentationScope{Name: "com.anthropic.claude_code.events"}, LogRecords: recs}}}, len(recs)); err != nil {
		return err
	}
	return b.addMetrics(&metrics.ResourceMetrics{Resource: &resourcepb.Resource{Attributes: []*common.KeyValue{kv("service.name", "claude-code")}},
		ScopeMetrics: []*metrics.ScopeMetrics{{Scope: &common.InstrumentationScope{Name: "com.anthropic.claude_code"}, Metrics: points}}}, len(points))
}

// identity is what Claude Code puts on every record and data point.
func (u *user) identity(vendorOrg, session string) []*common.KeyValue {
	return []*common.KeyValue{kv("user.id", u.device), kv("user.email", u.email), kv("user.account_uuid", u.account),
		kv("organization.id", vendorOrg), kv("session.id", session)}
}

func (u *user) event(vendorOrg, session, name string, seq int, at time.Time, attrs map[string]any) *logs.LogRecord {
	kvs := append(u.identity(vendorOrg, session), kv("event.name", name), kvInt("event.sequence", int64(seq)),
		kv("event.timestamp", at.Format("2006-01-02T15:04:05.000Z")))
	for _, k := range sortedKeys(attrs) {
		switch v := attrs[k].(type) {
		case string:
			kvs = append(kvs, kv(k, v))
		case int64:
			kvs = append(kvs, kvInt(k, v))
		}
	}
	return &logs.LogRecord{TimeUnixNano: uint64(at.UnixNano()), ObservedTimeUnixNano: uint64(at.UnixNano()),
		Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "claude_code." + name}}, Attributes: kvs}
}

// sessionMetrics reports a session the way Claude Code's metrics do: delta sums over the session's interval.
func (u *user) sessionMetrics(session string, from, to time.Time, requests int, tokens map[string]*[4]int64) []*metrics.Metric {
	id := u.identity("", session)[:2] // user.id and user.email suffice on a data point; the rest repeats the resource
	id = append(id, kv("user.account_uuid", u.account), kv("session.id", session))
	point := func(v float64, extra ...*common.KeyValue) *metrics.NumberDataPoint {
		return &metrics.NumberDataPoint{StartTimeUnixNano: uint64(from.UnixNano()), TimeUnixNano: uint64(to.UnixNano()),
			Value: &metrics.NumberDataPoint_AsDouble{AsDouble: v}, Attributes: append(append([]*common.KeyValue{}, id...), extra...)}
	}
	sum := func(name, unit string, dps ...*metrics.NumberDataPoint) *metrics.Metric {
		return &metrics.Metric{Name: "claude_code." + name, Unit: unit, Data: &metrics.Metric_Sum{Sum: &metrics.Sum{
			AggregationTemporality: metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA, IsMonotonic: true, DataPoints: dps}}}
	}
	var out []*metrics.Metric
	out = append(out, sum("session.count", "count", point(1, kv("start_type", "fresh"))))
	var tok []*metrics.NumberDataPoint
	for _, m := range sortedModels(tokens) {
		t := tokens[m]
		for i, typ := range []string{"input", "output", "cacheRead", "cacheCreation"} {
			tok = append(tok, point(float64(t[i]), kv("type", typ), kv("model", m)))
		}
	}
	out = append(out, sum("token.usage", "tokens", tok...))
	added, removed := math.Round(lognormal(u.rng, 60, 1.0)), math.Round(lognormal(u.rng, 18, 1.0))
	out = append(out, sum("lines_of_code.count", "count", point(added, kv("type", "added")), point(removed, kv("type", "removed"))))
	if u.rng.Float64() < 0.35 {
		out = append(out, sum("commit.count", "count", point(1)))
	}
	if u.rng.Float64() < 0.08 {
		out = append(out, sum("pull_request.count", "count", point(1)))
	}
	out = append(out, sum("code_edit_tool.decision", "count",
		point(math.Round(float64(requests)*0.4), kv("decision", "accept"), kv("tool_name", "Edit")),
		point(math.Round(float64(requests)*0.05), kv("decision", "reject"), kv("tool_name", "Edit"))))
	out = append(out, sum("active_time.total", "s", point(float64(requests*30), kv("type", "user")), point(float64(requests*45), kv("type", "cli"))))
	return out
}

func isHoliday(d time.Time) bool {
	for _, h := range holidays {
		if int(d.Month()) == h[0] && d.Day() == h[1] {
			return true
		}
	}
	return false
}

func kv(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}

func kvInt(k string, v int64) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v}}}
}

func lognormal(rng *rand.Rand, median, sigma float64) float64 {
	return median * math.Exp(sigma*rng.NormFloat64())
}

func clamp(v, lo, hi float64) float64 { return math.Min(hi, math.Max(lo, v)) }

func randHex(rng *rand.Rand, n int) string {
	b := make([]byte, (n+7)/8*8)
	for i := 0; i < len(b); i += 8 {
		binary.LittleEndian.PutUint64(b[i:], rng.Uint64())
	}
	return hex.EncodeToString(b[:n])
}

func uuidFrom(rng *rand.Rand) string {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[:8], rng.Uint64())
	binary.LittleEndian.PutUint64(b[8:], rng.Uint64())
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortedModels(m map[string]*[4]int64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

// Sender posts exports to an OTLP/HTTP receiver the way an agent would: gzip-compressed protobuf with a bearer token.
type Sender struct {
	Client   *http.Client
	Endpoint string // for example http://localhost:4318
	Token    string
	// Rejected counts records the receiver said it refused, from partial successes.
	Rejected int64
	// Messages holds the distinct reasons the receiver gave.
	Messages []string
}

// Send delivers one export, waiting and trying again when the receiver says to (429 and 503).
func (s *Sender) Send(ctx context.Context, ex Export) error {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(ex.Body); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	path := "/v1/" + ex.Kind
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.Endpoint, "/")+path, bytes.NewReader(gz.Bytes()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Authorization", "Bearer "+s.Token)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK:
			s.note(ex.Kind, body)
			return nil
		case (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && attempt < 5:
			wait := 2 * time.Second
			if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && n > 0 && n <= 60 {
				wait = time.Duration(n) * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		default:
			return fmt.Errorf("the receiver answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}
}

// note reads the partial success out of a response.
func (s *Sender) note(kind string, body []byte) {
	var rejected int64
	var message string
	if kind == "logs" {
		var r collogs.ExportLogsServiceResponse
		if proto.Unmarshal(body, &r) != nil || r.GetPartialSuccess() == nil {
			return
		}
		rejected, message = r.PartialSuccess.GetRejectedLogRecords(), r.PartialSuccess.GetErrorMessage()
	} else {
		var r colmetrics.ExportMetricsServiceResponse
		if proto.Unmarshal(body, &r) != nil || r.GetPartialSuccess() == nil {
			return
		}
		rejected, message = r.PartialSuccess.GetRejectedDataPoints(), r.PartialSuccess.GetErrorMessage()
	}
	s.Rejected += rejected
	if message != "" {
		for _, m := range s.Messages {
			if m == message {
				return
			}
		}
		s.Messages = append(s.Messages, message)
	}
}

// ExportJSON renders an export as JSON, for looking at what the simulator sends.
func ExportJSON(ex Export) (string, error) {
	var msg proto.Message
	if ex.Kind == "logs" {
		msg = &collogs.ExportLogsServiceRequest{}
	} else {
		msg = &colmetrics.ExportMetricsServiceRequest{}
	}
	if err := proto.Unmarshal(ex.Body, msg); err != nil {
		return "", err
	}
	return protojson.MarshalOptions{Multiline: true}.Format(msg), nil
}

func sortStrings(s []string) { sort.Strings(s) }
