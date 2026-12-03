package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/elsant/llm-gateway/internal/store"
	"github.com/elsant/llm-gateway/internal/store/storetest"
)

func hash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func TestMigrate_Idempotent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t) // already migrated once
	if err := s.Migrate(context.Background()); err != nil {
		t.Errorf("second Migrate = %v, want a no-op", err)
	}
}

func TestClients(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)

	c, err := s.CreateClient(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == 0 || c.Name != "acme" || time.Since(c.CreatedAt) > time.Minute {
		t.Errorf("created %+v", c)
	}
	if _, err = s.CreateClient(ctx, "acme"); !errors.Is(err, store.ErrExists) {
		t.Errorf("duplicate name: err = %v, want ErrExists", err)
	}
	got, err := s.ClientByName(ctx, "acme")
	if err != nil || got != c {
		t.Errorf("ClientByName = %+v, %v; want %+v", got, err, c)
	}
	if _, err := s.ClientByName(ctx, "nobody"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown client: err = %v, want ErrNotFound", err)
	}
}

func TestAPIKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)

	c, k, err := s.CreateClientWithKey(ctx, "acme", "lgw_abcd", hash("secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	if k.ClientID != c.ID || k.Prefix != "lgw_abcd" {
		t.Errorf("key %+v for client %+v", k, c)
	}

	owner, err := s.ActiveKeyByHash(ctx, hash("secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.KeyOwner{KeyID: k.ID, ClientID: c.ID, ClientName: "acme"}); owner != want {
		t.Errorf("owner = %+v, want %+v", owner, want)
	}
	if _, err := s.ActiveKeyByHash(ctx, hash("wrong")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown key: err = %v, want ErrNotFound", err)
	}

	if _, err := s.CreateAPIKey(ctx, c.ID, "lgw_dup", hash("secret-1")); !errors.Is(err, store.ErrExists) {
		t.Errorf("same hash twice: err = %v, want ErrExists", err)
	}

	if err := s.RevokeAPIKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActiveKeyByHash(ctx, hash("secret-1")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoked key still active: err = %v", err)
	}
	if err := s.RevokeAPIKey(ctx, k.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoking twice: err = %v, want ErrNotFound", err)
	}
}

func TestCreateClientWithKey_RollsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)

	if _, _, err := s.CreateClientWithKey(ctx, "first", "lgw_1", hash("k")); err != nil {
		t.Fatal(err)
	}
	// The client insert succeeds, the key insert fails (hash taken): the
	// transaction must undo the client too.
	if _, _, err := s.CreateClientWithKey(ctx, "second", "lgw_2", hash("k")); !errors.Is(err, store.ErrExists) {
		t.Fatalf("err = %v, want ErrExists", err)
	}
	if _, err := s.ClientByName(ctx, "second"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("client of the failed transaction exists: err = %v", err)
	}
}

func TestRequestLog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	c, k, err := s.CreateClientWithKey(ctx, "acme", "lgw_x", hash("x"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateClient(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now().Add(-time.Second)
	ok := store.RequestLog{
		ClientID: c.ID, APIKeyID: k.ID, RequestID: "r1", Model: "claude-opus-5-5",
		Status: 200, InputTokens: 10, OutputTokens: 20, CostMicroUSD: 550, Duration: 1500 * time.Millisecond,
	}
	failed := store.RequestLog{
		ClientID: c.ID, RequestID: "r2", Model: "claude-opus-5-5", Stream: true,
		Status: 502, ErrorType: "upstream_error", Duration: 30 * time.Millisecond,
	}
	for _, r := range []store.RequestLog{ok, failed, {ClientID: other.ID, RequestID: "r3", Model: "m", Status: 200, InputTokens: 99}} {
		if err = s.LogRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.Requests(ctx, c.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2 (other client's row must not show)", len(got))
	}
	// Newest first; CreatedAt comes from the database.
	for i, want := range []store.RequestLog{failed, ok} {
		g := got[i]
		if g.CreatedAt.Before(start) {
			t.Errorf("row %d CreatedAt = %v", i, g.CreatedAt)
		}
		g.CreatedAt = time.Time{}
		if g != want {
			t.Errorf("row %d = %+v\nwant    %+v", i, g, want)
		}
	}

	u, err := s.ClientUsage(ctx, c.ID, start)
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.Usage{Requests: 2, InputTokens: 10, OutputTokens: 20, CostMicroUSD: 550}); u != want {
		t.Errorf("usage = %+v, want %+v", u, want)
	}
	// No rows in the window: SUM is NULL in SQL, COALESCE makes it 0.
	u, err = s.ClientUsage(ctx, c.ID, time.Now().Add(time.Hour))
	if err != nil || u != (store.Usage{}) {
		t.Errorf("empty window: %+v, %v", u, err)
	}
}

func TestOpen_BadURL(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := store.Open(ctx, "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=1"); err == nil {
		t.Error("Open succeeded against a closed port; want the ping to fail at startup")
	}
	if _, err := store.Open(ctx, "::not a url"); err == nil {
		t.Error("Open accepted a malformed URL")
	}
}
