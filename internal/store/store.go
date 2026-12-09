// Package store is the gateway's Postgres layer: clients, API keys and the
// request log.
//
// SQL lives in queries.sql and the migrations; sqlc turns it into the typed
// code in store/db (go generate ./internal/store). This package wraps that
// code with the gateway's own types, so callers never see pgx or pgtype:
// NULLs become zero values or sql.Null, "no rows" becomes ErrNotFound.
package store

//go:generate sqlc generate -f ../../sqlc.yaml

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/elsant/llm-gateway/internal/store/db"
)

// Errors callers handle specially.
var (
	ErrNotFound = errors.New("store: not found")
	ErrExists   = errors.New("store: already exists")
)

// pgUniqueViolation is the SQLSTATE of a UNIQUE constraint violation.
const pgUniqueViolation = "23505"

//go:embed migrations/*.sql
var migrations embed.FS

// Store is safe for concurrent use: the pool hands each call its own
// connection.
type Store struct {
	pool *pgxpool.Pool
	q    *db.Queries
}

// Open connects to url (postgres://user:pass@host:5432/db?sslmode=...),
// checks the connection and returns a Store. Close it when done.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("store: parse url: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: connect: %w", err)
	}
	// NewWithConfig connects lazily; Ping makes a bad URL fail here, at
	// startup, instead of on the first request.
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return &Store{pool: pool, q: db.New(pool)}, nil
}

// Close closes every connection of the pool.
func (s *Store) Close() { s.pool.Close() }

// Ping checks that the database answers (for /healthz).
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Migrate applies every migration not applied yet. goose records them in
// goose_db_version, so running it again is a no-op.
func (s *Store) Migrate(ctx context.Context) error {
	// goose speaks database/sql; OpenDBFromPool adapts the pgx pool to it.
	sqlDB := stdlib.OpenDBFromPool(s.pool)
	defer func() { _ = sqlDB.Close() }()

	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, Migrations())
	if err != nil {
		return fmt.Errorf("store: migrations: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	return nil
}

// Migrations returns the goose migration files (NNNNN_name.sql), for
// tools and tests that drive goose themselves.
func Migrations() fs.FS { return mustSub(migrations, "migrations") }

// Client is a billed customer of the gateway.
type Client struct {
	ID        int64
	Name      string
	CreatedAt time.Time
	// MonthlyBudget caps the client's spend per calendar month (UTC), in
	// micro-USD. Not Valid = no cap.
	MonthlyBudget sql.Null[int64]
}

func clientFrom(c db.Client) Client {
	return Client{ID: c.ID, Name: c.Name, CreatedAt: c.CreatedAt, MonthlyBudget: nullInt64(c.MonthlyBudgetMicroUSD)}
}

// nullInt64 and pgInt8 convert between pgx's NULL type and the standard
// library's generic sql.Null (Go 1.22), which callers can use without
// importing pgx. Both are comparable values, unlike a *int64.
func nullInt64(v pgtype.Int8) sql.Null[int64] { return sql.Null[int64]{V: v.Int64, Valid: v.Valid} }
func pgInt8(v sql.Null[int64]) pgtype.Int8    { return pgtype.Int8{Int64: v.V, Valid: v.Valid} }

// APIKey is a stored key, without its hash.
type APIKey struct {
	ID        int64
	ClientID  int64
	Prefix    string
	CreatedAt time.Time
}

// CreateClient adds a client. ErrExists if the name is taken.
func (s *Store) CreateClient(ctx context.Context, name string) (Client, error) {
	c, err := s.q.CreateClient(ctx, name)
	if err != nil {
		return Client{}, wrap("create client", err)
	}
	return clientFrom(c), nil
}

// ClientByName returns the client called name, or ErrNotFound.
func (s *Store) ClientByName(ctx context.Context, name string) (Client, error) {
	c, err := s.q.GetClientByName(ctx, name)
	if err != nil {
		return Client{}, wrap("client by name", err)
	}
	return clientFrom(c), nil
}

// SetMonthlyBudget sets or (with an invalid budget) removes the spending
// cap of the client called name. ErrNotFound if there is no such client.
func (s *Store) SetMonthlyBudget(ctx context.Context, name string, budget sql.Null[int64]) error {
	n, err := s.q.SetMonthlyBudget(ctx, db.SetMonthlyBudgetParams{Budget: pgInt8(budget), Name: name})
	if err != nil {
		return wrap("set budget", err)
	}
	if n == 0 {
		return fmt.Errorf("set budget of %q: %w", name, ErrNotFound)
	}
	return nil
}

// CreateAPIKey stores a key for clientID. hash is the key's SHA-256;
// prefix its first characters, for display.
func (s *Store) CreateAPIKey(ctx context.Context, clientID int64, prefix string, hash []byte) (APIKey, error) {
	k, err := s.q.CreateAPIKey(ctx, db.CreateAPIKeyParams{ClientID: clientID, Prefix: prefix, Hash: hash})
	if err != nil {
		return APIKey{}, wrap("create api key", err)
	}
	return APIKey(k), nil
}

// CreateClientWithKey creates a client and its first key in one
// transaction: either both exist afterwards or neither does.
func (s *Store) CreateClientWithKey(ctx context.Context, name, prefix string, hash []byte) (Client, APIKey, error) {
	var (
		c Client
		k APIKey
	)
	// BeginFunc commits if fn returns nil and rolls back otherwise
	// (including on panic), so there is no "forgot to roll back" path.
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		row, err := q.CreateClient(ctx, name)
		if err != nil {
			return wrap("create client", err)
		}
		c = clientFrom(row)
		key, err := q.CreateAPIKey(ctx, db.CreateAPIKeyParams{ClientID: c.ID, Prefix: prefix, Hash: hash})
		if err != nil {
			return wrap("create api key", err)
		}
		k = APIKey(key)
		return nil
	})
	if err != nil {
		return Client{}, APIKey{}, err
	}
	return c, k, nil
}

