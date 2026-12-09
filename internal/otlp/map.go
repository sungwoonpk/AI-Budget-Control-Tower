package otlp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// Fact is one metric data point or one event, reduced to what the product may keep.
type Fact struct {
	Tool string    `json:"tool"`
	Kind string    `json:"kind"`
	Name string    `json:"name"` // without the tool prefix: "api_request", "token.usage"
	At   time.Time `json:"at"`

	// Who it is about. Both may be empty; Device is then the only handle (an anonymous id kept on the machine).
	Email       string `json:"email,omitempty"`
	AccountUUID string `json:"account_uuid,omitempty"`
	Device      string `json:"device,omitempty"`

	// SessionHash is an opaque hash of the session id; the id itself is never kept.
	SessionHash string `json:"session_hash,omitempty"`
	// Org is the vendor's organization id carried on the record, kept so connectors can be checked against it.
	Org string `json:"org,omitempty"`

	// Attrs holds only allow-listed attributes: string, int64, float64 or bool values.
	Attrs map[string]any `json:"attrs,omitempty"`
	// Value is the increment of a metric data point.
	Value float64 `json:"value,omitempty"`

	// RecordID is stable for the same fact sent twice, so that a retried export is not counted twice.
	RecordID string `json:"record_id"`
}

// Result is what a decoded export contained.
type Result struct {
	Facts []Fact
	// Rejected counts data points or records the sender should know we could not use, as OTLP's partial success says.
	Rejected int64
	// Message explains Rejected.
	Message string
	// Dropped counts what was understood and deliberately not kept, by reason. Not an error.
	Dropped map[string]int
}

func newResult() *Result { return &Result{Dropped: map[string]int{}} }

func (r *Result) drop(reason string) { r.Dropped[reason]++ }

func (r *Result) reject(n int64, msg string) {
	r.Rejected += n
	if r.Message == "" {
		r.Message = msg
	}
}

// toolOf splits a prefixed name ("claude_code.api_request") into tool and name.
func toolOf(full string) (tool, name string, ok bool) {
	switch {
	case strings.HasPrefix(full, "claude_code."):
		return ToolClaudeCode, strings.TrimPrefix(full, "claude_code."), true
	case strings.HasPrefix(full, "gemini_cli."):
		return ToolGeminiCLI, strings.TrimPrefix(full, "gemini_cli."), true
	}
	return "", "", false
}

// attrs reads attributes into a map of scalar values. Arrays, maps and bytes are not scalars and are skipped: nothing
// the product keeps is one.
func attrs(kvs []*common.KeyValue) map[string]any {
	out := make(map[string]any, len(kvs))
	for _, kv := range kvs {
		if v := kv.GetValue(); v != nil {
			switch x := v.Value.(type) {
			case *common.AnyValue_StringValue:
				out[kv.Key] = x.StringValue
			case *common.AnyValue_IntValue:
				out[kv.Key] = x.IntValue
			case *common.AnyValue_DoubleValue:
				out[kv.Key] = x.DoubleValue
			case *common.AnyValue_BoolValue:
				out[kv.Key] = x.BoolValue
			}
		}
	}
	return out
}

