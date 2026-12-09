// Package db opens the PostgreSQL pool, applies migrations, and runs work inside an organization's row level
// security scope.
package db

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB is a connection pool. The connecting user owns the schema; application queries drop to the tower_app role.
type DB struct {
	pool *pgxpool.Pool
}

// Open connects and checks the connection.
func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("reach the database: %w", err)
	}
	return &DB{pool: pool}, nil
}

// Close releases the pool.
func (d *DB) Close() { d.pool.Close() }

// Pool exposes the pool for code that must run as the schema owner (migrations, tests).
func (d *DB) Pool() *pgxpool.Pool { return d.pool }

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsUUID reports whether s is a lower case canonical UUID.
func IsUUID(s string) bool { return uuidPattern.MatchString(s) }

// ErrBadOrg is returned when an organization id is not a UUID.
var ErrBadOrg = errors.New("db: organization id is not a UUID")

// InOrg runs fn in one transaction as the tower_app role with app.org_id set, so row level security shows fn only
// that organization's rows. The transaction commits when fn returns nil and rolls back otherwise.
func (d *DB) InOrg(ctx context.Context, orgID string, fn func(tx pgx.Tx) error) error {
	if !IsUUID(orgID) {
		return ErrBadOrg
	}
	return d.run(ctx, orgID, fn)
}

// Anon runs fn as tower_app with no organization set. Only tables without row level security (organizations and
// tools) can be read.
func (d *DB) Anon(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return d.run(ctx, "", fn)
}

func (d *DB) run(ctx context.Context, orgID string, fn func(tx pgx.Tx) error) (err error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// The original error matters more than a failed rollback of an already failed transaction.
			_ = tx.Rollback(ctx)
		}
	}()
	if _, err = tx.Exec(ctx, "SET LOCAL ROLE tower_app"); err != nil {
		return fmt.Errorf("switch to the application role: %w", err)
	}
	if orgID != "" {
		if _, err = tx.Exec(ctx, "SELECT set_config('app.org_id', $1, true)", orgID); err != nil {
			return err
		}
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
