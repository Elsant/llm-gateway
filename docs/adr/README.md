# Architecture Decision Records

Short records of decisions that shaped the gateway: the context, what was
decided, and what it costs. One file per decision, never rewritten; a
changed mind gets a new record that supersedes the old one.

| ADR | Decision | Status |
|-----|----------|--------|
| [0001](0001-stdlib-router.md) | Standard library `net/http` router, no chi/Gin | Accepted |
| [0002](0002-sqlc-not-orm.md) | SQL with sqlc and pgx, no ORM; goose migrations | Accepted |
| [0003](0003-api-keys-sha256.md) | API keys stored as SHA-256, not bcrypt | Accepted |
| [0004](0004-money-micro-usd.md) | Money as int64 micro-USD | Accepted |
| [0005](0005-soft-budgets.md) | Monthly budgets are a soft cap checked before the request | Accepted |
| [0006](0006-keyset-pagination.md) | Keyset pagination with opaque cursors | Accepted |
