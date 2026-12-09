# API

JSON over HTTP under `/api/v1`. Sign in first (see [architecture.md](architecture.md#sign-in)); the session cookie
authenticates every call.

- A request that changes something needs the header `X-CSRF-Token` with the value from `GET /api/v1/me`, and a body
  with `Content-Type: application/json`.
- Bodies are read strictly: an unknown field, a second JSON value or more than 1 MiB is a `400`.
- Errors look like `{"error": {"code": "forbidden", "message": "..."}}`. The message is safe to show. Database detail never
  appears in it.
- An id that is not a UUID, or something outside your scope, is `404`.

| Status | Meaning |
|---|---|
| 400 `bad_request` | malformed body or parameter |
| 401 `unauthenticated` | no session, or it ended |
| 403 `forbidden`, `csrf`, `bad_origin` | the role does not allow it, or the CSRF check failed |
| 404 `not_found` | does not exist or is outside your scope |
| 409 `conflict`, `last_owner` | duplicate, or it would remove the last owner |
| 415 | not `application/json` |
| 422 `invalid` | a value the data rules refuse (a loop in the tree, an unknown unit) |
| 429 `rate_limited` | too many sign-in attempts from this address |

## Sign-in (no session needed)

| | |
|---|---|
| `GET /signin` | the sign-in page |
| `POST /auth/email` | `{"email": "...", "org": "slug"}`; `org` is optional on a server with one organization. Always `202` for a well-formed address. |
| `GET /auth/email/confirm?token=` | a page with a button; uses nothing up |
| `POST /auth/email/verify` | form post from that page; sets the session and redirects |
| `GET /auth/oidc/start`, `GET /auth/oidc/callback` | single sign-on, when configured |
| `POST /auth/signout` | ends the session (`204`) |
| `GET /healthz`, `GET /readyz` | liveness, and liveness plus a database check |

## Endpoints

| Endpoint | Needs | Notes |
|---|---|---|
| `GET /api/v1/me` | a session | the member, organization, roles, permissions, CSRF token |
| `GET /api/v1/units` | a session | the whole tree, flat, with each unit's effective cost center |
| `POST /api/v1/units` | `units.write` in the parent's subtree | `{parent_id, name, kind?, cost_center?}` |
| `PATCH /api/v1/units/{id}` | `units.write` in the subtree | `{name?, parent_id?, cost_center?}`; `null` clears the cost center |
| `GET /api/v1/members` | `directory.read` | `?unit=&status=&limit=&offset=`; only members in scope; returns `{members, total}` |
| `POST /api/v1/members` | `directory.write` in the unit | `{email, name, unit_id, manager_id?, external_id?}` |
| `GET /api/v1/members/{id}` | self, or `directory.read` in scope | member, roles, and seats if you may see them; viewing another person is audited |
| `PATCH /api/v1/members/{id}` | `directory.write` in both units | `{name?, unit_id?, manager_id?, status?}`; `manager_id: null` clears |
| `POST /api/v1/members/{id}/roles` | `roles.write` | `{role, scope_unit_id?}`; only an owner grants `owner` |
| `DELETE /api/v1/members/{id}/roles/{grant}` | `roles.write` | `204`; the last owner cannot be removed |
| `POST /api/v1/members/{id}/seats` | `seats.write` in the unit | `{tool_id, monthly_cost_cents, started_on?}` |
| `POST /api/v1/seats/{id}/close` | `seats.write` in the unit | `{ended_on?}`; `204` |
| `GET /api/v1/tools` | `ingest.read` | every tool, whether this organization enabled it, and which signal counts (`events` or `metrics`) |
| `POST /api/v1/tools/{id}/enable` | `ingest.write` | `204` |
| `PUT /api/v1/tools/{id}/usage-source` | `ingest.write` | `{usage_source: "events" \| "metrics"}`; `204` |
| `GET /api/v1/sources` | `ingest.read` | token hint, last delivery, last problem; never the token |
| `POST /api/v1/sources` | `ingest.write` | `{tool_id, name}`; `201` with `{source, token}`. **The token is shown once.** |
| `POST /api/v1/sources/{id}/revoke` | `ingest.write` | `204`; what it delivered stays |
| `GET /api/v1/prices` | `ingest.read` | the newest price table, with `simulated` |
| `GET /api/v1/identities/unmatched` | `ingest.read` | identities no member matched, with records, tokens, cost and tools |
| `POST /api/v1/identities/map` | `ingest.write` | `{identity_key, member_id}`; the usage moves; `{records_moved}` |
| `POST /api/v1/identities/unmap` | `ingest.write` | `{identity_key}`; undoes a mapping made by an administrator |
| `POST /api/v1/identities/status` | `ingest.write` | `{identity_key, status: "open" \| "ignored"}` |
| `GET /api/v1/audit` | `audit.read`, organization-wide | `?limit=&before=` (a sequence number); newest first |
| `GET /api/v1/audit/verify` | `audit.read`, organization-wide | `{intact, first_broken_seq}` |

Finance can read (`ingest.read`) but not change; managers and members cannot see how telemetry is collected.

## Telemetry receiver

A separate listener, `TOWER_OTLP_ADDR` (default `:4318`). OTLP over HTTP, as the OpenTelemetry protocol specifies.

| | |
|---|---|
| `POST /v1/logs`, `POST /v1/metrics` | `Authorization: Bearer <source token>`; `application/x-protobuf` or `application/json`; optional `Content-Encoding: gzip`; at most 16 MiB |
| `GET /healthz` | liveness |

| Answer | Meaning |
|---|---|
| 200, empty body | everything taken (or already had) |
| 200 with `partialSuccess` | some records refused, with the reason; the sender must not retry those |
| 401 | unknown or revoked token |
| 413 / 415 / 400 | too large / wrong content type / not a valid export |
| 429, 503 | slow down / try again; both carry `Retry-After` |

An OpenAPI description, kept true by a test, arrives with the public API in milestone 9.
