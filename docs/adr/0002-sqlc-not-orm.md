# 0002. SQL with sqlc and pgx, no ORM; goose migrations

Date: 2026-12-09 (decided on day 23). Status: accepted.

## Context
The data model is small (clients, API keys, a request log) but the queries
matter: the key lookup and the budget check run on every request, and the
log is append-heavy. Options: an ORM (GORM, ent), a query builder (squirrel),
hand-written `pgx` code, or sqlc (generates typed Go from SQL files).

## Decision
- Queries are written in SQL (`internal/store/queries.sql`) and compiled by
  sqlc into typed methods on `pgx/v5`. The schema comes from the goose
  migrations, which sqlc reads as well, so there is one source of truth.
- `internal/store` wraps the generated code: callers get the gateway's types,
  `ErrNotFound`/`ErrExists` instead of pgx errors, `sql.Null` instead of
  `pgtype`.
- goose with migrations embedded in the binary (`embed.FS`), applied by
  `gatewayctl migrate`, never automatically at server start.
- CI runs `sqlc diff`, so generated code can't drift from the SQL.

## Consequences
- The SQL that runs is the SQL in the repository: `EXPLAIN` it, review it,
  tune it (the `INCLUDE (cost_micro_usd)` index of migration 00002 was
  written against a known query). Type errors in queries fail at
  generation, not at runtime.
- No dynamic queries: optional filters become `sqlc.narg(...) IS NULL OR`
  clauses, which is fine for a few, unwieldy for many.
- A code generator in the toolchain (pinned version in CI).
- Migrations only move forward in production; Down sections exist for
  development and are tested (`TestMigrations_Reversible`).
