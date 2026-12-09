# 0008: Events or metrics for tokens and cost, never both

Status: accepted, milestone 2.

## Decision

Each organization chooses, per tool, which signal counts for tokens and cost: `events` (the default) or `metrics`. The
other is ignored for those measures. Activity (lines, commits, pull requests, sessions, active time) always comes from
metrics, and errors always from events, because each exists in only one place.

## Why

Claude Code reports a request twice: as an `api_request` event with every token count and its cost, and as
`token.usage` and `cost.usage` metric increments. Summing both doubles every number. An event has a request id, the
model and all token kinds on one record, so events are the default; metrics are for organizations that cannot send logs.

## Consequences

- In metrics mode there are no request counts.
- In metrics mode `token.usage` records are not priced from the table, because `cost.usage` carries the cost of the
  same usage; pricing both would count it twice.
- Metrics must be deltas. A cumulative metric cannot be turned into increments without remembering the sender's
  previous value, which a retried or reordered export would corrupt, so cumulative data is refused with a message
  that names the setting that fixes it.
- Changing the setting does not rewrite history: records already stored stay, and inbox rows of the other signal are
  skipped.
