# llm-gateway

[![CI](https://github.com/Elsant/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/Elsant/llm-gateway/actions/workflows/ci.yml)

A gateway service for LLM providers, written in Go.

> **Status:** early development. This repository is built in public as part of my
> 8-week challenge of moving from Ruby on Rails to Go and Python. The project grows
> a little every day; see the commit history.

## Goal

A single service that sits between applications and LLM providers (Anthropic first,
others later) and handles the things every team ends up rebuilding:

- unified HTTP API with streaming responses (SSE)
- per-client API keys, rate limits and token budgets
- cost and usage tracking in Postgres
- caching, retries, circuit breaking and provider fallback
- observability: structured logs, Prometheus metrics, OpenTelemetry traces
- gRPC API and an MCP server for agents

## Roadmap

- [x] Week 1: Go module, CLI client for the Claude API on plain `net/http`
- [x] Week 2: `Provider` interface, typed errors, table-driven tests, CI
- [x] Week 3: concurrency: hedged requests, cancellation, streaming, rate limiting
- [x] Week 4: HTTP server, Postgres, API keys, request log, budgets
- [ ] Week 5: logs, metrics, tracing, graceful shutdown, Docker
- [ ] Week 6: benchmarks, profiling, performance work
- [ ] Week 7: gRPC, queues, MCP server, tool use

## Requirements

- Go 1.27+

## Install

```bash
go install github.com/elsant/llm-gateway/cmd/gateway@latest
```

The binary lands in `$(go env GOPATH)/bin` (make sure it is on your `PATH`).
From a local checkout: `go install ./cmd/gateway`.

## Configuration

The CLI reads your API key from the environment:

```bash
export ANTHROPIC_API_KEY=sk-ant-...
```

Create a key at <https://console.anthropic.com/settings/keys>.

## Usage

```bash
gateway [flags] "<prompt>"
```

| Flag          | Default           | Description                         |
|---------------|-------------------|-------------------------------------|
| `-provider`   | `anthropic`       | `anthropic` or `echo`; a comma-separated list hedges across them |
| `-model`      | `claude-opus-5-5` | Claude model ID                     |
| `-max-tokens` | `1024`            | maximum number of tokens to generate |
| `-system`     | empty (none)      | system prompt                       |
| `-stream`     | `false`           | print tokens as they arrive (SSE; word by word for providers without streaming) |
| `-timeout`    | `0` (no limit)    | give up after this long, e.g. `30s`, `2m` |
| `-hedge-delay` | `2s`             | with several providers: start the next one after this long without an answer (`0` = all at once) |

Flags go before the prompt:

```bash
gateway "What is a goroutine?"
gateway -model claude-haiku-5-5 -max-tokens 256 -system "Answer in one sentence." "What is a goroutine?"
gateway -stream -timeout 1m "Explain channels"
gateway -provider anthropic,echo -hedge-delay 2s "What is a goroutine?"   # hedged request
```

Errors go to stderr with exit code 1:

- `ANTHROPIC_API_KEY` not set: a hint on how to set it;
- 401 (`gateway.ErrUnauthorized`): invalid API key;
- 429 (`gateway.ErrRateLimited`): rate limit exceeded, wait and retry;
- other 4xx: request rejected;
- 5xx: provider unavailable;

each followed by the HTTP status, `error.type` and `error.message` from the API.

## Project layout

```
cmd/gateway/                     CLI entrypoint: wires config, provider and output
cmd/server/                      HTTP server entrypoint: flags, http.Server timeouts, graceful shutdown
cmd/gatewayctl/                  admin CLI: migrations, clients, API keys, usage
internal/auth/                   API key generation, hashing, extraction from requests
internal/httpapi/                HTTP API: POST /v1/messages (JSON and SSE), auth, request log, middleware
internal/logctx/                 log attributes carried in context.Context (request_id, client_id) + slog handler
internal/metrics/                Prometheus metrics: HTTP RED, time to first token, tokens and cost
internal/billing/                service layer: model allowlist, monthly budgets, cost, request log (no HTTP)
internal/pricing/                per-model prices (micro-USD), cost of a request; doubles as the model allowlist
internal/config/                 flags + environment -> Config
internal/gateway/                Provider interface, Request/Response, APIError and sentinel errors
internal/provider/anthropic/     Anthropic client implementing gateway.Provider
internal/provider/anthropic/api/ Messages API wire types
internal/provider/echo/          fake provider that echoes the prompt (tests, -provider=echo)
internal/provider/registry/      -provider names -> gateway.Provider, shared by both binaries
internal/hedge/                  hedged requests: a Provider that races several providers, first success wins
internal/ratelimit/              per-client token-bucket rate limiting, Provider middleware
internal/store/                  Postgres: clients, API keys (hashed), request log; pgx + goose migrations
internal/store/db/               code generated by sqlc from internal/store/queries.sql (do not edit)
internal/store/storetest/        integration-test helper: a migrated schema per test (testcontainers or TEST_DATABASE_URL)
internal/usage/                  per-client request and token counter, safe for concurrent use
docs/adr/                        architecture decision records (router, sqlc, key hashing, money, budgets, pagination)
docs/notes.md                    day-by-day learning notes
examples/fetchall/                learning experiment: concurrent fetch with goroutines + WaitGroup
examples/channels/               learning experiment: nil/open/closed channel behavior as tests
examples/crawler/                learning experiment: bounded-parallelism crawler on errgroup + context
examples/workerpool/             learning experiment: worker pool with graceful shutdown
```

`internal/gateway` is the consumer-side contract; everything under
`internal/provider/` implements it. Provider packages never import each other.

## HTTP server

Needs Postgres for API keys and the request log.

```bash
export DATABASE_URL='postgres://localhost:5432/llm_gateway?sslmode=disable'
go run ./cmd/gatewayctl migrate
go run ./cmd/gatewayctl create-client acme    # prints an lgw_... key once
go run ./cmd/server -provider echo            # or anthropic (needs ANTHROPIC_API_KEY)

curl -s localhost:8080/v1/messages -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $KEY" \
  -d '{"max_tokens": 64, "messages": [{"role": "user", "content": "hi"}]}'

go run ./cmd/gatewayctl usage -since 24h acme # requests, tokens, cost
```

`POST /v1/messages` needs an API key (`Authorization: Bearer lgw_...` or
`x-api-key`) and `Content-Type: application/json`. It takes `model` (optional,
defaults to `-model`; only models with a price are served), `max_tokens`,
`system`, `messages` (`role` + string `content`, last one from `user`) and
`stream`. With `"stream": true` the reply is server-sent events: `delta`
(`{"text": ...}`), then `done` (model, stop reason, usage), or `error` if the
provider fails mid-stream. Errors always look like
`{"error": {"type": "...", "message": "...", "fields": {...}}}`.
Every authenticated request is logged in Postgres with tokens and cost.

A client can read its own log with the same key:

```bash
curl -s localhost:8080/v1/usage -H "Authorization: Bearer $KEY"
# {"since":"2026-12-01T00:00:00Z","requests":3,"input_tokens":30,"output_tokens":60,
#  "cost_micro_usd":1500,"budget":{"monthly_micro_usd":25000000,"spent_micro_usd":1500,...}}
curl -s 'localhost:8080/v1/requests?limit=20' -H "Authorization: Bearer $KEY"
# {"data":[{"id":9,"request_id":"...","model":"...","status":200,...}],"next_cursor":"..."}
```

`/v1/usage` takes `since` (RFC 3339, default: start of this month, UTC);
`budget` is present only when the client has one. `/v1/requests` returns the
newest requests first, `limit` 1 to 100 (default 20); pass `next_cursor` back
as `cursor` for the next page, it is absent on the last one. Money is integer
micro-USD (millionths of a dollar).

Probes (no key): `GET /healthz` is liveness, `{"status":"ok"}` whenever the
process serves HTTP; `GET /readyz` is readiness, 503 when the database is
down or the server is draining for shutdown.

### Server configuration

Every flag has an environment variable; a flag wins over its variable.
Invalid values stop the server at startup, all reported at once.

| Flag | Variable | Default | |
|------|----------|---------|-|
| `-addr` | `GATEWAY_ADDR` | `127.0.0.1:8080` | `:8080` for all interfaces |
| `-database-url` | `DATABASE_URL` | (required) | Postgres URL |
| `-provider` | `GATEWAY_PROVIDER` | `anthropic` | `anthropic`, `echo`, or a comma-separated list to hedge |
| `-model` | `GATEWAY_MODEL` | `claude-opus-5-5` | model when a request has none |
| `-hedge-delay` | `GATEWAY_HEDGE_DELAY` | `2s` | start the next provider after this long |
| `-rate`, `-burst` | `GATEWAY_RATE`, `GATEWAY_BURST` | `1`, `10` | per-client requests/s and burst (`-rate 0` = off) |
| `-request-timeout` | `GATEWAY_REQUEST_TIMEOUT` | `2m` | bound for one request, streams included |
| `-shutdown-timeout` | `GATEWAY_SHUTDOWN_TIMEOUT` | `30s` | time in-flight requests get on shutdown |
| `-drain-delay` | `GATEWAY_DRAIN_DELAY` | `0` | fail `/readyz` this long before closing the listener (e.g. `5s` behind a load balancer) |
| `-log-level` | `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `-log-format` | `LOG_FORMAT` | `json` | `json` or `text` |
| `-admin-addr` | `GATEWAY_ADMIN_ADDR` | `127.0.0.1:9090` | `/metrics` and `/debug/pprof` (`""` = off) |
| | `GATEWAY_ADMIN_TOKEN` | | bearer token for the admin port; required when it isn't loopback |
| | `ANTHROPIC_API_KEY` | | environment only, never a flag |

Logs are structured (`log/slog`); every line written while serving a request
carries its `request_id`, and `client_id` once the key is checked.

### Metrics and profiling

The admin port (`-admin-addr`, loopback by default) serves Prometheus metrics
at `/metrics` and `net/http/pprof` at `/debug/pprof/`; the public port serves
neither.

| Metric | Labels | |
|--------|--------|-|
| `gateway_http_requests_total` | `route`, `method`, `code` | rate and errors |
| `gateway_http_request_duration_seconds` | `route`, `method` | latency histogram, streams included |
| `gateway_http_in_flight_requests` | | |
| `gateway_streams_active` | | open SSE streams |
| `gateway_stream_first_token_seconds` | `model` | time to first token |
| `gateway_tokens_total` | `model`, `direction` | billed tokens |
| `gateway_cost_micro_usd_total` | `model` | billed cost |

plus the Go runtime and process collectors (`go_goroutines`, GC, memory).
`route` is the mux pattern (`POST /v1/messages`), never the raw path.

```bash
go tool pprof http://127.0.0.1:9090/debug/pprof/heap
```

`gatewayctl` commands: `migrate`, `create-client NAME`, `create-key CLIENT`,
`revoke-key KEY_ID`, `set-budget CLIENT USD|none`, `usage [-since 24h] CLIENT`.

A client with a monthly budget (`gatewayctl set-budget acme 25`) gets
`402 budget_exceeded` once its spend this calendar month (UTC) reaches it. The
cap is soft: requests already running when it is reached still finish.

## Design decisions

The non-obvious choices (standard library router, sqlc instead of an ORM,
SHA-256 for API keys, money as integer micro-USD, soft budgets, keyset
pagination) are written up as ADRs in [`docs/adr`](docs/adr/README.md).

## Development

```bash
go test -race -cover ./...        # unit tests (httptest fake server, no API key needed)
                                  # database tests use Docker (testcontainers) or TEST_DATABASE_URL;
                                  # without either they are skipped locally
go generate ./internal/store      # regenerate internal/store/db after editing queries.sql (needs sqlc)
golangci-lint run                 # config in .golangci.yml
go test -fuzz=FuzzDecodeResponse -fuzztime=30s ./internal/provider/anthropic
```

CI (GitHub Actions) runs `go vet`, golangci-lint, `sqlc diff`, tests with
`-race` (Postgres in Docker) and a short fuzz pass (Anthropic response
parsing, the HTTP handler, dollar parsing) on every push.

## License

MIT

