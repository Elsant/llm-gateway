# 0003. API keys stored as SHA-256, not bcrypt

Date: 2026-12-09 (decided on day 24). Status: accepted.

## Context
Every request authenticates with an API key. A leaked `api_keys` table must
not yield usable keys. Passwords are stored with slow hashes (bcrypt,
argon2), and that is the reflex here too.

## Decision
Keys are `lgw_` + 32 random bytes (base64url). Only `sha256(key)` is stored,
`UNIQUE`, and looked up with `WHERE hash = $1`. A short display prefix is
kept for listings. The full key is shown once, at creation.

## Consequences
- Slow hashes exist to make guessing low-entropy secrets expensive. A key
  with 256 random bits can't be guessed at any hash speed, so SHA-256 loses
  nothing there.
- A deterministic hash allows one indexed lookup per request. bcrypt is
  salted, so it would need the key ID inside the token plus a ~50 ms compare
  on every request.
- No constant-time comparison needed: the lookup is by hash, and an attacker
  can't steer a hash toward a stored one.
- The `lgw_` prefix lets secret scanners recognize a leaked key, and lets the
  server reject malformed keys without a database round trip.
