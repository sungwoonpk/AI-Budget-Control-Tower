# Decisions

Short records of choices that are not obvious from the code, with what was weighed. A new decision gets the next
number; an old one is never rewritten, only superseded by a new one that says so.

| # | Decision |
|---|---|
| [0001](0001-row-level-security-with-set-role.md) | Tenancy through row level security, entered with `SET LOCAL ROLE` |
| [0002](0002-sessions-not-jwts.md) | Opaque sessions in the database, not JWTs |
| [0003](0003-email-link-confirm-page.md) | The sign-in link opens a button, it does not sign in |
| [0004](0004-audit-chain-in-sql.md) | The audit hash chain is computed in SQL |
| [0005](0005-tests-against-real-postgres.md) | Database tests run against a real PostgreSQL |
| [0006](0006-inbox-then-processor-rebuildable-rollups.md) | Receive into an inbox, process in batches, rebuild rollups |
| [0007](0007-privacy-allow-list.md) | Privacy by allow-list, in one place |
| [0008](0008-events-or-metrics-never-both.md) | Events or metrics for tokens and cost, never both |
