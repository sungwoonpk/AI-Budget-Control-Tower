# Running it

## The local stack

```sh
make stack-up      # build the image and start everything; waits until it is healthy
make smoke         # sign in by email link and by single sign-on, from the command line
make stack-down    # stop and delete the data
```

| Service | Address | |
|---|---|---|
| the product | http://localhost:8080 | |
| mail catcher | http://localhost:8025 | sign-in emails arrive here |
| telemetry receiver | http://localhost:4318 | agents send OTLP here; see [ingest.md](ingest.md) |
| Keycloak | http://localhost:8081 | admin console login `admin` / `admin` |

The stack seeds the simulated company on first start. These people exist in Keycloak as well, with the password `demo`:

| Person | Role |
|---|---|
| `lena.novak@kestrel.example` | owner |
| `diego.weber@kestrel.example` | admin |
| `yuna.garcia@kestrel.example` | finance |
| `ibrahim.chen@kestrel.example` | manager of Platform |
| `aisha.kim@kestrel.example` | member of Platform |

Every other simulated person can sign in by email link. Ports 8080, 8081, 8025 and 4318 must be free.

### Fill it with usage

```sh
make simulate           # a month of simulated Claude Code telemetry for the 312 people
make simulate DAYS=7    # a week
```

It creates a source named "simulator" for the run; revoke it afterwards. Costs shown are from the simulated price table.

## Commands

```
tower serve [-migrate]       run the server; -migrate applies migrations first
tower migrate                apply migrations and exit
tower seed [flags]           load the simulated company
tower simulate -org X [flags] send simulated telemetry to a running receiver
tower audit-verify -org X    check an organization's audit chain
tower version
```

`tower seed` flags: `-seed N` (the same seed gives the same company), `-people N` (at least 45), `-slug`, `-name`,
`-domain`, `-as-of YYYY-MM-DD` (the company's "today"), and `-if-missing` (do nothing if the organization exists).

`tower simulate` flags: `-org SLUG` (required), `-endpoint` (default `http://localhost:4318`), `-token` (use an existing
source instead of making one), `-days N` (default 30, ending yesterday), `-seed N`, `-scale X` (requests per active
day), `-adoption X` (share of people using Claude Code, default 0.7) and `-personal X` (share whose telemetry carries a
personal address, default 0.02). The receiver takes 35 days of history unless `TOWER_INGEST_MAX_AGE` is raised.

## Settings

All settings are environment variables. `serve` refuses to start on a combination that cannot work and lists every
problem at once.

| Variable | | |
|---|---|---|
| `TOWER_DATABASE_URL` | required | PostgreSQL 16, a role that owns the schema and may `SET ROLE tower_app` |
| `TOWER_BASE_URL` | required | how browsers reach the server, no path, for example `http://localhost:8080`. Sign-in links and the OIDC redirect are built from it, and cookies are marked `Secure` when it is https. |
| `TOWER_SECRET` | required | at least 32 characters; signs the single sign-on state cookie (`openssl rand -base64 32`) |
| `TOWER_ADDR` | `:8080` | listen address |
| `TOWER_OTLP_ADDR` | `:4318` | where the telemetry receiver listens; `off` turns it off |
| `TOWER_INGEST_MAX_AGE` | `840h` | how old a record's timestamp may be on arrival; raise it only to load history |
| `TOWER_ORG` | | the organization a sign-in is for when it names none. Optional while there is only one. |
| `TOWER_SMTP_ADDR` | one of these two | `host:port` of a mail server; plain SMTP, for a trusted relay |
| `TOWER_DEV_LOG_MAIL=1` | | write sign-in emails to the log instead. A link in a log is a credential: developer machines only. |
| `TOWER_MAIL_FROM` | `tower@localhost` | sender address |
| `TOWER_OIDC_ISSUER`, `TOWER_OIDC_CLIENT_ID`, `TOWER_OIDC_CLIENT_SECRET` | all or none | single sign-on |
| `TOWER_OIDC_DISCOVERY_URL` | | where the server fetches the provider's configuration if that is not the issuer's address (a container network) |

## Developing

```sh
make db-up      # PostgreSQL on port 55432 for the tests
make test       # tests; database tests skip, and say so, when TOWER_TEST_DATABASE_URL is unset (the Makefile sets it)
make check      # lint and tests with the race detector, as CI runs them
make cover      # coverage; CI fails under 85%
```

Each database test gets its own freshly migrated database and drops it afterwards, so tests do not share state and run
in parallel. The identity provider in tests is a small in-process one (`internal/testidp`) that enforces PKCE; the
compose stack and `make smoke` check the real Keycloak.

The database user in `TOWER_TEST_DATABASE_URL` must be allowed to create databases and roles.

## Real data that costs nothing

Nothing here needs a paid service. Real Claude Code on this machine can send its telemetry to the receiver: create a source
in the product and set the variables in [ingest.md](ingest.md#connect-claude-code). Mock vendor APIs that follow the
documented shape of the real ones arrive with the connectors (SPEC section 10).
