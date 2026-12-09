# AI Budget Control Tower

One budget for every AI tool a company uses.

| The problem | What this project does |
|---|---|
| Claude Code, Codex, Cursor, Copilot and API keys each have their own console and bill | Collects usage from all of them into one place |
| Nobody can say who used how much this week | Usage per person and per team, by day |
| A heavy user looks the same as a wasteful one | Finds waste, with the evidence (planned) |
| Budgets are set by guess | Divides one budget by need, not by past use (planned) |
| Limits live in each vendor's console | Enforces where a vendor or a proxy allows it (planned) |

A personal project that will not be released. It costs nothing to run: no API keys, no paid services. A simulator and
mock vendor APIs stand in for the real ones.

<p>
  <img src="docs/images/design-overview-light.png" width="49%" alt="Overview screen, light theme">
  <img src="docs/images/design-overview-dark.png" width="49%" alt="Overview screen, dark theme">
</p>

*Clickable mockup, second version ([design/](design/index.html)): one plain answer per screen, a spend-through-the-month chart, a bar per team. Open the file in a browser. The real screens follow it in milestone 3.*

## Status

| Layer | State |
|---|---|
| Database: tenancy, audit log, usage storage | built |
| Sign-in (email link, single sign-on) and roles | built |
| Telemetry receiver and pipeline (Claude Code; Gemini CLI unverified) | built |
| Simulated company and its telemetry | built |
| Admin JSON API (units, members, seats, sources, identities) | built |
| Screens | **not built**, only a clickable mockup |
| Analytics queries behind the screens | milestone 3 |
| Vendor connectors (Anthropic, OpenAI, Copilot, Cursor) | milestone 4 |
| Budgets, requests, alerts | milestone 5 |
| Enforcement through a proxy and vendor limits | milestone 6 |
| Savings findings, adaptive allocation | milestones 7 and 8 |

So this is a working back end, not yet a full-stack product. The plan is [SPEC.md](SPEC.md); every vendor fact in it is
marked verified (with date and page) or unverified.

## What works today

| | |
|---|---|
| **Tenancy** | PostgreSQL row level security scopes every query to one organization; the app role cannot turn it off |
| **Sign-in** | An emailed link (one use, 15 minutes, confirm page so mail scanners cannot use it up) or OpenID Connect with PKCE |
| **Roles** | Owner, finance, manager, admin, member, each limited to a subtree of the company |
| **Audit log** | Append-only and hash-chained; `tower audit-verify` finds the first altered entry |
| **Telemetry** | OTLP over HTTP with a token per source; only allow-listed fields are kept, no prompts or code |
| **Identity** | Matched by email, then by a link; the rest waits in a queue and moves when mapped |
| **Cost** | The tool's own figure, else a (simulated) price table; one signal counts so nothing is counted twice |
| **Rollups** | Hourly and daily, rebuilt from the records so they cannot drift |

## Try it

You need Docker and Go.

1. Start everything:
   ```sh
   make stack-up
   ```
2. Fill it with a month of simulated usage:
   ```sh
   make simulate
   ```
3. Open http://localhost:8080 and sign in as `lena.novak@kestrel.example` (password `demo`) or by email link at
   http://localhost:8025.
4. Look at what arrived: [docs/ingest.md](docs/ingest.md#storage) lists the tables, [docs/api.md](docs/api.md) the calls.

Real Claude Code works too: [connect it in a few lines](docs/ingest.md#connect-claude-code).

## Common tasks

| To do this | Run |
|---|---|
| Start, stop the whole stack | `make stack-up`, `make stack-down` |
| Send simulated usage (a week) | `make simulate DAYS=7` |
| Start a test database | `make db-up` |
| Run everything CI runs | `make check` |
| Check the stack as a person would use it | `make smoke` |
| Check the audit chain | `tower audit-verify -org kestrel-labs` |

## Docs

| | |
|---|---|
| [docs/ingest.md](docs/ingest.md) | telemetry to usage: connect, what is kept, who it belongs to, cost, limits |
| [docs/architecture.md](docs/architecture.md) | tenancy, sign-in, permissions, audit chain, the simulator |
| [docs/api.md](docs/api.md) | the JSON API and the receiver |
| [docs/security.md](docs/security.md) | what is defended, with the test, and what is not |
| [docs/running.md](docs/running.md) | settings, commands, the local stack, the demo people |
| [docs/decisions/](docs/decisions/README.md) | why it is built this way |
| [docs/roadmap.md](docs/roadmap.md) | milestones and what each one proves |

## How it is built

| | |
|---|---|
| Language | Go, one static binary |
| Database | PostgreSQL 16, tested against a real server (no mocks of the database) |
| Interface | React and TypeScript embedded in the binary, from milestone 3 |
| CI | format, vet, staticcheck, errcheck, gosec, tests with the race detector (85% coverage gate), a vulnerability scan, and a job that starts the whole stack and signs in both ways |
