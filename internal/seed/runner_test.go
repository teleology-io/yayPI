package seed

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/teleology-io/yayPI/internal/config"
	"github.com/teleology-io/yayPI/internal/db"
	"github.com/teleology-io/yayPI/internal/migration"
	"github.com/teleology-io/yayPI/internal/schema"
)

func setup(t *testing.T) (*schema.Registry, *db.Manager) {
	t.Helper()
	zerolog.SetGlobalLevel(zerolog.Disabled)
	cfg := &config.RootConfig{
		Project: config.ProjectConfig{Name: "seedtest", BaseURL: "/api"},
		Entities: []*config.EntityConfig{{Entity: config.EntityDef{
			Name: "Item", Table: "items", Timestamps: true,
			Fields: []config.FieldDef{
				{Name: "id", Type: "string", Length: 36, PrimaryKey: true},
				{Name: "title", Type: "string", Length: 100},
				{Name: "rank", Type: "integer", Nullable: true},
			},
		}}},
	}
	reg, err := schema.Build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dsn := "file:" + filepath.Join(t.TempDir(), "seed.db")
	dbm, err := db.NewManager([]config.DBConfig{{Name: "primary", Driver: "sqlite", DSN: dsn, Default: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dbm.Close)
	d := dbm.Default()
	ctx := context.Background()
	stmts, err := migration.NewEngine(d.SQL, d.Dialect, reg).Diff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := migration.ApplyStatements(ctx, d.SQL, d.Dialect, stmts); err != nil {
		t.Fatal(err)
	}
	return reg, dbm
}

func seedDef(rows ...map[string]interface{}) []config.SeedDef {
	return []config.SeedDef{{Entity: "Item", KeyField: "id", Data: rows}}
}

type itemRow struct {
	title     string
	rank      *int64
	updatedAt string
}

func read(t *testing.T, dbm *db.Manager, id string) itemRow {
	t.Helper()
	var r itemRow
	var rank *int64
	err := dbm.Default().SQL.QueryRowContext(context.Background(),
		`SELECT title, rank, CAST(updated_at AS TEXT) FROM items WHERE id = ?`, id).Scan(&r.title, &rank, &r.updatedAt)
	if err != nil {
		t.Fatal(err)
	}
	r.rank = rank
	return r
}

func count(t *testing.T, dbm *db.Manager) int {
	t.Helper()
	var n int
	if err := dbm.Default().SQL.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM items`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRunInsertOnlySkipsExisting(t *testing.T) {
	reg, dbm := setup(t)
	ctx := context.Background()
	if err := Run(ctx, seedDef(map[string]interface{}{"id": "a", "title": "Old", "rank": 1}), reg, dbm, Options{}); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, seedDef(map[string]interface{}{"id": "a", "title": "New", "rank": 2}), reg, dbm, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dbm, "a"); got.title != "Old" || *got.rank != 1 {
		t.Fatalf("insert-only run changed an existing row: %+v", got)
	}
}

func TestRunUpsertUpdatesExistingAndInsertsNew(t *testing.T) {
	reg, dbm := setup(t)
	ctx := context.Background()
	if err := Run(ctx, seedDef(
		map[string]interface{}{"id": "a", "title": "Old", "rank": 1},
		map[string]interface{}{"id": "b", "title": "Keep", "rank": 5},
	), reg, dbm, Options{}); err != nil {
		t.Fatal(err)
	}
	before := read(t, dbm, "a")
	time.Sleep(1100 * time.Millisecond) // CURRENT_TIMESTAMP has 1s resolution on SQLite

	if err := Run(ctx, seedDef(
		map[string]interface{}{"id": "a", "title": "New", "rank": 2},
		map[string]interface{}{"id": "b", "title": "Changed"}, // rank not listed: left as is
		map[string]interface{}{"id": "c", "title": "Added"},
	), reg, dbm, Options{Upsert: true}); err != nil {
		t.Fatal(err)
	}

	a := read(t, dbm, "a")
	if a.title != "New" || a.rank == nil || *a.rank != 2 {
		t.Fatalf("row a not updated: %+v", a)
	}
	if a.updatedAt == before.updatedAt {
		t.Fatalf("updated_at not bumped: %q", a.updatedAt)
	}
	b := read(t, dbm, "b")
	if b.title != "Changed" || b.rank == nil || *b.rank != 5 {
		t.Fatalf("row b: want title changed and rank kept, got %+v", b)
	}
	if read(t, dbm, "c").title != "Added" {
		t.Fatal("row c not inserted")
	}
	if n := count(t, dbm); n != 3 {
		t.Fatalf("want 3 rows, got %d", n)
	}
}

func TestRunUpsertKeyOnlyRowIsNoop(t *testing.T) {
	reg, dbm := setup(t)
	ctx := context.Background()
	if err := Run(ctx, seedDef(map[string]interface{}{"id": "a", "title": "Old"}), reg, dbm, Options{}); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, seedDef(map[string]interface{}{"id": "a"}), reg, dbm, Options{Upsert: true}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dbm, "a"); got.title != "Old" {
		t.Fatalf("key-only upsert changed the row: %+v", got)
	}
}

func TestRunFailureRollsBackWholeRun(t *testing.T) {
	for _, opts := range []Options{{}, {Upsert: true}} {
		reg, dbm := setup(t)
		ctx := context.Background()
		if err := Run(ctx, seedDef(map[string]interface{}{"id": "a", "title": "Old"}), reg, dbm, Options{}); err != nil {
			t.Fatal(err)
		}
		// Two entries: the first succeeds, the second hits a bad column. Nothing from
		// either entry may survive.
		seeds := append(
			seedDef(
				map[string]interface{}{"id": "a", "title": "Changed"},
				map[string]interface{}{"id": "b", "title": "New"},
			),
			seedDef(map[string]interface{}{"id": "c", "no_such_column": 1})...,
		)
		if err := Run(ctx, seeds, reg, dbm, opts); err == nil {
			t.Fatalf("%+v: want error from bad column", opts)
		}
		if n := count(t, dbm); n != 1 {
			t.Fatalf("%+v: want 1 row after rollback, got %d", opts, n)
		}
		if got := read(t, dbm, "a"); got.title != "Old" {
			t.Fatalf("%+v: row a changed despite rollback: %+v", opts, got)
		}
	}
}

func TestRunDryRunReportsCountsAndChangesNothing(t *testing.T) {
	reg, dbm := setup(t)
	ctx := context.Background()
	if err := Run(ctx, seedDef(map[string]interface{}{"id": "a", "title": "Old"}), reg, dbm, Options{}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	prev := log.Logger
	log.Logger = zerolog.New(&buf)
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = prev; zerolog.SetGlobalLevel(zerolog.Disabled) })

	if err := Run(ctx, seedDef(
		map[string]interface{}{"id": "a", "title": "Changed"},
		map[string]interface{}{"id": "b", "title": "New"},
	), reg, dbm, Options{Upsert: true, DryRun: true}); err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	for _, want := range []string{`"inserted":1`, `"updated":1`, `"dry_run":true`, "rolled back"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run log missing %s:\n%s", want, out)
		}
	}
	if n := count(t, dbm); n != 1 {
		t.Fatalf("dry run inserted rows: want 1, got %d", n)
	}
	if got := read(t, dbm, "a"); got.title != "Old" {
		t.Fatalf("dry run changed row a: %+v", got)
	}
}
