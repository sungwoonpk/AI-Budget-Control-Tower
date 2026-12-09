# Architecture

What exists after milestone 2, and why it is shaped this way. The product-wide design is in [SPEC.md](../SPEC.md).

```
browser ──► server (Go, :8080) ───┐
            sign-in pages, JSON API │
            sessions, CSRF, roles   ├──► PostgreSQL
                                    │    row level security, audit trigger,
agents ───► receiver (:4318) ───────┤    partitioned usage records
            OTLP over HTTP          │
                                    │
            processor (in the same  │
            process) ───────────────┘
            ├──► mail (SMTP, a mail catcher locally)
            └──► identity provider (OpenID Connect, Keycloak locally)
```

One binary, `tower`, with six commands: `serve`, `migrate`, `seed`, `simulate`, `audit-verify`, `version`. `serve` runs the
web server, the telemetry receiver and the processor.

| Package | Does |
|---|---|
| `internal/otlp` | decodes OTLP, applies the privacy allow-list, maps Claude Code and Gemini CLI to facts |
| `internal/receiver` | the HTTP endpoints agents send to: auth, limits, partial success |
| `internal/ingest` | inbox, normalizer, identity resolution, pricing, rollups, the processor |
| `internal/server` | sign-in pages and the JSON API |
| `internal/org`, `internal/auth`, `internal/audit` | the company, who may do what, the tamper-evident log |
| `internal/sim` | the simulated company and its telemetry |

## Tenancy

Every table that holds a company's data has an `org_id` column and a row level security policy:

```sql
CREATE POLICY org_isolation ON members
    USING (org_id = current_org()) WITH CHECK (org_id = current_org());
```

`current_org()` reads the session setting `app.org_id`. The application never queries on a bare connection. It calls
`db.InOrg(ctx, orgID, fn)`, which opens a transaction, runs `SET LOCAL ROLE tower_app`, sets `app.org_id`, and runs
`fn`. `tower_app` is a role without superuser rights and without the right to alter tables or policies, so a query
that forgets a `WHERE org_id = ...` still sees one organization, and a statement that tries to write another
organization's rows is refused.

Foreign keys that cross tables are composite, `(org_id, id)`, so a row cannot point at another organization's row even
by mistake.

Only `organizations` and `tools` have no policy: the application can read them (to find an organization by its slug
before anyone has signed in) and cannot write them.

Tests that prove it: `TestRowLevelSecurityKeepsOrganizationsApart`, `TestTheApplicationRoleCannotTouchTheSchemaOrOtherRoles`.

## The company

- **Org units** form one tree per organization: company, departments, teams. A database trigger refuses a move under
  the unit's own descendant; a unique index allows one root; sibling names are unique. A cost center set on a unit is
  inherited by everything below it unless a child sets its own.
- **Members** are identified by lower-case work email. A member has one primary unit, an optional manager, and a
  status. Deactivating a member ends their sessions in the same transaction.
- **Role grants** give a role, optionally scoped to the subtree under one unit. A manager always has a scope; an
  owner never has one.
- **Seats** are fixed monthly licenses of a tool, with a price and dates. A member holds at most one open seat per
  tool, and only of a tool the organization has switched on.

## Who may do what

The whole policy is one table in `internal/auth/perms.go`.

| Permission | owner | admin | manager | finance | member |
|---|---|---|---|---|---|
| read the unit tree | yes | yes | yes | yes | yes |
| change units | yes | yes | | | |
| list and read members in scope | yes | yes | yes | | self |
| add and change members | yes | yes | | | |
| read seats in scope | yes | yes | yes | | self |
| open and close seats | yes | yes | | | |
| grant and revoke roles | yes | yes | | | |
| read the audit log | yes | yes | | | |

A role carries a scope. A manager of Platform sees Platform and what is below it. An admin scoped to Platform can
administer Platform only: they cannot add someone to another team, hand out a company-wide role, or read the audit log
of the whole organization.

Two rules sit on top of the table:

- Only an owner can grant or revoke `owner`. Without this an admin could make themselves an owner.
- The last active owner cannot be removed or deactivated. The check runs under an advisory lock so two simultaneous
  requests cannot both pass it.

