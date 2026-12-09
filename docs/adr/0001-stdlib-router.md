# 0001. Standard library router, no third-party framework

Date: 2026-12-09 (decided on day 22). Status: accepted.

## Context
The gateway has a handful of routes (`POST /v1/messages`, two GETs for a
client's log, `/healthz`). Since Go 1.22 `http.ServeMux` matches methods and
path wildcards (`"GET /items/{id}"`). The usual alternatives are chi (a thin
router on `net/http` types) and Gin/Echo (frameworks with their own context
type).

## Decision
`http.ServeMux` with middleware as `func(http.Handler) http.Handler`, composed
by a 10-line `chain`. Catch-all routes (`"/v1/messages"` without a method,
`"/"`) keep 404 and 405 in the API's JSON error shape, since the mux's own
are plain text.

## Consequences
- No dependency; handlers are plain `http.Handler`, testable with
  `httptest`, and any `net/http` middleware fits.
- No route groups or per-group middleware: `authenticate` is applied per
  route. Fine at this size; chi would become worth it with dozens of routes
  and nested groups, and migrating is cheap because chi uses the same types.
- Gin's `*gin.Context` would tie every handler to the framework.
