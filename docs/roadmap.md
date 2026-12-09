# Roadmap

The plan is [SPEC.md](../SPEC.md) section 14. Each milestone is one branch and one pull request, ends with tests green
and docs written, and has a demo against the simulator.

| # | Milestone | State | What it proves |
|---|---|---|---|
| 0 | Design | done | The product's screens, light and dark, reviewed before any frontend exists |
| 1 | Foundation | done | One organization cannot see another; sign-in without passwords; roles with scope; an audit log that shows tampering; a simulated company |
| 2 | Ingest | done | Real telemetry (Claude Code and Gemini mappings) lands as normalized usage records, with identity resolution and no content stored |
| 3 | See it | planned | The overview, explorer, teams, people and my-usage screens on real data, with the chart layer |
| 4 | Vendor connectors | planned | Mock and real connectors, reconciled against telemetry |
| 5 | Budgets | planned | Budget tree, policies, increase requests, thresholds and alerts |
| 6 | Enforcement | planned | Allowances applied at the proxy and through vendor limits, with an honest matrix of what can be blocked |
| 7 | Savings and value | planned | Waste findings with evidence and savings; value signals |
| 8 | Adaptive allocation | planned | Allowances that follow need, with explanations and replay |
| 9 | Finance and API | planned | Chargeback, month close, public API, webhooks |
| 10 | Hardening | planned | SCIM, retention, performance and accessibility targets, security review, the full demo |

## Left from milestone 1

- Anchor the audit chain's latest hash outside the database (milestone 10).
- A proxy-aware rate limit (needed before any deployment behind a reverse proxy).
- Retries for the sign-in email (milestone 5, with the job table).

## Left from milestone 2

- Verify the Gemini CLI mapping against a real capture (needs the CLI and a login, which costs nothing but time).
- gRPC for OTLP, only if an agent we support cannot send HTTP.
- Organization time zones for daily rollups (days are UTC today).
- Re-pricing records when a new price table version is published (milestone 9, with price table versions).
- A proxy-aware limit for the receiver, with the one for sign-in.