Something outside a person's scope answers 404, the same as something that does not exist, so a response does not
reveal what is there. Opening someone else's member page adds a `member.view` entry to the audit log; opening your
own does not.

## Sign-in

**Email link.** `POST /auth/email` always answers 202 and does its work in the background, so neither the answer nor its
timing says whether an address belongs to a member. A member can have five links an hour. The link opens a page with a
button, not a session: mail scanners and link previews fetch links, and a link that signed in on `GET` would be used up
before the person clicked it. The button posts the token together with a value that the page also put in a cookie, which
stops another site from pushing a stranger's link into your browser.

**Single sign-on.** `GET /auth/oidc/start` redirects to the provider with PKCE (S256), a state and a nonce, kept in a
short-lived cookie signed with the server secret. The callback checks the state, exchanges the code, verifies the ID
token (signature, issuer, audience, expiry, nonce) and requires `email_verified`. The email must belong to an active
member: there is no auto-provisioning, because the directory is the source of truth.

**Sessions.** A session is an opaque random value in an `HttpOnly`, `SameSite=Lax` cookie (`Secure` over https). The
database stores only its hash. It lasts 12 hours at most and ends after 2 hours without use. State-changing requests
need the session's CSRF token in `X-CSRF-Token` and, when the browser sends an `Origin`, the right origin.

A token a person holds is `<organization id>.<secret>`, so the server knows which organization's rows to open before it
can look the token up.

## The audit log

`audit_append()` writes an entry in the same transaction as the change it describes: both commit or both roll back. Each
entry stores the hash of the one before it and its own hash over every field.

```
hash(n) = sha256( hash(n-1) | org | seq | time | actor | action | target | before | after )
```

The application role can insert and read; a trigger refuses `UPDATE`, `DELETE` and `TRUNCATE` for everyone. A superuser
can switch a trigger off, so the chain is the real defense: change or remove an entry and every hash after it stops
matching. `audit_verify()` walks the chain and returns the first sequence number that does not match. The tests change
and delete entries behind the trigger's back and check that the break is found at the right place.

The hash is computed in SQL, over the stored values, so the application and the verifier cannot disagree about how to
serialize an entry. A hash held only in the same database cannot protect against someone who can rewrite the whole
table; anchoring the latest hash outside the database is on the milestone 10 list.

## Ingest

Telemetry is a separate listener (`TOWER_OTLP_ADDR`) because it has a different caller and different rules: a bearer
token per source instead of a session cookie, no CSRF, and bodies up to 16 MiB. The details, the data model and every
failure behavior are in [ingest.md](ingest.md). The choices that are not obvious:

- **The privacy rule is one allow-list in one file**, applied before anything is stored ([0007](decisions/0007-privacy-allow-list.md)).
- **Receive and process are separate steps** and rollups are rebuilt, never incremented ([0006](decisions/0006-inbox-then-processor-rebuildable-rollups.md)).
- **One signal counts for tokens and cost**, events by default, so nothing is counted twice ([0008](decisions/0008-events-or-metrics-never-both.md)).

## The simulator

`internal/sim` generates a company from a seed: a tree of 4 departments and 12 teams, people with roles (one owner, two
finance, two admins, a head per department, a lead per team), managers before their reports, a few leavers, and seats of
the tools that are priced per seat. The same seed always gives the same company, which is what lets tests, screenshots
and demos agree. Seat prices are simulation settings, not claims about any vendor's price list.

`sim.Load` writes it through the same store functions the API uses, so the simulated company also exercises the audit log.

`sim.GenerateUsage` adds the telemetry: for each person who uses Claude Code, real OTLP exports (events and metrics) with a
weekday rhythm, quiet holidays, a heavy-tailed spread between people, lighter first weeks, nothing after a leaver's last
day, and a few people whose telemetry carries a personal address so the unmatched queue has something in it. Each
person's behavior comes from the seed and their own key, so adding a person changes no one else. `tower simulate`
sends it to a running receiver the way a fleet of laptops would; `make simulate` does so in the compose stack.
