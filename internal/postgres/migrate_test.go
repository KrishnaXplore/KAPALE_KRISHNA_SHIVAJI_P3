package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/fstest"

	"p3/internal/postgres"
	"p3/internal/postgres/pgtest"
	"p3/migrations"
)

var ctx = context.Background()

func countTables(t *testing.T, db *postgres.DB) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_name <> 'schema_migrations'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMigrateTwiceIsNoOp(t *testing.T) {
	db := pgtest.OpenEmpty(t)
	first, err := postgres.Migrate(ctx, db, migrations.FS)
	if err != nil || len(first) == 0 {
		t.Fatalf("first: %v %v", first, err)
	}
	if n := countTables(t, db); n != 22 {
		t.Fatalf("%d tables, want 22 (docs/database.md §1)", n)
	}
	again, err := postgres.Migrate(ctx, db, migrations.FS)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run applied %v (%v)", again, err)
	}
}

// Concurrent migrators serialise on the advisory lock: one applies, the
// others find everything applied, and the schema is whole.
func TestMigrateConcurrent(t *testing.T) {
	url := pgtest.Empty(t)
	const n = 6
	applied := make([][]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db, err := postgres.Open(ctx, url, 2)
			if err != nil {
				errs[i] = err
				return
			}
			defer db.Close()
			applied[i], errs[i] = postgres.Migrate(ctx, db, migrations.FS)
		}(i)
	}
	wg.Wait()
	total := 0
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("migrator %d: %v", i, errs[i])
		}
		total += len(applied[i])
	}
	names, _ := migrations.FS.ReadDir(".")
	sql := 0
	for _, e := range names {
		if len(e.Name()) > 4 && e.Name()[len(e.Name())-4:] == ".sql" {
			sql++
		}
	}
	if total != sql {
		t.Fatalf("%d migrations applied across migrators, want %d (each once)", total, sql)
	}
	db, err := postgres.Open(ctx, url, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n := countTables(t, db); n != 22 {
		t.Fatalf("%d tables", n)
	}
}

// A failing migration leaves neither its partial changes nor a record; the
// migrations before it stay applied.
func TestMigrateFailureRollsBack(t *testing.T) {
	db := pgtest.OpenEmpty(t)
	files := fstest.MapFS{
		"0001_ok.sql":  {Data: []byte(`CREATE TABLE a (x int);`)},
		"0002_bad.sql": {Data: []byte(`CREATE TABLE b (x int); INSERT INTO nope VALUES (1);`)},
	}
	done, err := postgres.Migrate(ctx, db, files)
	if err == nil || len(done) != 1 || done[0] != "0001_ok.sql" {
		t.Fatalf("done %v err %v", done, err)
	}
	var b, rec int
	db.Pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'b'`).Scan(&b)
	db.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE name = '0002_bad.sql'`).Scan(&rec)
	if b != 0 || rec != 0 {
		t.Fatalf("partial migration left table b=%d record=%d", b, rec)
	}
	// Fixed file: applies now.
	files["0002_bad.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE b (x int);`)}
	if done, err := postgres.Migrate(ctx, db, files); err != nil || len(done) != 1 {
		t.Fatalf("after fix: %v %v", done, err)
	}
	// An applied file that changes is an error, never re-applied.
	files["0001_ok.sql"] = &fstest.MapFile{Data: []byte(`CREATE TABLE a (x bigint);`)}
	if _, err := postgres.Migrate(ctx, db, files); !errors.Is(err, postgres.ErrMigrationChanged) {
		t.Fatalf("changed migration: %v", err)
	}
}
