// Package otlp turns OpenTelemetry metrics and logs from coding agents into facts the product can store.
//
// The privacy rule lives here and nowhere else: a fact keeps only the attributes on an allow-list for its metric or
// event. Everything else, including every attribute that can carry a prompt, code, a tool's input or output, or a
// model's answer, is dropped before anything reaches storage. Adding an attribute to a list below is a decision about
// privacy and needs a test.
//
// Sources of what each name and attribute means:
//   - Claude Code: https://code.claude.com/docs/en/monitoring-usage (read 9 December 2026), and a real capture from
//     Claude Code 2.1.314 the same day. Event attributes that the page only summarizes were checked against the capture
//     where the capture had them (api_request, user_prompt, assistant_response); the rest are marked unverified.
//   - Gemini CLI: https://geminicli.com/docs/cli/telemetry/ (read 9 December 2026). No capture yet: unverified.
package otlp

// Tool ids, the same as in the tools table.
const (
	ToolClaudeCode = "claude_code"
	ToolGeminiCLI  = "gemini_cli"
)

// Kinds of fact.
const (
	KindEvent  = "event"
	KindMetric = "metric"
)

type attrSet map[string]struct{}

func set(keys ...string) attrSet {
	s := attrSet{}
	for _, k := range keys {
		s[k] = struct{}{}
	}
	return s
}

// key identifies one mapped metric or event.
type key struct{ tool, kind, name string }

// allow lists, for each metric or event the product uses, the attributes that may be stored. A metric or event that is
// not here is dropped whole.
var allow = map[key]attrSet{
	// Claude Code events (log records). Verified against the capture: api_request. Unverified: the others.
	{ToolClaudeCode, KindEvent, "api_request"}: set("model", "input_tokens", "output_tokens", "cache_read_tokens",
		"cache_creation_tokens", "cache_creation_5m_tokens", "cache_creation_1h_tokens", "cost_usd", "cost_usd_micros",
		"duration_ms", "ttft_ms", "request_id", "speed", "query_source", "effort"),
	{ToolClaudeCode, KindEvent, "api_error"}: set("model", "status_code", "attempt", "duration_ms", "request_id", "speed",
		"query_source", "effort"), // not "error": the message text
	{ToolClaudeCode, KindEvent, "api_retries_exhausted"}: set("model", "status_code", "total_attempts",
		"total_retry_duration_ms", "speed"),
	{ToolClaudeCode, KindEvent, "tool_result"}: set("tool_name", "success", "duration_ms", "error_type", "decision_type",
		"decision_source", "tool_input_size_bytes", "tool_result_size_bytes", "request_id"), // not "error", "tool_input", "tool_parameters"
	{ToolClaudeCode, KindEvent, "compaction"}: set("trigger", "success", "duration_ms", "pre_tokens", "post_tokens",
		"precompute_reuse"), // not "error"

	// Claude Code metrics. Verified against the capture: session.count, cost.usage, token.usage, active_time.total.
	{ToolClaudeCode, KindMetric, "session.count"}:           set("start_type"),
	{ToolClaudeCode, KindMetric, "lines_of_code.count"}:     set("type", "model"),
	{ToolClaudeCode, KindMetric, "pull_request.count"}:      set(),
	{ToolClaudeCode, KindMetric, "commit.count"}:            set(),
	{ToolClaudeCode, KindMetric, "cost.usage"}:              set("model", "query_source", "speed", "effort"),
	{ToolClaudeCode, KindMetric, "token.usage"}:             set("type", "model", "query_source", "speed", "effort"),
	{ToolClaudeCode, KindMetric, "code_edit_tool.decision"}: set("tool_name", "decision", "source", "language"),
	{ToolClaudeCode, KindMetric, "active_time.total"}:       set("type"),

	// Gemini CLI events. All unverified (no capture).
	{ToolGeminiCLI, KindEvent, "api_response"}: set("model", "status_code", "duration_ms", "input_token_count",
		"output_token_count", "cached_content_token_count", "thoughts_token_count", "tool_token_count", "total_token_count",
		"auth_type"), // not "response_text"
	{ToolGeminiCLI, KindEvent, "api_error"}:        set("model_name", "status_code", "error_type", "duration", "auth_type"), // not "error.message"
	{ToolGeminiCLI, KindEvent, "tool_call"}:        set("function_name", "success", "duration_ms", "decision", "tool_type"), // not "function_args", "error"
	{ToolGeminiCLI, KindEvent, "chat_compression"}: set("tokens_before", "tokens_after"),

	// Gemini CLI metrics. Unverified; the page does not say whether they are delta or cumulative.
	{ToolGeminiCLI, KindMetric, "token.usage"}:       set("model", "type"),
	{ToolGeminiCLI, KindMetric, "session.count"}:     set(),
	{ToolGeminiCLI, KindMetric, "api.request.count"}: set("model", "status_code"),
	{ToolGeminiCLI, KindMetric, "lines.changed"}:     set("type"),
	{ToolGeminiCLI, KindMetric, "tool.call.count"}:   set("function_name", "success", "decision", "tool_type"),
}

// identityAttrs are the attributes that say whose usage it is. They are read from the record, and they are never
// copied into a fact's attributes.
const (
	attrEmail       = "user.email"
	attrAccountUUID = "user.account_uuid"
	attrUserID      = "user.id"         // Claude Code: a random anonymous id kept on the machine
	attrInstall     = "installation.id" // Gemini CLI
	attrSession     = "session.id"
	attrOrg         = "organization.id"
)

// contentAttrs are attributes known to carry content or free text. They are on no allow-list. The list exists for the
// privacy test, which feeds each of them and checks that none is stored; it is not what protects anything.
var contentAttrs = []string{
	// Claude Code
	"prompt", "prompt_text", "response", "tool_input", "tool_parameters", "error", "workspace.host_paths",
	"managed_settings.settings", "command_name", "request_body", "response_body",
	// Gemini CLI
	"request_text", "response_text", "function_args", "error.message", "gen_ai.input.messages", "gen_ai.output.messages",
	"gen_ai.system_instructions", "truncated_sequence", "reasoning",
}

// ContentAttributes returns the attribute names the privacy test feeds.
func ContentAttributes() []string { return append([]string(nil), contentAttrs...) }
