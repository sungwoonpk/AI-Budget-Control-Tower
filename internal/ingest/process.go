package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/otlp"
)

// Outcomes recorded on an inbox row.
const (
	OutcomeRecorded = "recorded"
	OutcomeSkipped  = "skipped" // the fact carries nothing the product keeps (the organization changed its usage source)
	OutcomeRefused  = "refused" // the timestamp is outside what partitions are made for
)

// InboxRetention is how long processed inbox rows are kept to dedupe retries.
const InboxRetention = 7 * 24 * time.Hour

// Processor turns inbox rows into usage records and keeps the rollups current. Several processors can run at once:
// each organization is worked on by one at a time, under an advisory lock.
type Processor struct {
	DB    *db.DB
	Batch int // inbox rows per transaction; 1000 by default
	Now   func() time.Time
	Log   *slog.Logger
}

func (p *Processor) batch() int {
	if p.Batch > 0 {
		return p.Batch
	}
	return 1000
}

func (p *Processor) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// RunOnce works through every organization's pending facts and returns how many it handled.
func (p *Processor) RunOnce(ctx context.Context) (int, error) {
	var orgs []string
	err := p.DB.Anon(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM organizations ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			orgs = append(orgs, id)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	total := 0
	for _, id := range orgs {
		n, err := p.ProcessOrg(ctx, id)
		total += n
		if err != nil {
			return total, fmt.Errorf("organization %s: %w", id, err)
		}
	}
	return total, nil
}

// Run processes until the context ends, looking again after each interval. A failing organization is logged and does
// not stop the others on the next round.
func (p *Processor) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	lastPurge := time.Time{}
	for {
		if _, err := p.RunOnce(ctx); err != nil && ctx.Err() == nil && p.Log != nil {
			p.Log.Error("ingest processor", "error", err)
		}
		if p.now().Sub(lastPurge) > time.Hour {
			lastPurge = p.now()
			if err := p.purge(ctx); err != nil && ctx.Err() == nil && p.Log != nil {
				p.Log.Error("ingest inbox purge", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (p *Processor) purge(ctx context.Context) error {
	var orgs []string
	if err := p.DB.Anon(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM organizations`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			orgs = append(orgs, id)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	for _, id := range orgs {
		if err := p.DB.InOrg(ctx, id, func(tx pgx.Tx) error {
			_, err := PurgeInbox(ctx, tx, InboxRetention)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// ProcessOrg handles one organization's pending facts, batch after batch, and resolves queued identities that a
// member now matches. It returns the number of inbox rows handled.
func (p *Processor) ProcessOrg(ctx context.Context, orgID string) (int, error) {
	total := 0
	for {
		n := 0
		err := p.DB.InOrg(ctx, orgID, func(tx pgx.Tx) error {
			var err error
			n, err = p.processBatch(ctx, tx, orgID)
			return err
		})
		total += n
		if err != nil || n < p.batch() {
			return total, err
		}
	}
}

type pending struct {
	id       int64
	sourceID string
	tool     string
	usage    string
	fact     []byte
}

func (p *Processor) processBatch(ctx context.Context, tx pgx.Tx, orgID string) (int, error) {
	var got bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('ingest:' || $1, 0))`, orgID).Scan(&got); err != nil {
		return 0, err
	}
	if !got {
		return 0, nil // another processor has this organization
	}
	if _, err := Reconcile(ctx, tx, orgID); err != nil {
		return 0, err
	}

	rows, err := tx.Query(ctx, `
		SELECT i.id, i.source_id::text, s.tool_id, ot.usage_source, i.fact
		FROM inbox i
		JOIN sources s ON s.org_id = i.org_id AND s.id = i.source_id
		JOIN org_tools ot ON ot.org_id = s.org_id AND ot.tool_id = s.tool_id
		WHERE i.processed_at IS NULL
		ORDER BY i.id LIMIT $1
		FOR UPDATE OF i SKIP LOCKED`, p.batch())
	if err != nil {
		return 0, err
	}
	var work []pending
	for rows.Next() {
		var w pending
		if err := rows.Scan(&w.id, &w.sourceID, &w.tool, &w.usage, &w.fact); err != nil {
			rows.Close()
			return 0, err
		}
		work = append(work, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(work) == 0 {
		return 0, nil
	}

	book, err := LoadPrices(ctx, tx)
	if err != nil {
		return 0, err
	}
	res := newResolver(tx)
	partitions := map[string]bool{}
	hours := map[time.Time]bool{}
	type span struct{ first, last time.Time }
	unmatched := map[string]*span{}
	now := p.now()

	ids := make([]int64, 0, len(work))
	outcomes := make([]string, 0, len(work))
	inserts := &pgx.Batch{}

	for _, w := range work {
		ids = append(ids, w.id)
		var f otlp.Fact
		if err := json.Unmarshal(w.fact, &f); err != nil {
			outcomes = append(outcomes, OutcomeSkipped)
			continue
		}
		f.Tool = w.tool
		rec, ok := Normalize(f, w.usage)
		if !ok {
			outcomes = append(outcomes, OutcomeSkipped)
			continue
		}
		if rec.At.Before(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) || rec.At.After(now.Add(30*24*time.Hour)) {
			outcomes = append(outcomes, OutcomeRefused)
			continue
		}
		month := rec.At.UTC().Format("2006-01")
		if !partitions[month] {
			if _, err := tx.Exec(ctx, `SELECT ensure_usage_partition($1)`, rec.At); err != nil {
				return 0, err
			}
			partitions[month] = true
		}

		memberID, err := res.resolve(ctx, rec)
		if err != nil {
			return 0, err
		}
		key := KeyOf(rec)
		if memberID == "" {
			s := unmatched[key]
			if s == nil {
				unmatched[key] = &span{rec.At, rec.At}
			} else {
				if rec.At.Before(s.first) {
					s.first = rec.At
				}
				if rec.At.After(s.last) {
					s.last = rec.At
				}
			}
		} else if err := res.learnAccount(ctx, rec, memberID); err != nil {
			return 0, err
		}

		var cost *int64
		var basis *string
		var version *int
		unpriced := false
		switch {
		case rec.CostMicros != nil:
			cost = rec.CostMicros
		case rec.Priceable:
			if c, ok := book.Cost(rec); ok {
				cost = &c
				v := book.Version
				version = &v
			} else {
				unpriced = rec.Tokens() > 0
			}
		}
		if cost != nil {
			b := "estimated"
			basis = &b
		}

		inserts.Queue(`
			INSERT INTO usage_records (org_id, occurred_at, source_id, record_id, tool_id, member_id, identity_key, model,
				raw_model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, requests,
				errors, retries_exhausted, sessions, lines_added, lines_removed, commits, pull_requests, edits_accepted,
				edits_rejected, active_ms, cost_micros, cost_basis, price_version, unpriced, session_hash)
			VALUES (current_org(), $1, $2::uuid, $3, $4, NULLIF($5, '')::uuid, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15,
				$16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, NULLIF($29, ''))
			ON CONFLICT DO NOTHING`,
			rec.At, w.sourceID, rec.ID, rec.Tool, memberID, key, rec.Model, rec.RawModel, rec.Input, rec.Output, rec.CacheRead,
			rec.CacheWrite, rec.Reasoning, rec.Requests, rec.Errors, rec.RetriesExhausted, rec.Sessions, rec.LinesAdded,
			rec.LinesRemoved, rec.Commits, rec.PullRequests, rec.EditsAccepted, rec.EditsRejected, rec.ActiveMillis, cost, basis,
			version, unpriced, rec.SessionHash)
		hours[Hour(rec.At)] = true
		outcomes = append(outcomes, OutcomeRecorded)
	}

	if inserts.Len() > 0 {
		br := tx.SendBatch(ctx, inserts)
		for i := 0; i < inserts.Len(); i++ {
			if _, err := br.Exec(); err != nil {
				_ = br.Close()
				return 0, err
			}
		}
		if err := br.Close(); err != nil {
			return 0, err
		}
	}
	for key, s := range unmatched {
		if _, err := tx.Exec(ctx, `
			INSERT INTO unmatched_identities (org_id, identity_key, first_seen, last_seen)
			VALUES (current_org(), $1, $2, $3)
			ON CONFLICT (org_id, identity_key) DO UPDATE
			SET first_seen = LEAST(unmatched_identities.first_seen, EXCLUDED.first_seen),
			    last_seen = GREATEST(unmatched_identities.last_seen, EXCLUDED.last_seen)`, key, s.first, s.last); err != nil {
			return 0, err
		}
	}
	hs := make([]time.Time, 0, len(hours))
	for h := range hours {
		hs = append(hs, h)
	}
	if err := Recompute(ctx, tx, orgID, hs); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE inbox SET processed_at = now(), outcome = o.outcome
		FROM unnest($1::bigint[], $2::text[]) AS o(id, outcome) WHERE inbox.id = o.id`, ids, outcomes); err != nil {
		return 0, err
	}
	return len(work), nil
}
