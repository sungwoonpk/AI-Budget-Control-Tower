# 0004: The audit hash chain is computed in SQL

Status: accepted, milestone 1.

## Context

The audit log must be append-only and must show tampering (SPEC section 6.11). A hash chain gives the second property.
The question is where the hashing happens.

## Decision

`audit_append()`, a PL/pgSQL function, takes a per-organization advisory lock, reads the previous entry's hash, and
inserts the new entry with its hash computed by `audit_hash()`. `audit_verify()` recomputes the chain from the stored
rows. A trigger refuses `UPDATE`, `DELETE` and `TRUNCATE`.

## Why

- The hash covers the values as the database stores them (`jsonb` text, the microsecond timestamp), so the writer and
  the verifier cannot disagree about serialization. Hashing in Go and storing `jsonb` would need a canonical form that
  survives a round trip through the database.
- The advisory lock keeps one writer per organization at a time, so the chain stays linear without a global lock.
- Writing the entry inside the caller's transaction means a change and its record commit or roll back together.

## Limits

A trigger can be disabled by a superuser, and a chain held only in the same database can be rewritten end to end by
someone who controls it. The tests show that a changed or removed entry breaks the chain at the right place; they do
not claim more. Publishing the latest hash outside the database (a signed file, a transparency log) is planned in
milestone 10.

The lock makes writes to one organization's log serial. Audit writes are rare next to usage records, which do not go
through this log.
