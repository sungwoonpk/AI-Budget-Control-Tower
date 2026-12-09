# 0005: Database tests run against a real PostgreSQL

Status: accepted, milestone 1.

## Decision

Tests that touch the database run against a real PostgreSQL named by `TOWER_TEST_DATABASE_URL`. Each test creates its own
database, migrates it, and drops it. Without the variable they skip and say why. CI provides a PostgreSQL service and
fails if the key tests were skipped.

## Why

The behavior worth testing here is the database's: row level security, the audit trigger, composite foreign keys, the
cycle trigger, unique indexes, advisory locks. A fake would only repeat what the code believes about them. A real
server is a few hundred milliseconds per test with a database each, and tests stay independent and parallel.

## Consequences

Roles belong to the whole server, not one database, so creating `tower_app` from tests that run in parallel could race.
The helper serializes database creation and migration with an advisory lock on the admin database.

A developer without Docker cannot run these tests locally, and the skip message says so. CI does not skip.
