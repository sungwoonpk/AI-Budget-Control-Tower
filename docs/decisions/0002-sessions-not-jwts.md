# 0002: Opaque sessions in the database, not JWTs

Status: accepted, milestone 1.

## Context

After sign-in the browser needs something to present. The choice is a self-contained signed token (JWT) or a random
value that names a row.

## Decision

A random 256-bit value in an `HttpOnly`, `SameSite=Lax` cookie; the database stores its SHA-256 hash with the member,
the CSRF token, and the expiry.

## Why

- **Revocation is a column.** Signing out, deactivating a member, or an admin ending a session takes effect on the next
  request. A JWT lives until it expires unless a deny list is added, and then it is a session store anyway.
- **Roles are read on every request**, so a role change applies immediately and no stale permission rides in a token.
- **A database leak does not leak sessions**, because only hashes are stored. The secret is long and random, so a plain
  hash is enough; no slow password hash is needed.
- The cost is a database read per request. It is one indexed lookup in the same transaction scope that the request
  needs anyway.

## Consequences

Sessions end after 12 hours or 2 hours idle (`last_seen_at` is written at most once a minute). An API token for
programs, with its own scope, comes with the public API in milestone 9.