// KeyOwner is who an API key belongs to.
type KeyOwner struct {
	KeyID      int64
	ClientID   int64
	ClientName string
	// MonthlyBudget is the client's cap (see Client), loaded with the key
	// so the budget check costs no extra query when there is no cap.
	MonthlyBudget sql.Null[int64]
}

// ActiveKeyByHash finds a non-revoked key by its hash, or ErrNotFound.
func (s *Store) ActiveKeyByHash(ctx context.Context, hash []byte) (KeyOwner, error) {
	row, err := s.q.GetActiveAPIKeyByHash(ctx, hash)
	if err != nil {
		return KeyOwner{}, wrap("key by hash", err)
	}
	return KeyOwner{KeyID: row.ID, ClientID: row.ClientID, ClientName: row.ClientName,
		MonthlyBudget: nullInt64(row.MonthlyBudgetMicroUSD)}, nil
}

// RevokeAPIKey revokes a key. ErrNotFound if there is no active key with
// that ID.
func (s *Store) RevokeAPIKey(ctx context.Context, id int64) error {
	n, err := s.q.RevokeAPIKey(ctx, id)
	if err != nil {
		return wrap("revoke api key", err)
	}
	if n == 0 {
		return fmt.Errorf("revoke api key %d: %w", id, ErrNotFound)
	}
	return nil
}

// RequestLog is one row of the request log.
type RequestLog struct {
	ID           int64 // set by the database; ignored on insert
	ClientID     int64
	APIKeyID     int64 // 0 = unknown (NULL)
	RequestID    string
	Model        string
	Stream       bool
	Status       int
	ErrorType    string // "" = success (NULL)
	InputTokens  int
	OutputTokens int
	CostMicroUSD int64
	Duration     time.Duration
	CreatedAt    time.Time // set by the database; ignored on insert
}

