# 0006. Keyset pagination with opaque cursors

Date: 2026-12-09 (decided on day 27). Status: accepted.

## Context
`GET /v1/requests` lists a client's request log, newest first. The log only
grows, and rows are added while clients read it.

## Decision
Pages are "rows older than the last one seen", keyed on `(created_at, id)`.
The position is handed to clients as an opaque `next_cursor`
(base64url of `"<unix µs>.<id>"`); `limit` is 1 to 100. One extra row is
fetched to know whether a next page exists.

## Consequences
- Every page costs one index range scan, however deep; OFFSET would read
  and discard all earlier rows.
- Stable under inserts: no duplicates or gaps when rows are logged mid-read.
- No total count and no "jump to page N". A request log doesn't need them.
- Opaque cursors leave room to change the format. They aren't signed: the
  query is always scoped to the caller's client ID, so a forged cursor can
  only reach the caller's own rows.
