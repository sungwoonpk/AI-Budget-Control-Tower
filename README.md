# AI Budget Control Tower

One budget for every AI tool a company uses.

Companies hand engineers Claude Code, Codex, Cursor, GitHub Copilot and API keys at the same time. Each tool has its
own console, its own bill and its own idea of a user, so nobody can say who used how much this week, which team will
overrun, or whether a heavy user is productive or wasteful. This project collects usage from every tool, attributes it
to people and teams, finds waste, divides one budget by need rather than by use, and enforces it where an enforcement
point exists.

It is a personal project and will not be released. The bar is the best system I can design, not the smallest one that
ships. It costs nothing to run: no API keys, no paid services. A simulator and mock vendor APIs stand in for the real
ones, and a real key plugs in later by configuration.

<p>
  <img src="docs/images/design-overview-light.png" width="49%" alt="Overview screen, light theme">
  <img src="docs/images/design-overview-dark.png" width="49%" alt="Overview screen, dark theme">
</p>

*The overview from the milestone 0 design (a clickable mockup in [design/](design/index.html)). The real screens arrive
in milestone 3.*

## Status

| # | Milestone | State |
|---|---|---|
| 0 | Design: spec and mockups of 11 screens | done |
| 1 | Foundation: schema, tenancy, sign-in, roles, audit log, simulated company | **done** |
| 2 | Ingest: OTLP receiver, normalizer, identity resolution, pricing, rollups | next |
| 3 to 10 | Screens, vendor connectors, budgets, enforcement, savings, adaptive allocation, finance and API, hardening | planned |

The full plan is [SPEC.md](SPEC.md). Every vendor fact in it is marked verified (with the date and the documentation
page) or unverified.

## What works today

- **Multi-organization from the first table.** Row level security in PostgreSQL scopes every query to one
  organization; the application runs as a role that cannot switch it off.
- **Sign in without passwords:** an emailed link (one use, 15 minutes, confirmed on a page so mail scanners cannot use
  it up) or single sign-on through OpenID Connect with PKCE. Keycloak runs in the local stack.
- **Roles with scope:** owner, finance, manager, admin and member, each limited to a subtree of the company tree. An
  admin cannot make anyone an owner, and the last owner cannot be removed.
- **An audit log that shows tampering:** every change is recorded in the same transaction, append-only and
  hash-chained. `tower audit-verify` finds the first altered entry.
- **A simulated company:** `tower seed` creates 312 people in 4 departments and 12 teams, with roles and seats, the same
  way every time for a given seed.

## Try it

You need Docker and Go.

```sh
make stack-up        # Postgres, a mail catcher, Keycloak and the server
open http://localhost:8080
```

Sign in with the email link (read it at http://localhost:8025) or with single sign-on as `lena.novak@kestrel.example`,
password `demo`. [docs/running.md](docs/running.md) lists the demo people, the settings and every command.

```sh
make db-up           # a throwaway PostgreSQL for the tests
make check           # format, vet, staticcheck, errcheck, gosec and the tests with the race detector
make smoke           # with the stack up: sign in by email link and by single sign-on
```

## How it is built

Go, PostgreSQL, one static binary. The interface (React and TypeScript, embedded in the binary) comes in milestone 3.

| | |
|---|---|
| [docs/architecture.md](docs/architecture.md) | tenancy, sign-in, permissions, the audit chain, the simulator |
| [docs/api.md](docs/api.md) | the JSON API of the foundation |
| [docs/security.md](docs/security.md) | what is defended, how, and what is not |
| [docs/running.md](docs/running.md) | settings, commands, the local stack, the demo people |
| [docs/decisions/](docs/decisions/README.md) | why it is built this way |
| [docs/roadmap.md](docs/roadmap.md) | milestones and what each one proves |

The tests run against a real PostgreSQL, because row level security, the audit trigger and the migrations are the
database's work and a mock would only repeat what I believe about it. CI runs them, the linters, a vulnerability scan,
and a job that starts the whole compose stack and signs in through both paths.
