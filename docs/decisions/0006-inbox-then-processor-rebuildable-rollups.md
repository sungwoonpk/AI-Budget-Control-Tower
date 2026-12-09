# 0006: Receive into an inbox, process in batches, rebuild rollups

Status: accepted, milestone 2.

## Decision

- The receiver writes each fact once into an inbox and answers. A processor, in the same program, turns inbox rows into
  usage records in batches, one organization at a time under an advisory lock.
- Hourly and daily rollups are never incremented. For the hours a batch touched, they are deleted and rebuilt from the
  usage records; days are rebuilt from the hours.
- Usage records are partitioned by month. The application role may insert them and change only `member_id`.

## Why

- Exports arrive from hundreds of machines every few seconds; resolving identities and rebuilding rollups per request
  would put the slowest work on the sender's wait. One insert per fact keeps the receiver fast and its failure
  modes small.
- A late record, a record that moves to another member, a changed price: each makes an incremental counter wrong in a
  way nobody can see. Rebuilding from the records makes the rollup a function of the records, so it cannot drift, and a
  test can say "rollup equals the sum of records" and mean it.
- The inbox is also the dedupe point for retried exports.

## Consequences

- Usage appears a few seconds after the export, not at once.
- A second guard on `usage_records` keeps a retry that outlives the inbox's 7 days from counting twice.
- Rebuilding an hour costs a scan of that hour's records for one organization. That is cheap at the sizes we simulate;
  if it stops being cheap, rollups move to incremental updates with periodic rebuilds as the check.
- Partitions are created on demand by a database function with a range check, so a bad timestamp cannot make one
  for the year 9999.
