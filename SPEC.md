# SPEC: AI Budget Control Tower

One budget for every AI tool a company uses.
Status: 9 December 2026. Milestones 0 (design), 1 (foundation) and 2 (ingest) are built; see docs/roadmap.md. The rest is design.
A personal project: it will not be released or sold. The bar is the best system we can design, not the smallest one that ships.

---

## 1. The problem

Companies hand every engineer several AI tools at once: Claude Code, Codex, Cursor, GitHub Copilot, Gemini, and API keys for their own products. Each tool has its own console, its own bill and its own idea of a user. Nobody can answer simple questions:

- Who used how much this week, across all tools, and what did it cost?
- Which team will be over budget by the end of the month?
- Is a heavy user productive or wasteful?
- Where does money go that buys nothing (idle seats, the most expensive model for trivial work, cache rebuilt on every turn, agents retrying in a loop)?
- How do we give more to the people who need it without giving more to the people who waste it?

The vendors are adding controls inside their own walls (Claude Enterprise has per-user spend limits and increase requests since June 2026, section 6). None of them sees the other tools, so none of them can manage one budget.

**What we build:** a system that collects AI usage from every tool, attributes it to people and teams, shows it clearly, finds waste, divides one budget fairly and adaptively, and enforces it wherever an enforcement point exists.

## 2. Who uses it

| Role | What they need | What they see |
|---|---|---|
| Owner (CTO, VP Engineering) | Total spend, trend, forecast, whether it pays off | Everything |
| Finance | Spend by cost center, month close, estimated against billed | Costs and reports, no per-person detail unless granted |
| Manager | Their teams' usage, budget, requests to approve, waste in their teams | Their own subtree of the org |
| Admin | Connectors, identities, policies, SSO, audit | Settings, not usage, unless also another role |
| Member (every employee) | Their own usage, allowance, how to ask for more, how to spend less | Only themselves, and exactly what their manager sees about them |

## 3. Principles

