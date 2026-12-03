-- +goose Up

-- A client is whoever the gateway bills: a team, a service, an app.
CREATE TABLE clients (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       text        NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Only the SHA-256 of a key is stored: a leaked table doesn't leak usable
-- keys. prefix (the first characters, e.g. "lgw_3fa9") identifies a key in
-- listings and logs without revealing it.
CREATE TABLE api_keys (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    client_id  bigint      NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
    prefix     text        NOT NULL,
    hash       bytea       NOT NULL UNIQUE CHECK (length(hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz -- NULL = active
);
CREATE INDEX api_keys_client_id_idx ON api_keys (client_id);

-- One row per request to /v1/messages, successful or not.
CREATE TABLE requests (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    client_id     bigint      NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
    api_key_id    bigint      REFERENCES api_keys (id) ON DELETE SET NULL,
    request_id    text        NOT NULL, -- X-Request-ID, to find the log lines
    model         text        NOT NULL,
    stream        boolean     NOT NULL,
    status        integer     NOT NULL, -- HTTP status the client got
    error_type    text,                 -- NULL on success
    input_tokens  integer     NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens integer     NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    -- Money as integer millionths of a dollar: no float rounding, and sums
    -- stay exact. $15 per million tokens = 15 micro-USD per token.
    cost_micro_usd bigint     NOT NULL DEFAULT 0 CHECK (cost_micro_usd >= 0),
    duration_ms   integer     NOT NULL CHECK (duration_ms >= 0),
    created_at    timestamptz NOT NULL DEFAULT now()
);
-- "Usage of client X since T" and "last N requests of client X".
CREATE INDEX requests_client_created_idx ON requests (client_id, created_at DESC);

-- +goose Down
DROP TABLE requests;
DROP TABLE api_keys;
DROP TABLE clients;
