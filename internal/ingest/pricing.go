package ingest

import (
	"context"
	"math/big"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Price is what one model costs per million tokens, in millionths of the currency unit.
type Price struct {
	Input, Output, CacheRead, CacheWrite int64
}

// PriceBook is one version of the price table. Prices here are the product's own table, not the vendors'; the seeded
// version is marked simulated, and every record priced from it says which version it used.
type PriceBook struct {
	Version   int
	Label     string
	Simulated bool
	prices    map[string]Price
}

// LoadPrices reads the newest version of the price table.
func LoadPrices(ctx context.Context, tx pgx.Tx) (*PriceBook, error) {
	b := &PriceBook{prices: map[string]Price{}}
	err := tx.QueryRow(ctx, `SELECT version, label, simulated FROM price_versions ORDER BY version DESC LIMIT 1`).
		Scan(&b.Version, &b.Label, &b.Simulated)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT model, input_micros_per_mtok, output_micros_per_mtok, cache_read_micros_per_mtok,
		cache_write_micros_per_mtok FROM prices WHERE version = $1`, b.Version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var p Price
		if err := rows.Scan(&model, &p.Input, &p.Output, &p.CacheRead, &p.CacheWrite); err != nil {
			return nil, err
		}
		b.prices[model] = p
	}
	return b, rows.Err()
}

// NewPriceBook builds a price book in memory, for tests and for tools that do not read the database.
func NewPriceBook(version int, prices map[string]Price) *PriceBook {
	return &PriceBook{Version: version, prices: prices}
}

// Cost prices a record's tokens. ok is false when the model has no price. Reasoning tokens are priced as output, and
// the result is rounded to the nearest millionth. The sum is done with big integers: a month of tokens times a price
// per million can pass 64 bits.
func (b *PriceBook) Cost(r Record) (micros int64, ok bool) {
	p, ok := b.prices[r.Model]
	if !ok {
		return 0, false
	}
	sum := new(big.Int)
	for _, t := range [][2]int64{{r.Input, p.Input}, {r.Output + r.Reasoning, p.Output}, {r.CacheRead, p.CacheRead}, {r.CacheWrite, p.CacheWrite}} {
		sum.Add(sum, new(big.Int).Mul(big.NewInt(t[0]), big.NewInt(t[1])))
	}
	// Round half up: (sum + 500000) / 1000000.
	sum.Add(sum, big.NewInt(500_000))
	sum.Div(sum, big.NewInt(1_000_000))
	if !sum.IsInt64() {
		return 0, false
	}
	return sum.Int64(), true
}

// PriceEntry is one model's price in a listing.
type PriceEntry struct {
	Model              string `json:"model"`
	InputMicrosPerMtok int64  `json:"input_micros_per_mtok"`
	OutputMicros       int64  `json:"output_micros_per_mtok"`
	CacheReadMicros    int64  `json:"cache_read_micros_per_mtok"`
	CacheWriteMicros   int64  `json:"cache_write_micros_per_mtok"`
}

// Entries lists the prices by model name.
func (b *PriceBook) Entries() []PriceEntry {
	out := make([]PriceEntry, 0, len(b.prices))
	for m, p := range b.prices {
		out = append(out, PriceEntry{m, p.Input, p.Output, p.CacheRead, p.CacheWrite})
	}
	slices.SortFunc(out, func(a, b PriceEntry) int { return strings.Compare(a.Model, b.Model) })
	return out
}

// Models lists the models that have a price.
func (b *PriceBook) Models() []string {
	out := make([]string, 0, len(b.prices))
	for m := range b.prices {
		out = append(out, m)
	}
	return out
}
