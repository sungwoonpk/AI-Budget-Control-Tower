package ingest

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
)

// Window is how far from now a fact's timestamp may be. A sender with a wrong clock, or a hostile one, cannot spread
// records over years, which would create a partition for each.
type Window struct {
	MaxAge   time.Duration
	MaxAhead time.Duration
}

// DefaultWindow accepts a month of buffered telemetry from a laptop that was offline, and a day of clock drift.
var DefaultWindow = Window{MaxAge: 35 * 24 * time.Hour, MaxAhead: 24 * time.Hour}

// Accepted says what became of the facts of one export.
type Accepted struct {
	Stored      int // new in the inbox
	Duplicates  int // seen before: a retried export
	NotUsed     int // carry no measure the product keeps, or belong to the signal the organization does not count
	WrongTool   int // from another tool than the source's: usually a token pasted into the wrong agent's settings
	OutOfWindow int // timestamp too old or too far ahead
}

// Accept puts the facts that could become usage records into the inbox, once each. Calling it again with the same
// facts stores nothing: the key is (organization, source, record id).
func Accept(ctx context.Context, tx pgx.Tx, orgID string, src Source, facts []otlp.Fact, now time.Time, w Window) (Accepted, error) {
	var acc Accepted
	keep := make([]otlp.Fact, 0, len(facts))
	for _, f := range facts {
		switch {
		case f.Tool != src.ToolID:
			acc.WrongTool++
		case !Wanted(f, src.UsageSource):
			acc.NotUsed++
		case f.At.Before(now.Add(-w.MaxAge)) || f.At.After(now.Add(w.MaxAhead)):
			acc.OutOfWindow++
		default:
			keep = append(keep, f)
		}
	}
	if len(keep) == 0 {
		return acc, nil
	}
	raw, err := json.Marshal(keep)
	if err != nil {
		return acc, err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO inbox (org_id, source_id, record_id, fact)
		SELECT $1::uuid, $2::uuid, e ->> 'record_id', e FROM jsonb_array_elements($3::jsonb) AS e
		ON CONFLICT (org_id, source_id, record_id) DO NOTHING`, orgID, src.ID, raw)
	if err != nil {
		return acc, err
	}
	acc.Stored = int(tag.RowsAffected())
	acc.Duplicates = len(keep) - acc.Stored
	return acc, nil
}

// RecordDelivery notes that a source delivered something, or had something refused. A busy source is written at most
// every 30 seconds, so telemetry from many laptops does not turn into a write per request on one row.
func RecordDelivery(ctx context.Context, tx pgx.Tx, sourceID, problem string) error {
	if problem != "" {
		_, err := tx.Exec(ctx, `UPDATE sources SET last_problem_at = now(), last_problem = left($2, 500) WHERE id = $1::uuid`,
			sourceID, problem)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE sources SET last_received_at = now() WHERE id = $1::uuid
		AND (last_received_at IS NULL OR last_received_at < now() - interval '30 seconds')`, sourceID)
	return err
}

// PurgeInbox deletes processed inbox rows older than the given age. The inbox is what dedupes retries, so it keeps
// them for as long as a sender could plausibly retry; usage records carry their own uniqueness after that.
func PurgeInbox(ctx context.Context, tx pgx.Tx, olderThan time.Duration) (int64, error) {
	tag, err := tx.Exec(ctx, `DELETE FROM inbox WHERE processed_at IS NOT NULL AND processed_at < now() - $1::interval`,
		olderThan.String())
	return tag.RowsAffected(), err
}
