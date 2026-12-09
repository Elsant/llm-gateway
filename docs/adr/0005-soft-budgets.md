# 0005. Monthly budgets are a soft cap checked before the request

Date: 2026-12-09 (decided on day 25). Status: accepted.

## Context
Clients can have a monthly spending cap. The cost of a request is known only
after the provider answers (output length isn't known in advance).

## Decision
Before calling the provider, sum the client's cost since the start of the
calendar month (UTC) and refuse with `402 budget_exceeded` if it has reached
the budget. A failed check refuses too (500), and so does a server wired
without a store for a client with a budget: fail closed.

## Consequences
- Requests already in flight when the budget runs out finish, so spend can
  overshoot by what a client's concurrent requests cost. The per-client rate
  limit bounds that. `budget.remaining` in the API is clamped at 0.
- One indexed sum per request for clients with a budget (index-only scan
  thanks to `INCLUDE (cost_micro_usd)`); none for clients without one.
  Grows with the month's request count; a running counter or a rollup by a
  background worker is the next step when profiling says so.
- Rejected alternative: a hard cap, reserving the worst case (`max_tokens`
  at the output price) before the call and settling after. Exact, but needs
  a ledger with holds and makes large `max_tokens` requests fail early even
  when they'd be cheap. Too much for a monthly budget.
