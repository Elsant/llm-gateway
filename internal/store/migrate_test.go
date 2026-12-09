package store_test

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/pressly/goose/v3"

	"github.com/elsant/llm-gateway/internal/store"
	"github.com/elsant/llm-gateway/internal/store/storetest"
)

// TestMigrations_Reversible runs every Down and then every Up again. A Down
// that doesn't undo its Up (a forgotten index, a wrong order of DROPs)
// shows up here, not during a 3 a.m. rollback.
func TestMigrations_Reversible(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("pgx", storetest.NewURL(t)) // already migrated up
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, store.Migrations())
	if err != nil {
		t.Fatal(err)
	}

	if _, downErr := p.DownTo(ctx, 0); downErr != nil {
		t.Fatalf("down to 0: %v", downErr)
	}
	var left []string
	rows, err := db.QueryContext(ctx, `SELECT tablename FROM pg_tables
		WHERE schemaname = current_schema() AND tablename <> 'goose_db_version'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		left = append(left, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("tables left after migrating down: %v", left)
	}

	if _, upErr := p.Up(ctx); upErr != nil {
		t.Fatalf("up again: %v", upErr)
	}
	srcs := p.ListSources()
	if v, err := p.GetDBVersion(ctx); err != nil || v != srcs[len(srcs)-1].Version {
		t.Errorf("version after up = %d, %v; want the last migration's", v, err)
	}
}
