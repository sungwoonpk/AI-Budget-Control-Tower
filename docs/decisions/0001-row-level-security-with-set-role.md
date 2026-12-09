# 0001: Tenancy through row level security, entered with `SET LOCAL ROLE`

Status: accepted, milestone 1.

## Context

The data model is multi-organization from day one (SPEC section 4). A forgotten `WHERE org_id = ...` in one query is
the classic way such systems leak data, and it is easy to write and hard to see in review.

## Decision

Every tenant table has a row level security policy on `org_id = current_org()`, and the application reaches the
database only through `db.InOrg`, which opens a transaction, switches to the role `tower_app`, and sets `app.org_id`
for that transaction only.

The switch is `SET LOCAL ROLE` rather than connecting as `tower_app`, because the connecting user must own the schema
to run migrations, and a table owner or superuser is not bound by policies. Dropping to `tower_app` for each unit of
work gives one pool, one set of credentials, and policies that bind.

## Weighed

- **Filtering in every query only.** Simple, and one mistake from a leak. Kept as habit, no longer the only defense.
- **A schema or database per organization.** Strong isolation, but migrations and connection pools multiply, and
  cross-organization operations (the sign-in lookup, the simulator) get awkward. Revisit if an organization ever needs
  its own database.
- **Connecting as `tower_app` directly.** Needs a second connection string for migrations and gives two pools.

## Consequences

- Sign-in tokens carry the organization id (`<org id>.<secret>`) so the server can enter the right scope before looking
  them up.
- `organizations` and `tools` have no policy and are read-only to the application.
- Each organization-scoped call costs one extra statement (`SET LOCAL ROLE`) and one `set_config`. The performance work
  in milestone 10 measures it.
- The migration grants `tower_app` to the connecting user, so that user needs the right to do that.
