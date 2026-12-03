// Package storetest gives integration tests a migrated, empty database.
//
// Where the Postgres comes from:
//   - TEST_DATABASE_URL, if set (a local server; CI services);
//   - otherwise a postgres:17 container started with testcontainers-go,
//     once per test binary;
//   - neither available (no Docker): the test is skipped, not failed, so
//     `go test ./...` stays green on a laptop without Docker. In CI (CI is
//     set, as GitHub Actions does) it fails instead: a silently skipped
//     integration suite looks exactly like a passing one.
//
// Every New call gets its own schema in that database, dropped at cleanup:
// tests can run in parallel and never see each other's rows.
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/elsant/llm-gateway/internal/store"
)

// EnvURL names the variable with an external test database URL.
const EnvURL = "TEST_DATABASE_URL"

var (
	once   sync.Once
	dbURL  string
	dbSkip string // reason to skip, if no database is available
)

// URL returns the test database URL, starting a container on first use.
// It skips t if there is no database to test against.
func URL(t testing.TB) string {
	t.Helper()
	once.Do(func() {
		if u := os.Getenv(EnvURL); u != "" {
			dbURL = u
			return
		}
		dbURL, dbSkip = startContainer()
	})
	if dbURL == "" {
		if os.Getenv("CI") != "" {
			t.Fatal(dbSkip)
		}
		t.Skip(dbSkip)
	}
	return dbURL
}

// startContainer runs postgres:17-alpine. It is not terminated explicitly:
// testcontainers' reaper container (Ryuk) removes it when the test binary
// exits, which is the only moment all tests of the package are done.
func startContainer() (url, skip string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if !dockerAvailable() {
		return "", "no Docker and no " + EnvURL + ": skipping database tests"
	}
	c, err := tcpostgres.Run(ctx, "postgres:17-alpine",
		tcpostgres.WithDatabase("gateway_test"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		return "", "start postgres container: " + err.Error()
	}
	url, err = c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", "container connection string: " + err.Error()
	}
	return url, ""
}

// dockerAvailable reports whether testcontainers can reach a Docker daemon.
// testcontainers.SkipIfProviderIsNotHealthy does the same but needs a *T,
// and this runs inside sync.Once on behalf of every test.
func dockerAvailable() (ok bool) {
	defer func() {
		if recover() != nil { // some provider lookups panic without Docker
			ok = false
		}
	}()
	p, err := testcontainers.ProviderDocker.GetProvider()
	if err != nil {
		return false
	}
	defer func() { _ = p.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return p.Health(ctx) == nil
}

// New returns a Store on a fresh, migrated schema. The schema is dropped
// and the store closed when the test ends.
func New(t testing.TB) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), NewURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close) // runs before NewURL's DROP: cleanups are LIFO
	return s
}

// NewURL creates a fresh, migrated schema and returns a database URL that
// selects it (search_path), for code that opens its own connection, such
// as a whole server under test. The schema is dropped when the test ends.
func NewURL(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	base := URL(t)

	schema := "test_" + randomHex(6)
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		if _, dropErr := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); dropErr != nil {
			t.Errorf("drop schema %s: %v", schema, dropErr)
		}
	})

	// pgx sends URL parameters it doesn't know as session settings, so
	// every connection resolves unqualified names (tables, goose's version
	// table) in the test's schema.
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	s, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return u.String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
