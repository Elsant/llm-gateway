// Package auth creates and checks the gateway's API keys.
//
// A key is "lgw_" + 43 characters of base64url (32 random bytes). Only its
// SHA-256 is stored. A slow password hash (bcrypt, argon2) is unnecessary
// here: those make guessing a *low-entropy* password expensive, and 256
// random bits can't be guessed at any speed. SHA-256 also allows the
// lookup by hash with a unique index, so checking a key is one indexed
// query, not a scan over every stored hash.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
)

// Prefix starts every key, so a leaked key is recognizable (secret
// scanners match on such prefixes) and can't be confused with a provider's.
const Prefix = "lgw_"

// displayLen is how much of a key is kept in clear for listings and logs:
// the prefix plus 8 characters, 48 bits — enough to tell keys apart, far
// too little to help guessing the rest.
const displayLen = len(Prefix) + 8

// Key is a newly generated key. Plain is shown to the user exactly once.
type Key struct {
	Plain   string
	Display string // first characters, safe to store and log
	Hash    []byte // SHA-256 of Plain, what the database keeps
}

// NewKey returns a fresh random key.
func NewKey() Key {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error (Go 1.24+)
	plain := Prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return Key{Plain: plain, Display: plain[:displayLen], Hash: Hash(plain)}
}

// Hash returns the SHA-256 of a key as stored in api_keys.hash.
func Hash(plain string) []byte {
	h := sha256.Sum256([]byte(plain))
	return h[:]
}

// FromRequest extracts the key from "Authorization: Bearer <key>" or, as
// Anthropic's own API does, "x-api-key: <key>". ok is false if neither is
// present or the value doesn't look like one of our keys (a quick 401
// without a database round trip).
func FromRequest(r *http.Request) (key string, ok bool) {
	key = r.Header.Get("X-Api-Key")
	if key == "" {
		scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
		if found && strings.EqualFold(scheme, "Bearer") {
			key = strings.TrimSpace(token)
		}
	}
	if !strings.HasPrefix(key, Prefix) || len(key) != len(Prefix)+43 {
		return "", false
	}
	return key, true
}