func str(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

// identify reads whose record it is from the record's own attributes merged over its resource's.
func identify(f *Fact, merged map[string]any) {
	f.Email = strings.ToLower(strings.TrimSpace(str(merged, attrEmail)))
	f.AccountUUID = strings.ToLower(str(merged, attrAccountUUID))
	f.Device = str(merged, attrUserID)
	if f.Device == "" {
		f.Device = str(merged, attrInstall)
	}
	f.Org = str(merged, attrOrg)
	if s := str(merged, attrSession); s != "" {
		sum := sha256.Sum256([]byte(s))
		f.SessionHash = hex.EncodeToString(sum[:8])
	}
}

// keep copies the allow-listed attributes, and only those.
func keep(allowed attrSet, from map[string]any) map[string]any {
	if len(allowed) == 0 {
		return nil
	}
	out := map[string]any{}
	for k := range allowed {
		if v, ok := from[k]; ok {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func merge(resource, record map[string]any) map[string]any {
	m := make(map[string]any, len(resource)+len(record))
	for k, v := range resource {
		m[k] = v
	}
	for k, v := range record {
		m[k] = v
	}
	return m
}

// MapLogs turns an export of log records into facts. Claude Code and Gemini CLI send their events as log records.
func MapLogs(req *collogs.ExportLogsServiceRequest) *Result {
	res := newResult()
	for _, rl := range req.GetResourceLogs() {
		resource := attrs(rl.GetResource().GetAttributes())
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				recAttrs := attrs(lr.GetAttributes())
				merged := merge(resource, recAttrs)
				full := lr.GetBody().GetStringValue()
				tool, name, ok := toolOf(full)
				if !ok {
					// Some senders put only the short name in an attribute and the tool in the name. Without a prefix the tool
					// cannot be told (api_request exists in both), so the record is not used.
					if n := str(recAttrs, "event.name"); n != "" {
						tool, name, ok = toolOf(n)
					}
				}
				if !ok {
					res.drop("event from an unknown tool")
					continue
				}
				allowed, mapped := allow[key{tool, KindEvent, name}]
				if !mapped {
					res.drop("event not used") // never the name: it is chosen by the sender
					continue
				}
				at := unixNano(lr.GetTimeUnixNano())
				if lr.GetTimeUnixNano() == 0 {
					if lr.GetObservedTimeUnixNano() != 0 {
						at = unixNano(lr.GetObservedTimeUnixNano())
					} else {
						res.reject(1, "a log record has no timestamp")
						continue
					}
				}
				f := Fact{Tool: tool, Kind: KindEvent, Name: name, At: at.UTC(), Attrs: keep(allowed, recAttrs)}
				identify(&f, merged)
				f.RecordID = eventID(f, recAttrs, lr.GetTimeUnixNano())
				res.Facts = append(res.Facts, f)
			}
		}
	}
	return res
}

// MapMetrics turns an export of metrics into facts, one per data point. Only sums with delta temporality are used:
// each point is then the amount since the last export, which can be added up and survives a restart of the sender. A
// cumulative sum would need the product to remember each sender's running total, so it is rejected with a message
// saying how to switch (OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta).
func MapMetrics(req *colmetrics.ExportMetricsServiceRequest) *Result {
	res := newResult()
	for _, rm := range req.GetResourceMetrics() {
		resource := attrs(rm.GetResource().GetAttributes())
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				tool, name, ok := toolOf(m.GetName())
				if !ok {
					res.drop("metric from an unknown tool")
					continue
				}
				allowed, mapped := allow[key{tool, KindMetric, name}]
				if !mapped {
					res.drop("metric not used")
					continue
				}
				sum := m.GetSum()
				if sum == nil {
					res.drop("metric that is not a sum")
					continue
				}
				if sum.GetAggregationTemporality() != metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA {
					res.reject(int64(len(sum.GetDataPoints())), "cumulative metrics are not supported: set OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta")
					continue
				}
				for _, dp := range sum.GetDataPoints() {
					v := dp.GetAsDouble()
					if _, isInt := dp.GetValue().(*metrics.NumberDataPoint_AsInt); isInt {
						v = float64(dp.GetAsInt())
					}
					if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
						res.reject(1, "a data point has a value that cannot be a usage amount")
						continue
					}
					if dp.GetTimeUnixNano() == 0 {
						res.reject(1, "a data point has no timestamp")
						continue
					}
					dpAttrs := attrs(dp.GetAttributes())
					f := Fact{Tool: tool, Kind: KindMetric, Name: name, At: unixNano(dp.GetTimeUnixNano()),
						Attrs: keep(allowed, dpAttrs), Value: v}
					identify(&f, merge(resource, dpAttrs))
					f.RecordID = metricID(f, dpAttrs, dp.GetStartTimeUnixNano(), dp.GetTimeUnixNano())
					res.Facts = append(res.Facts, f)
				}
			}
		}
	}
	return res
}

// eventID identifies an event. Claude Code numbers the events of a session ("event.sequence"), which with the session
// and the time is unique; the request id separates the attempts of one request.
func eventID(f Fact, recAttrs map[string]any, nanos uint64) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|%d|%s|%s|%s|%s|%s", f.Tool, f.Kind, f.Name, str(recAttrs, attrSession), str(recAttrs, "event.sequence"),
		nanos, str(recAttrs, "request_id"), str(recAttrs, "attempt"), f.Email, f.AccountUUID, f.Device)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// metricID identifies a data point by its series (name, all attributes, sender) and its interval.
func metricID(f Fact, dpAttrs map[string]any, start, end uint64) string {
	keys := make([]string, 0, len(dpAttrs))
	for k := range dpAttrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	// The sender is part of the series: two people's identical counters over the same interval are two data points.
	fmt.Fprintf(h, "%s|%s|%s|%d|%d|%v|%s|%s|%s|%s", f.Tool, f.Kind, f.Name, start, end, f.Value, f.Email, f.AccountUUID, f.Device, f.SessionHash)
	for _, k := range keys {
		fmt.Fprintf(h, "|%s=%v", k, dpAttrs[k])
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// unixNano is a protobuf nanosecond timestamp as a time. A value beyond what an int64 holds (the year 2262) is clamped
// to the largest, which the receiver's time window then refuses as far in the future, instead of wrapping to the past.
func unixNano(n uint64) time.Time {
	if n > math.MaxInt64 {
		n = math.MaxInt64
	}
	return time.Unix(0, int64(n)).UTC() // #nosec G115 -- clamped above
}