// LogRequest inserts one request log row. The int32 conversions are safe:
// statuses are 3 digits, token counts and durations (bounded by the request
// timeout) are far below 2^31.
func (s *Store) LogRequest(ctx context.Context, r RequestLog) error {
	err := s.q.InsertRequest(ctx, db.InsertRequestParams{
		ClientID:     r.ClientID,
		APIKeyID:     pgtype.Int8{Int64: r.APIKeyID, Valid: r.APIKeyID != 0},
		RequestID:    r.RequestID,
		Model:        r.Model,
		Stream:       r.Stream,
		Status:       int32(r.Status),
		ErrorType:    pgtype.Text{String: r.ErrorType, Valid: r.ErrorType != ""},
		InputTokens:  int32(r.InputTokens),
		OutputTokens: int32(r.OutputTokens),
		CostMicroUSD: r.CostMicroUSD,
		DurationMs:   int32(r.Duration.Milliseconds()),
	})
	return wrap("log request", err)
}

// Cursor marks a position in a client's request log, newest first: the
// row a page ended with. The zero Cursor is the start (the newest row).
type Cursor struct {
	CreatedAt time.Time
	ID        int64
}

// IsZero reports whether c is the start of the log.
func (c Cursor) IsZero() bool { return c.ID == 0 && c.CreatedAt.IsZero() }

// Requests returns up to limit requests of clientID older than after,
// newest first. Pass the last row's Cursor() to get the next page.
func (s *Store) Requests(ctx context.Context, clientID int64, after Cursor, limit int) ([]RequestLog, error) {
	p := db.ListRequestsParams{ClientID: clientID, MaxRows: int32(min(limit, maxPage))}
	if !after.IsZero() {
		p.BeforeCreatedAt = pgtype.Timestamptz{Time: after.CreatedAt, Valid: true}
		p.BeforeID = pgtype.Int8{Int64: after.ID, Valid: true}
	}
	rows, err := s.q.ListRequests(ctx, p)
	if err != nil {
		return nil, wrap("list requests", err)
	}
	out := make([]RequestLog, len(rows))
	for i, r := range rows {
		out[i] = RequestLog{
			ID:           r.ID,
			ClientID:     r.ClientID,
			APIKeyID:     r.APIKeyID.Int64, // 0 when NULL: Valid is false and Int64 is zero
			RequestID:    r.RequestID,
			Model:        r.Model,
			Stream:       r.Stream,
			Status:       int(r.Status),
			ErrorType:    r.ErrorType.String,
			InputTokens:  int(r.InputTokens),
			OutputTokens: int(r.OutputTokens),
			CostMicroUSD: r.CostMicroUSD,
			Duration:     time.Duration(r.DurationMs) * time.Millisecond,
			CreatedAt:    r.CreatedAt,
		}
	}
	return out, nil
}

// maxPage caps Requests' limit, whatever the caller asks for (and keeps
// the int32 conversion safe).
const maxPage = 1000

// Cursor is the position of r, for the page after it.
func (r RequestLog) Cursor() Cursor { return Cursor{CreatedAt: r.CreatedAt, ID: r.ID} }

// Usage is a client's totals over a period.
type Usage struct {
	Requests     int64
	InputTokens  int64
	OutputTokens int64
	CostMicroUSD int64
}

// ClientUsage sums clientID's requests made at or after since.
func (s *Store) ClientUsage(ctx context.Context, clientID int64, since time.Time) (Usage, error) {
	row, err := s.q.ClientUsage(ctx, db.ClientUsageParams{ClientID: clientID, Since: since})
	if err != nil {
		return Usage{}, wrap("client usage", err)
	}
	return Usage(row), nil
}

// ClientSpend sums clientID's cost, in micro-USD, of requests made at or
// after since.
func (s *Store) ClientSpend(ctx context.Context, clientID int64, since time.Time) (int64, error) {
	spent, err := s.q.ClientSpend(ctx, db.ClientSpendParams{ClientID: clientID, Since: since})
	return spent, wrap("client spend", err)
}

// wrap adds context to err and translates the Postgres errors callers
// care about into this package's sentinels. nil stays nil.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", op, ErrNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
		return fmt.Errorf("%s: %w (%s)", op, ErrExists, pgErr.ConstraintName)
	}
	return fmt.Errorf("store: %s: %w", op, err)
}
