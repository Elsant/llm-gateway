-- +goose Up

-- A monthly spending cap per client, in micro-USD like requests.cost_micro_usd.
-- NULL = no cap. The month is the calendar month in UTC.
ALTER TABLE clients
    ADD COLUMN monthly_budget_micro_usd bigint CHECK (monthly_budget_micro_usd >= 0);

-- The budget check sums this month's cost on every request. INCLUDE puts
-- cost_micro_usd into the index itself, so that sum is an index-only scan
-- that never touches the table. Same key as before, so the "latest requests"
-- listing keeps using it.
DROP INDEX requests_client_created_idx;
CREATE INDEX requests_client_created_idx ON requests (client_id, created_at DESC)
    INCLUDE (cost_micro_usd);

-- +goose Down
DROP INDEX requests_client_created_idx;
CREATE INDEX requests_client_created_idx ON requests (client_id, created_at DESC);
ALTER TABLE clients DROP COLUMN monthly_budget_micro_usd;
