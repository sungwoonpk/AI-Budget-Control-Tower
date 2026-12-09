# Ingest: from an agent's telemetry to usage

## The path

| Step | What happens | Code |
|---|---|---|
| 1. Send | The agent exports OTLP over HTTP with a source token | agent settings |
| 2. Receive | Token checked, body size and encoding checked, decoded | `internal/receiver` |
| 3. Filter | Only allow-listed fields survive; everything else is dropped here | `internal/otlp` |
| 4. Inbox | Each fact is stored once, keyed by (organization, source, record id) | `ingest.Accept` |
| 5. Normalize | A fact becomes one usage record with the same columns for every tool | `ingest.Normalize` |
| 6. Resolve | Whose is it: member by email, then by a link, else the unmatched queue | `ingest/identity.go` |
| 7. Price | Cost from the tool if it reported one, else from the price table | `ingest/pricing.go` |
| 8. Roll up | Hourly and daily totals rebuilt for the hours touched | `ingest/rollup.go` |

Steps 4 and 5 are separate on purpose: the receiver only has to write one row per fact and answer fast; the processor
does the rest in batches, one organization at a time.

## Connect Claude Code

1. In the product: create a source for **Claude Code** (`POST /api/v1/sources`). The token is shown once.
2. On each machine, set:

```sh
export CLAUDE_CODE_ENABLE_TELEMETRY=1
export OTEL_METRICS_EXPORTER=otlp
export OTEL_LOGS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer <token>"
```

3. Start Claude Code. A source's row shows when it last delivered, and what the receiver refused and why.

No prompts, code or tool output reach the product: they are not on the allow-list (see below).

## What is kept

| Tool | Signal | Kept | Status |
|---|---|---|---|
| Claude Code | `api_request` event | model, token counts (input, output, cache read, cache write), the tool's own cost, duration, request id | verified by a real capture, 9 Dec 2026 |
| Claude Code | `api_error`, `api_retries_exhausted` events | model, status code, attempt | docs only |
| Claude Code | metrics `session.count`, `lines_of_code.count`, `commit.count`, `pull_request.count`, `code_edit_tool.decision`, `active_time.total` | the increments | verified by capture |
| Claude Code | metrics `token.usage`, `cost.usage` | the increments, used only when the organization counts metrics | verified by capture |
| Gemini CLI | `api_response`, `api_error` events; `token.usage`, `session.count`, `api.request.count`, `lines.changed` metrics | model, token counts, status | **unverified**: built from the documentation, no capture yet |

Anything not in the table is dropped before storage, including every field that can hold a prompt, a response, code, a
command, a file path or an error message. Dropped events are counted by reason ("event not used"), never by name,
because the name comes from the sender.

## Events or metrics

Agents report the same usage twice, once as an event per request and once as a metric. Counting both would double
every number, so each organization picks one signal per tool for tokens and cost.

| | `events` (default) | `metrics` |
|---|---|---|
| Tokens and cost | from `api_request` events | from `token.usage` and `cost.usage` |
| Request counts | yes | no (metrics have none) |
| Request id, per-request detail | yes | no |
| Activity (lines, commits, PRs, sessions, active time) | from metrics | from metrics |
| Errors | from events | from events |

Change it with `PUT /api/v1/tools/{id}/usage-source`. Facts already in the inbox for the other signal are skipped.

## Who it belongs to

| Order | Rule |
|---|---|
| 1 | The email on the record equals a member's email |
| 2 | An identity link exists for that email, account id or device id |
| 3 | Otherwise it goes to the **unmatched queue** |

- Unmatched usage is stored and counts against the organization. Nothing is dropped.
- When an email matched and the record carried an account id, the account id is learned, so later records without an
  email still find the member. Device ids are never learned: one machine can have several people.
- An administrator maps a queued identity to a member: the usage moves, rollups are rebuilt, later records match
  directly. `unmap` undoes it and sends the usage back to the queue.
- A member added to the directory later is picked up on the next processing pass without anyone mapping anything.
- A record with no handle at all is filed as `device:unknown`.

## What it costs

| Case | Cost on the record |
|---|---|
| The tool reported a cost (Claude Code events) | that number, `estimated`, no price version |
| The tool reported none (Gemini CLI) | tokens times the price table, `estimated`, with the table's version |
| The model has no price | none; the record is flagged `unpriced` and counted in the rollups |

The seeded price table is **simulated** and says so in its label. It shows the mechanism; it is not what any vendor
charges. Reasoning tokens are priced as output; cache reads at a tenth of input and cache writes at 1.25 times input in
the simulation. Sums use big integers, so a month of tokens cannot overflow.

## Limits and failure behavior

| Situation | Behavior |
|---|---|
| Unknown or revoked token | `401`; after 30 misses a minute from one address, `429` |
| Body over 16 MiB (also after decompression) | `413` |
| Not protobuf or JSON | `415` |
| Cumulative metrics | refused with a message naming the setting that fixes it (partial success, not retried) |
| Another tool's events on this token | refused with a message (partial success) |
| Timestamp older than 35 days or more than a day ahead | refused with a message; `TOWER_INGEST_MAX_AGE` widens it |
| The same export sent again | accepted, stores nothing new |
| Database unavailable | `503` with `Retry-After`; the agent retries |
| A fact the processor cannot place (an impossible time) | marked `refused` in the inbox, the batch goes on |

gRPC is not served; every agent we support can send OTLP over HTTP.

## Storage

| Table | Holds | Notes |
|---|---|---|
| `sources` | token hashes, last delivery, last problem | the secret is never stored |
| `inbox` | allow-listed facts, once each | dedupe key; processed rows are kept 7 days |
| `usage_records` | one row per fact | partitioned by month; the application can only insert, and re-point `member_id` |
| `usage_hourly`, `usage_daily` | rollups | rebuilt from records, never incremented; days are UTC |
| `identity_links`, `unmatched_identities` | who is who | |
| `prices`, `price_versions` | the price table | shared, read-only for the application |

A second guard against double counting sits in `usage_records` itself (unique on organization, source, record id and
time), so a retry after the inbox forgot it still counts once.
