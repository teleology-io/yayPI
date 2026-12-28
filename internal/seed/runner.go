// Package seed applies seed data to the database idempotently.
package seed

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/rs/zerolog/log"
	"github.com/teleology-io/yayPI/internal/config"
	"github.com/teleology-io/yayPI/internal/db"
	"github.com/teleology-io/yayPI/internal/schema"
)

// Options controls how seed rows are applied.
type Options struct {
	// Upsert updates rows whose key_field value already exists (every column the seed row
	// lists, except the key) instead of skipping them. Columns the row doesn't list are left
	// as they are. updated_at is set to now on entities with timestamps.
	Upsert bool
	// DryRun applies every row inside the run's transactions, logs the counts, then rolls
	// everything back so the database is left unchanged.
	DryRun bool
}

// execer is the subset of *sql.DB / *sql.Tx the runner needs.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

// txSet holds one open transaction per database touched by a run, opened lazily.
type txSet struct {
	order []*db.DB
	txs   map[*db.DB]*sql.Tx
}

func (s *txSet) get(ctx context.Context, dbc *db.DB) (*sql.Tx, error) {
	if tx, ok := s.txs[dbc]; ok {
		return tx, nil
	}
	tx, err := dbc.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("beginning transaction: %w", err)
	}
	s.txs[dbc] = tx
	s.order = append(s.order, dbc)
	return tx, nil
}

func (s *txSet) rollback() {
	for _, d := range s.order {
		_ = s.txs[d].Rollback()
	}
}

// commit commits each database's transaction in the order they were opened. Each database
// is atomic on its own; if a later commit fails, databases committed before it stay
// committed and the rest are rolled back.
func (s *txSet) commit() error {
	for i, d := range s.order {
		if err := s.txs[d].Commit(); err != nil {
			for _, rest := range s.order[i+1:] {
				_ = s.txs[rest].Rollback()
			}
			return fmt.Errorf("committing seed transaction: %w", err)
		}
	}
	return nil
}

// Run applies seed rows for all SeedDef entries. By default a row is only inserted if no
// existing row matches its key_field value, so it is safe to run repeatedly; with
// Options.Upsert, matching rows are updated instead.
//
// The whole run is one transaction per database: if any row fails, nothing is written.
// With Options.DryRun the transactions are rolled back after the counts are logged.
func Run(ctx context.Context, seeds []config.SeedDef, reg *schema.Registry, dbMgr *db.Manager, opts Options) error {
	txs := &txSet{txs: map[*db.DB]*sql.Tx{}}
	for _, sd := range seeds {
		if err := applySeed(ctx, sd, reg, dbMgr, txs, opts); err != nil {
			txs.rollback()
			log.Error().Str("entity", sd.Entity).Msg("seed failed; all changes rolled back")
			return fmt.Errorf("seed %q: %w", sd.Entity, err)
		}
	}
	if opts.DryRun {
		txs.rollback()
		log.Info().Msg("dry run: all seed changes rolled back")
		return nil
	}
	return txs.commit()
}

func applySeed(ctx context.Context, sd config.SeedDef, reg *schema.Registry, dbMgr *db.Manager, txs *txSet, opts Options) error {
	entity, ok := reg.GetEntity(sd.Entity)
	if !ok {
		return fmt.Errorf("entity %q not found in registry", sd.Entity)
	}
	if sd.KeyField == "" {
		return fmt.Errorf("key_field is required")
	}

	dbc, err := dbMgr.ForEntity(sd.Entity)
	if err != nil {
		return fmt.Errorf("getting database connection: %w", err)
	}
	tx, err := txs.get(ctx, dbc)
	if err != nil {
		return err
	}

	table := dbc.Dialect.QuoteIdent(entity.Table)
	keyCol := dbc.Dialect.QuoteIdent(toSnakeCase(sd.KeyField))
	inserted, updated, skipped := 0, 0, 0

	for _, row := range sd.Data {
		if err := prepareUserRow(entity, row); err != nil {
			return err
		}
		keyVal, ok := row[sd.KeyField]
		if !ok {
			return fmt.Errorf("row missing key_field %q", sd.KeyField)
		}

		exists, err := rowExists(ctx, tx, dbc, table, keyCol, keyVal)
		if err != nil {
			return fmt.Errorf("checking existence: %w", err)
		}
		if exists {
			if !opts.Upsert {
				skipped++
				continue
			}
			if err := updateRow(ctx, tx, dbc, table, keyCol, sd.KeyField, keyVal, row, entity.Timestamps); err != nil {
				return fmt.Errorf("updating row %s=%v: %w", sd.KeyField, keyVal, err)
			}
			updated++
			continue
		}

		if err := insertRow(ctx, tx, dbc, table, row); err != nil {
			return fmt.Errorf("inserting row: %w", err)
		}
		inserted++
	}

	ev := log.Info().Str("entity", sd.Entity).Int("inserted", inserted)
	if opts.Upsert {
		ev = ev.Int("updated", updated)
	} else {
		ev = ev.Int("skipped", skipped)
	}
	if opts.DryRun {
		ev = ev.Bool("dry_run", true)
	}
	ev.Msg("seed applied")
	return nil
}

