-- Queries for sqlc (sqlc.yaml at the repo root). Run `go generate
-- ./internal/store` after editing; the Go code lands in internal/store/db.

-- name: CreateClient :one
INSERT INTO clients (name) VALUES ($1)
RETURNING *;

-- name: GetClientByName :one
SELECT * FROM clients WHERE name = $1;

-- name: SetMonthlyBudget :execrows
-- NULL removes the cap.
UPDATE clients SET monthly_budget_micro_usd = sqlc.narg(budget)
WHERE name = sqlc.arg(name);

-- name: CreateAPIKey :one
INSERT INTO api_keys (client_id, prefix, hash) VALUES ($1, $2, $3)
RETURNING id, client_id, prefix, created_at;

-- name: GetActiveAPIKeyByHash :one
-- The lookup on every authenticated request: one indexed probe (hash is
-- UNIQUE), the client name for logs and the budget for the spend check.
SELECT k.id, k.client_id, c.name AS client_name, c.monthly_budget_micro_usd
FROM api_keys k
JOIN clients c ON c.id = k.client_id
WHERE k.hash = $1 AND k.revoked_at IS NULL;

-- name: RevokeAPIKey :execrows
UPDATE api_keys SET revoked_at = now()
WHERE id = $1 AND revoked_at IS NULL;

-- name: InsertRequest :exec
INSERT INTO requests (
    client_id, api_key_id, request_id, model, stream, status, error_type,
    input_tokens, output_tokens, cost_micro_usd, duration_ms
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11);

-- name: ListRequests :many
-- Keyset pagination, newest first: the page after (before_created_at,
-- before_id), or the first page when they are NULL. "created_at <= x" is
-- what the (client_id, created_at DESC) index can range-scan; the OR breaks
-- ties between rows with the same timestamp by id. Unlike OFFSET, the cost
-- doesn't grow with the page number, and rows inserted meanwhile don't
-- shift the pages.
SELECT * FROM requests
WHERE client_id = sqlc.arg(client_id)
  AND (sqlc.narg(before_created_at)::timestamptz IS NULL
       OR (created_at <= sqlc.narg(before_created_at)
           AND (created_at < sqlc.narg(before_created_at) OR id < sqlc.narg(before_id)::bigint)))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(max_rows);

-- name: ClientUsage :one
-- COALESCE because SUM over zero rows is NULL, not 0.
SELECT
    count(*)                              AS requests,
    COALESCE(sum(input_tokens), 0)::bigint   AS input_tokens,
    COALESCE(sum(output_tokens), 0)::bigint  AS output_tokens,
    COALESCE(sum(cost_micro_usd), 0)::bigint AS cost_micro_usd
FROM requests
WHERE client_id = sqlc.arg(client_id) AND created_at >= sqlc.arg(since);

-- name: ClientSpend :one
-- The budget check on every request with a budget: an index-only scan of
-- requests_client_created_idx (cost_micro_usd is INCLUDEd there).
SELECT COALESCE(sum(cost_micro_usd), 0)::bigint AS cost_micro_usd
FROM requests
WHERE client_id = sqlc.arg(client_id) AND created_at >= sqlc.arg(since);
