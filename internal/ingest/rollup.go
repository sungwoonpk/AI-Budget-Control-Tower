package ingest

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Hour is the UTC hour a time falls in.
func Hour(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }

const measureSums = `
	count(*)::int, sum(input_tokens), sum(output_tokens), sum(cache_read_tokens), sum(cache_write_tokens),
	sum(reasoning_tokens), sum(requests)::int, sum(errors)::int, sum(retries_exhausted)::int, sum(sessions)::int,
	sum(lines_added), sum(lines_removed), sum(commits)::int, sum(pull_requests)::int, sum(edits_accepted)::int,
	sum(edits_rejected)::int, sum(active_ms), COALESCE(sum(cost_micros), 0)::bigint,
	count(*) FILTER (WHERE unpriced)::int`

const dailySums = `
	sum(records)::int, sum(input_tokens), sum(output_tokens), sum(cache_read_tokens), sum(cache_write_tokens),
	sum(reasoning_tokens), sum(requests)::int, sum(errors)::int, sum(retries_exhausted)::int, sum(sessions)::int,
	sum(lines_added), sum(lines_removed), sum(commits)::int, sum(pull_requests)::int, sum(edits_accepted)::int,
	sum(edits_rejected)::int, sum(active_ms), sum(cost_micros)::bigint, sum(unpriced_records)::int`

// Recompute rebuilds the hourly rows for the given hours from the usage records, then the daily rows of the days
// those hours belong to. It is idempotent and never adds to what is there, so running it twice, or after a record
// moved to another member, leaves the same numbers. Callers hold the organization's processing lock.
func Recompute(ctx context.Context, tx pgx.Tx, orgID string, hours []time.Time) error {
	if len(hours) == 0 {
		return nil
	}
	hs := make([]time.Time, 0, len(hours))
	for _, h := range hours {
		h = Hour(h)
		if !slices.ContainsFunc(hs, h.Equal) {
			hs = append(hs, h)
		}
	}
	slices.SortFunc(hs, func(a, b time.Time) int { return a.Compare(b) })
	lo, hi := hs[0], hs[len(hs)-1].Add(time.Hour)

	if _, err := tx.Exec(ctx, `DELETE FROM usage_hourly WHERE org_id = $1::uuid AND bucket = ANY($2)`, orgID, hs); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_hourly (org_id, bucket, tool_id, model, member_id, records, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, reasoning_tokens, requests, errors, retries_exhausted, sessions,
			lines_added, lines_removed, commits, pull_requests, edits_accepted, edits_rejected, active_ms, cost_micros,
			unpriced_records)
		SELECT org_id, date_trunc('hour', occurred_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC', tool_id, model, member_id,`+measureSums+`
		FROM usage_records
		WHERE org_id = $1::uuid AND occurred_at >= $3 AND occurred_at < $4
		  AND date_trunc('hour', occurred_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' = ANY($2)
		GROUP BY 1, 2, 3, 4, 5`, orgID, hs, lo, hi); err != nil {
		return err
	}

	var days []time.Time
	for _, h := range hs {
		d := time.Date(h.Year(), h.Month(), h.Day(), 0, 0, 0, 0, time.UTC)
		if !slices.ContainsFunc(days, d.Equal) {
			days = append(days, d)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM usage_daily WHERE org_id = $1::uuid AND day = ANY($2::date[])`, orgID, days); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO usage_daily (org_id, day, tool_id, model, member_id, records, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, reasoning_tokens, requests, errors, retries_exhausted, sessions,
			lines_added, lines_removed, commits, pull_requests, edits_accepted, edits_rejected, active_ms, cost_micros,
			unpriced_records)
		SELECT org_id, (bucket AT TIME ZONE 'UTC')::date, tool_id, model, member_id,`+dailySums+`
		FROM usage_hourly
		WHERE org_id = $1::uuid AND (bucket AT TIME ZONE 'UTC')::date = ANY($2::date[])
		GROUP BY 1, 2, 3, 4, 5`, orgID, days)
	return err
}