func rowExists(ctx context.Context, ex execer, dbc *db.DB, quotedTable, quotedKeyCol string, keyVal interface{}) (bool, error) {
	// Build query with $1 placeholder then rebind for the dialect.
	q := dbc.Dialect.Rebind(fmt.Sprintf("SELECT 1 FROM %s WHERE %s = $1 LIMIT 1", quotedTable, quotedKeyCol))
	row := ex.QueryRowContext(ctx, q, keyVal)
	var n int
	if err := row.Scan(&n); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func insertRow(ctx context.Context, ex execer, dbc *db.DB, quotedTable string, row map[string]interface{}) error {
	cols := make([]string, 0, len(row))
	vals := make([]interface{}, 0, len(row))
	placeholders := make([]string, 0, len(row))

	i := 1
	for k, v := range row {
		cols = append(cols, dbc.Dialect.QuoteIdent(toSnakeCase(k)))
		vals = append(vals, v)
		placeholders = append(placeholders, fmt.Sprintf("$%d", i))
		i++
	}

	q := dbc.Dialect.Rebind(fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s)",
		quotedTable,
		strings.Join(cols, ", "),
		strings.Join(placeholders, ", "),
	))

	_, err := ex.ExecContext(ctx, q, vals...)
	return err
}

// updateRow overwrites the columns listed in row (except the key) on the row whose key
// column equals keyVal. On entities with timestamps, updated_at is set to now unless the
// seed row sets it.
func updateRow(ctx context.Context, ex execer, dbc *db.DB, quotedTable, quotedKeyCol, keyField string, keyVal interface{}, row map[string]interface{}, timestamps bool) error {
	keys := make([]string, 0, len(row))
	for k := range row {
		if k != keyField {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil // the row lists only its key: nothing to update
	}
	sort.Strings(keys)

	sets := make([]string, 0, len(keys)+1)
	vals := make([]interface{}, 0, len(keys)+1)
	setsUpdatedAt := false
	for i, k := range keys {
		col := toSnakeCase(k)
		if col == "updated_at" {
			setsUpdatedAt = true
		}
		sets = append(sets, fmt.Sprintf("%s = $%d", dbc.Dialect.QuoteIdent(col), i+1))
		vals = append(vals, row[k])
	}
	if timestamps && !setsUpdatedAt {
		sets = append(sets, dbc.Dialect.QuoteIdent("updated_at")+" = CURRENT_TIMESTAMP")
	}
	vals = append(vals, keyVal)

	q := dbc.Dialect.Rebind(fmt.Sprintf(
		"UPDATE %s SET %s WHERE %s = $%d",
		quotedTable, strings.Join(sets, ", "), quotedKeyCol, len(vals),
	))
	_, err := ex.ExecContext(ctx, q, vals...)
	return err
}

// prepareUserRow lets seeds for the built-in User entity specify a plain `password`
// (typically ${ENV_VAR}): it is bcrypt-hashed into password_hash and never stored as is.
// Emails are normalised the same way registration does.
func prepareUserRow(entity *schema.Entity, row map[string]interface{}) error {
	if entity.Name != schema.BuiltinUserEntityName {
		return nil
	}
	if email, ok := row["email"].(string); ok {
		row["email"] = strings.ToLower(strings.TrimSpace(email))
	}
	if pw, ok := row["password"].(string); ok {
		delete(row, "password")
		if pw == "" {
			return fmt.Errorf("seed user password is empty (is the env var set?)")
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
		if err != nil {
			return err
		}
		row["password_hash"] = string(hash)
	}
	return nil
}

// toSnakeCase converts camelCase/PascalCase to snake_case.
func toSnakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}