1. **One budget across every tool.** Seats and usage, all vendors, one number.
2. **Every number explains itself.** Source, freshness, and whether it is estimated (from telemetry) or billed (from the vendor's cost API).
3. **No content, ever.** Prompts, code, tool inputs and outputs are never stored. Where a source sends them, the receiver drops them before anything is written.
4. **Fair, not punitive.** Allocation rewards need, not waste. No leaderboards of individuals.
5. **Nothing changes for developers unless the company chooses.** Collecting needs no proxy. Enforcement is opt-in per tool.
6. **Honest about control.** For each tool the product says whether it can block, can set the vendor's own limit, or can only warn.
7. **Calm design.** Apple-like: clarity, plenty of space, one accent color, motion only where it explains (section 13).

## 4. Concepts

| Term | Meaning |
|---|---|
| Organization | The company. The system is multi-organization in its data model from day one. |
| Org unit | A node in the company tree: division, department, team. A member belongs to one primary unit. |
| Cost center | A finance label on an org unit, inherited down the tree, used for chargeback. |
| Member | A person, identified by their work email, synced from the directory. |
| Identity | A member's account in one tool (an email, an account UUID, an API key name, a GitHub login). Many identities map to one member. |
| Source | A connection that brings data in: a telemetry receiver, a vendor API connector, the proxy, or a file import. |
| Usage record | One normalized fact: who, tool, model, when, tokens by kind, requests, cost, whether estimated or billed, source. |
| Seat | A fixed monthly license for a tool, with its cost. |
| Budget | Money for a period (month) on an org unit. Budgets nest: a child's budgets sum to at most its parent's. |
| Allowance | The part of a team's budget given to one member for the period. |
| Pool | The part of a team's budget not given to anyone yet, from which top-ups are paid. |
| Policy | Rules for allowances: base amount, floor, ceiling, reallocation, thresholds, what happens at 100%. |
| Enforcement point | Where a limit can be applied: the proxy (hard), a vendor limit API (vendor-side), or alerts only. |
| Increase request | A member asking for more, approved by a manager or by policy. |
| Finding | A detected waste pattern with an estimated monthly saving and a suggested action. |

## 5. Collecting usage

Three kinds of source, all normalized into the same usage record.

**Telemetry receivers.** The system runs an OTLP receiver (gRPC and HTTP, protobuf and JSON). Coding agents send metrics and events to it directly. Per-request detail, near real time.

**Vendor API connectors.** Scheduled pulls from vendor admin APIs. Slower, but the billed truth, and the only way to see seats and tools without telemetry.

**The proxy.** An OpenAI-compatible and Anthropic-compatible proxy (reusing llm-gateway's routing, translation, reservation and settlement) for traffic that uses API keys. The only place a request can be refused before it costs money.

**File import.** CSV for anything else: an invoice, a seat list, a tool without an API.

### 5.1 What each tool offers (checked against official documentation on 9 December 2026)

| Tool | Source | Per user | Grain and delay | Gives cost | Can we enforce |
|---|---|---|---|---|---|
| Claude Code | OTLP metrics and events | Yes: `user.email`, `user.account_uuid`, `organization.id` | Each API request; metrics every 60 s, events every 5 s by default | Yes, estimated (`cost_usd` per request) | No, through telemetry |
| Claude Code (API orgs) | Claude Code Analytics API | Yes: actor email or API key name | Daily, about 1 hour delay | Yes, estimated, per model | No |
| Claude Enterprise | Spend limits Admin API | Yes | Current month | Spend so far | **Yes**: set or clear a per-user limit, approve or deny increase requests |
| Anthropic API | Usage and Cost API (and the newer Usage and Cost Analytics API, beta) | To verify (grouping options) | To verify | Yes, billed | No (proxy instead) |
| OpenAI API | Usage and Costs API | `user_id`, `api_key_id`, `project_id` | 1 minute, 1 hour or 1 day buckets (costs: 1 day) | Yes, billed | No (proxy instead) |
| Codex | OTLP metrics | Only through resource attributes the admin sets (`user.email`, `team.id`, `cost_center`) | Per turn | Tokens; no cost metric documented, so cost comes from our price table | No |
| Gemini CLI | OTLP metrics and events | `user.email` when signed in | Per request | Tokens; no cost metric documented, so cost comes from our price table | No |
| GitHub Copilot | Usage metrics REST reports | Yes, daily user reports (fields to verify) | Daily, up to two days delay | Seats from the seat API; premium request cost per user to verify | To verify |
| Cursor | Admin API | To verify | To verify | To verify | To verify |
| Any API-key traffic | The proxy | Yes, by key mapped to a member | Each request, live | Yes, from the price table, then settled | **Yes**: hard limit before the call |

Facts the design relies on, from the documentation:

- Claude Code metrics: `claude_code.token.usage` (attribute `type`: `input`, `output`, `cacheRead`, `cacheCreation`; `model`), `claude_code.cost.usage` (USD), `claude_code.session.count`, `claude_code.lines_of_code.count`, `claude_code.commit.count`, `claude_code.pull_request.count`, `claude_code.code_edit_tool.decision`, `claude_code.active_time.total`. Events: `claude_code.api_request` (model, `cost_usd`, `duration_ms`, input, output and cache tokens), `claude_code.api_error` (status, `attempt`), `claude_code.tool_result`, `claude_code.compaction`, `claude_code.api_retries_exhausted`, and others.
- Claude Code does not log prompt content unless `OTEL_LOG_USER_PROMPTS` is set. Admins can enforce the telemetry settings and lock the endpoint through managed settings.
- Gemini CLI logs prompts by default (`logPrompts` defaults to true). The receiver must drop them. The Gemini CLI page says it was replaced by Antigravity CLI on 18 June 2026; the connector follows whatever that CLI emits, checked when it is built.
- The Claude Code Analytics API does not return subscription plan usage (Pro, Max, Team, Enterprise). Enterprise organizations use the Claude Enterprise Analytics API, which is to be read when its connector is built.
- Claude Enterprise spend limits: only per-user overrides can be written through the API (in cents, `null` is unlimited). Group and organization defaults are set in Anthropic's admin UI. 60 requests a minute.

Not verified yet (each connector milestone starts by reading the current documentation, and the connector's page in the product says what was verified and when):

- Cursor's Admin API (the documentation page redirected to another host when fetched). Search results mention `/teams/daily-usage-data`, `/teams/spend` and `/teams/filtered-usage-events`; none of this is relied on until read.
- Codex metric names and token type values.
- Whether Copilot budgets can be set through an API, the fields of its daily user reports, and per-user premium request cost.
- The grouping options of Anthropic's Usage and Cost API.
- Whether Claude Enterprise per-user limits cover Claude Code usage by seat users.

### 5.2 Normalization

Every source becomes usage records with the same fields: organization, member (after identity resolution, or an unmatched identity), tool, model (normalized name plus the vendor's raw name), timestamp, tokens split into input, output, cache read, cache write, reasoning; requests; errors and retries; cost (amount, currency, `estimated` or `billed`, price table version); source and source record id (for deduplication); session id where the source has one.

When two sources cover the same usage (Claude Code telemetry and the Analytics API), the billed or later source reconciles the estimated one for that member and day. Both stay visible on the reconciliation page.

### 5.3 Identity resolution

- Members come from the directory (SCIM, or CSV, or manual).
- Each source identity is matched by email first, then by an admin-confirmed mapping (GitHub login, API key name, account UUID).
- Unmatched identities go to a queue with their usage so far. Nothing is dropped: usage of an unmatched identity counts against the organization until it is mapped, then moves.

## 6. Features

Tags: **[1]** first build, **[2]** second, **[3]** later. Everything listed is in scope; the tag is order, not optionality.

### 6.1 Overview [1]
- Spend this month against budget, with forecast to month end and the date the budget runs out at the current pace.
- Change against last month and the same point last month.
- Spend by tool, by top org units, by model.
- Open increase requests, alerts, and the three largest savings findings.
- Freshness of every source, with a warning when one is late.

### 6.2 Analytics explorer [1]
- Measures: cost (estimated, billed), tokens by kind, requests, sessions, active users, cost per active user, cache hit rate, error and retry rate.
- Group by: org unit, cost center, member, tool, model, day, week, month.
- Statistics per member over a period: total, daily average, median, 90th percentile, active days.
- Filters, comparison with a previous period, and a saved view.
- Trends with anomaly marks (a day far outside a member's or team's normal range).
- Every chart has a table view and CSV export.

### 6.3 Teams and people [1]
- Team page: budget, pool, allowances, members, trend, findings, requests.
- Member page: usage by tool and model, allowance and its history, findings that concern them, sessions (counts and cost only).
- Rules of visibility from section 2. Organizations can set a minimum group size below which only aggregates are shown.

### 6.4 Budgets and allocation [1 core, 2 adaptive]
- Budget tree: organization, then units, each with a monthly amount, a reserve, and a policy.
- Allowance policies:
  - **Fixed:** the same amount for everyone in the unit.
  - **Pooled:** a base for everyone, the rest in a pool for top-ups.
  - **Adaptive [2]:** the reallocation run in section 7.
- Rollover rule: unused allowance returns to the pool at the end of the period, or partly rolls over.
- Increase requests: a member asks with an amount and a reason. The manager approves or denies, or the policy approves automatically up to a limit. Requests made inside a vendor's product (Claude Enterprise) are pulled in and answered here.

### 6.5 Limits and enforcement [2]
- Thresholds per policy (for example 50%, 80%, 100%) with an action for each: notify the member, notify the manager, block.
- At 100%: block (where possible), allow with notice, or switch to a cheaper model through the proxy.
- Enforcement matrix page: for each tool, which of block, vendor limit or warn applies, and why.
- Vendor limit sync: allowances are written to Claude Enterprise as per-user limits, and the effective limits are read back and compared. A difference is shown, not hidden.
- Exemptions with an end date (an incident, a launch week), logged in the audit trail.

### 6.6 Waste and savings [2]
Each finding has evidence, an estimated monthly saving computed from the member's own usage, an action, and a state (open, accepted, dismissed with reason).

| Finding | Detected from |
|---|---|
| Idle seats | A paid seat with no activity for 30 days |
| Overlapping tools | One member paying seats for two tools used for the same job |
| Expensive model for small work | Many short requests on the most expensive model |
| Cache rebuilt | Low cache read share, high cache write share, after pauses |
| Retry loops | `api_error` with rising `attempt`, `api_retries_exhausted` |
| Runaway sessions | A session far above the member's and team's normal cost |
| Compaction churn | Repeated `compaction` events in one session |
| Failed tool storms | Many failing `tool_result` events in a row |
| Weekend or night spikes | Usage with no matching activity pattern (possible leaked key) |

### 6.7 Value signals [2]
- From sources that report them: lines added and removed, commits and pull requests by the agent, edit decisions accepted and rejected (Claude Code); daily user metrics (Copilot).
- Shown next to cost as cost per accepted edit, cost per agent commit, at team level by default.
- Used by the adaptive allocation to tell productive heavy use from waste (section 7). Never shown as a ranking of people, never labelled as performance.

### 6.8 Alerts and notifications [1]
- Channels: in the app, email, Slack, and signed webhooks.
- Triggers: thresholds, forecast to exceed budget, anomaly, a source late or failing, a new unmatched identity, a request waiting longer than a set time.
- Weekly digest per role.
- Quiet hours and a per-member preference.

### 6.9 Finance [2]
- Chargeback by cost center for a closed month, with seats and usage separated.
- Estimated against billed per tool and month, and the difference.
- Price tables with versions and effective dates, so a past month is not repriced.
- Month close: a frozen report, exported as CSV and PDF.

### 6.10 Member self-service [1]
- My usage, my allowance, days left at my pace, my findings with tips, my requests.
- Ask for more.
- The same data about me that my manager sees, stated on the page.

### 6.11 Administration [1 core, 2 the rest]
- Sign in: email link for the demo [1], OIDC single sign-on [1], SAML [3].
- Directory sync with SCIM [2], CSV import [1].
- Roles from section 2, scoped to a subtree of the org.
- Connectors: add, test, see health, last run, records in, errors, and what was verified about that vendor's API.
- Audit log of every change to budgets, policies, limits, roles, connectors and exemptions, with who, when, before and after. Append-only, hash-chained.
- Data retention (default 13 months of records, daily rollups kept longer).
- Privacy settings: minimum group size, whether managers see individual pages.
- API tokens for the public API.

### 6.12 Public API and webhooks [2]
- REST API for everything the interface does, described by an OpenAPI file that a test keeps true.
- Webhooks for alerts, requests and findings, signed.

## 7. Adaptive allocation

The goal is to give more to people who need more, without paying people for waste. Runs weekly (configurable), per org unit, as a proposal that a manager applies or that the policy applies automatically.

Inputs per member: base allowance `b`, floor `f`, ceiling `c`, spend so far, spend over the last four weeks, waste flagged by findings, value signals where they exist, open requests.

1. **Need.** Forecast spend for the rest of the period from the last four weeks, with weekday patterns, after removing spend that findings flagged as waste. This is "need", not "use".
2. **Release.** A member whose need is well below their allowance gives part of the difference back to the pool, never going below the floor, and never more than a set share per run.
3. **Top up.** Members whose need is above their allowance get top-ups from the pool, in proportion to the shortfall, weighted down where the waste share is high, capped by the ceiling and by a maximum change per run.
4. **Reserve.** The pool keeps a reserve for requests and new members.
5. **Explain.** Each change carries a sentence the member sees: "Raised by $40: your last four weeks forecast $310 against $270, and none of it was flagged."
6. **Apply.** Allowances are written to enforcement points. Vendor-side limits are read back.

Guardrails: no allowance changes by more than a set share in one run; a manager can pin a member's allowance; new members start at the base; the algorithm, its inputs and its output for every run are stored and can be replayed.

## 8. Privacy and trust

- No prompts, code, tool inputs or outputs, assistant text or raw bodies are stored. The OTLP receiver keeps an allow-list of attributes per source and drops the rest before writing. A test feeds every known content attribute and checks that nothing reaches storage.
- Members see what their manager sees about them.
- The audit log records who looked at an individual's page.
- Session ids are kept only as an opaque hash.
- Retention and deletion of a member's data on request.

## 9. Architecture

| Part | Choice | Why |
|---|---|---|
| Backend | Go | Reuses llm-gateway (proxy, translation, reservation, settlement, limits) and Leanfox (Claude Code session reading); one static binary |
| Database | PostgreSQL | Usage records partitioned by month, hourly and daily rollup tables, row-level organization scoping |
| Queue and jobs | PostgreSQL (`SKIP LOCKED` job table) | No extra service; connector runs, allocation runs, notifications |
| Telemetry | Built-in OTLP receiver, gRPC and HTTP | Coding agents send straight to it |
| Frontend | React, TypeScript, Vite, embedded in the binary | One deployable; the design system in section 13 built in plain CSS with tokens, Radix primitives for accessible behavior |
| Charts | A small chart layer on SVG following the dataviz rules | Thin marks, one axis, hover, table view, light and dark |
| Auth | OIDC (Keycloak in the local stack), sessions in cookies, CSRF protection | Free to run locally |
| Run it | Docker Compose: the binary, Postgres, Keycloak, a mail catcher, the simulator | One command |

Flows:
1. Sources write raw records to an inbox table (deduplicated by source and source record id).
2. The normalizer resolves identities, prices records, and writes usage records.
3. Rollups update hourly and daily aggregates.
4. Rules run on new data: thresholds, anomalies, findings.
5. The allocation run reads aggregates and writes allowances and enforcement actions.
6. Notifications go out from a job table.

## 10. Without spending money

- **Simulator.** Generates a believable company: a tree of units, a few hundred members with roles and cost centers, seats for each tool, and usage with weekday rhythm, holidays, heavy-tailed users, onboarding ramps, and planted waste of every kind in 6.6. Deterministic by seed. It feeds the product the same way real sources do: OTLP to the receiver and the vendor connectors against mock vendor APIs.
- **Mock vendor APIs.** Each follows the documented request and response of the real API (5.1), including pagination, rate limits and delays. A real key and URL replace the mock by configuration only.
- **Real data that costs nothing.** Claude Code on this machine can send real telemetry to the receiver. Leanfox reads real local sessions. The proxy runs against Ollama.
- **Nothing paid.** No API key is needed to run, develop or demonstrate any of it.

## 11. Screens

| Screen | Purpose |
|---|---|
| Overview | 6.1 |
| Explore | 6.2 |
| Teams, Team | 6.3, 6.4 |
| People, Person | 6.3 |
| Budgets | The budget tree, policies, the next allocation proposal |
| Requests | Increase requests to decide |
| Savings | Findings, by saving |
| Alerts | Rules and history |
| Finance | Chargeback, reconciliation, month close |
| My usage | 6.10 |
| Settings | Sources, identities, roles, SSO, directory, privacy, retention, API tokens, audit log |
| Onboarding | First run: connect a source or start the simulator, import people, set a budget |

## 12. Quality bar

- Every number on screen can be traced to records (a "how was this computed" panel).
- Tests: unit, integration against Postgres, connector contract tests against the mocks, receiver tests with recorded OTLP payloads, the privacy test in section 8, the allocation algorithm with property tests, end-to-end browser tests of the main flows, and visual checks of each screen in light and dark.
- Performance target, measured with the simulator: a year of a 2,000-person company loads and every overview and explorer query answers in under 300 ms at p95 on a laptop.
- Accessibility: WCAG 2.2 AA, keyboard paths for every action, screen reader labels on charts with a table view.
- CI with the same rigor as llm-gateway.

## 13. Design: Apple-like

The feeling: calm, precise, quiet until something needs attention. Following Apple's Human Interface Guidelines in spirit (clarity, deference, depth), without copying Apple's apps or using Apple's assets.

- **Type:** the system font stack (`-apple-system, BlinkMacSystemFont, system-ui, "Inter", sans-serif`); San Francisco on Apple devices, Inter elsewhere. Large titles on each page (34 px semibold), section titles 20 px, body 15 px, captions 12 px. Tabular figures in tables and axes.
- **Color:** neutral grays for nearly everything, one accent (a system-like blue) for actions and selection, semantic colors (green, orange, red) only for state, always with an icon and a word. Full light and dark themes, each chosen, not inverted.
- **Layout:** a left sidebar with a translucent material, content on a light gray page with white cards, 8 px grid, generous margins, 12 px corner radius on cards and 8 px on controls, hairline separators instead of borders.
- **Numbers first:** big, plain figures with one line of context under each ("$42,180 of $60,000, on pace for $57,900").
- **Charts:** thin lines and bars, one axis, few gridlines, direct labels, hover details, a table view. No 3D, no gradients, no pie charts.
- **Controls:** segmented controls for periods, sheets that slide up for edits, popovers for details, toggles with clear labels, confirmations only for destructive actions.
- **Motion:** short, physical, and only to show where something came from or went. Respects reduced motion.
- **Empty states and errors:** a sentence of what happened and the one thing to do next.
- **Writing:** plain words, sentence case, no jargon on the surface (details behind "how was this computed").

A design pass comes before the frontend is built: the main screens drawn as static pages in both themes and reviewed.

## 14. Milestones

One branch and one pull request each. Every milestone ends with its tests green, its docs written, and a demo with the simulator.

| # | Milestone | Contents |
|---|---|---|
| 0 | Design | Static designs of Overview, Explore, Team, Person, Budgets, Requests, Savings, My usage, Settings, light and dark |
| 1 | Foundation | Repo, CI, Postgres schema and migrations, organizations, units, members, roles, sign in (email link and OIDC with Keycloak), audit log, the simulator's company and seats |
| 2 | Ingest | OTLP receiver with the privacy allow-list, Claude Code and Gemini mappings, inbox, normalizer, identity resolution and the unmatched queue, pricing, rollups |
| 3 | See it | Overview, Explore, Teams, People, My usage, with the design system and chart layer |
| 4 | Vendor connectors | Mock and real connectors for the Anthropic Usage and Cost API, Claude Code Analytics API, OpenAI Usage and Costs API, GitHub Copilot reports, Cursor (after its documentation is read), CSV import, reconciliation |
| 5 | Budgets | Budget tree, fixed and pooled policies, increase requests, thresholds, alerts by email, Slack and webhook, weekly digest |
| 6 | Enforcement | Proxy from llm-gateway with allowances as limits, Claude Enterprise spend limit sync and increase request handling, enforcement matrix, exemptions |
| 7 | Savings and value | Findings in 6.6 with savings and actions, value signals in 6.7 |
| 8 | Adaptive allocation | Section 7 with proposals, explanations, replay, and property tests |
| 9 | Finance and API | Chargeback, month close, price table versions, public API, OpenAPI, webhooks |
| 10 | Hardening | SCIM, retention and deletion, performance target, accessibility audit, security review, a full demo script and README with screenshots |

## 15. Not doing

- Storing or analyzing prompt or code content.
- Ranking individuals or scoring their performance.
- Monitoring screens or installing agents on laptops.
- Billing for this product, or payments of any kind.
- A mobile app.

## 16. Open questions

1. Which tools a demo company should have by default (all of them, or a typical mix).

## Sources (read 9 December 2026)

- Claude Code monitoring: https://code.claude.com/docs/en/monitoring-usage
- Claude Code LLM gateway: https://code.claude.com/docs/en/llm-gateway
- Claude Code Analytics API: https://platform.claude.com/docs/en/build-with-claude/claude-code-analytics-api
- Usage and Cost API: https://platform.claude.com/docs/en/manage-claude/usage-cost-api
- Spend limits API: https://claude.com/changelog/spend-limits-api, https://platform.claude.com/docs/en/manage-claude/spend-limits-api
- Admin visibility and spend controls: https://claude.com/blog/giving-admins-more-visibility-and-control-over-claude-usage-and-spend
- OpenAI Usage API: https://developers.openai.com/api/reference/resources/organization/subresources/usage
- Codex with OpenTelemetry (AWS): https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/coding-agents-codex.html
- Gemini CLI telemetry: https://geminicli.com/docs/cli/telemetry/
- GitHub Copilot usage metrics API: https://docs.github.com/en/rest/copilot/copilot-usage-metrics
- GitHub Copilot premium requests: https://docs.github.com/en/copilot/how-tos/manage-and-track-spending/monitor-premium-requests
