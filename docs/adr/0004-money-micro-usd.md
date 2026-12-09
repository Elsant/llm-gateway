# 0004. Money as int64 micro-USD

Date: 2026-12-09 (decided on day 23). Status: accepted.

## Context
Prices are quoted in USD per million tokens, so a single request can cost a
fraction of a cent. Costs are summed per client and compared with budgets.

## Decision
All money is `int64` millionths of a dollar: prices in the table
(`$4/MTok` = `4_000_000` micro-USD per MTok), `requests.cost_micro_usd`
(`bigint`), budgets, API responses. Cost is rounded **up** to a whole
micro-dollar. Dollar amounts typed by a human are parsed as decimal text
(`pricing.ParseUSD`), never through `float64`.

## Consequences
- Exact sums and comparisons; no float drift (`0.1` has no exact binary
  form). Even 10^7 tokens at $100/MTok is 10^15, far inside int64.
- One micro-dollar is the resolution: the cheapest token today costs a tenth
  of one (Haiku input, $0.10/MTok), so per-request costs round up by at most
  one micro-dollar. Accepted.
- API clients get integers and format them themselves.
- `numeric` in Postgres would also be exact, but slower and mapped to a
  decimal type in Go; not needed at this resolution.
