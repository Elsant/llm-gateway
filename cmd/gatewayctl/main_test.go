package main

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elsant/llm-gateway/internal/auth"
	"github.com/elsant/llm-gateway/internal/store"
	"github.com/elsant/llm-gateway/internal/store/storetest"
)

func ctl(t *testing.T, dbURL string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	getenv := func(k string) string {
		if k == "DATABASE_URL" {
			return dbURL
		}
		return ""
	}
	code = run(context.Background(), args, getenv, &out, &errOut)
	return code, out.String(), errOut.String()
}

var keyRe = regexp.MustCompile(`lgw_[A-Za-z0-9_-]{43}`)

func TestUsageErrors(t *testing.T) {
	if code, _, stderr := ctl(t, "postgres://x"); code != 2 || !strings.Contains(stderr, "usage:") {
		t.Errorf("no command: %d %q", code, stderr)
	}
	if code, _, stderr := ctl(t, "", "migrate"); code != 2 || !strings.Contains(stderr, "DATABASE_URL") {
		t.Errorf("no database: %d %q", code, stderr)
	}
	if code, _, _ := ctl(t, "postgres://x", "-h"); code != 0 {
		t.Errorf("-h: %d", code)
	}
}

func TestKeyLifecycle(t *testing.T) {
	dbURL := storetest.NewURL(t)

	code, out, stderr := ctl(t, dbURL, "create-client", "acme")
	if code != 0 {
		t.Fatalf("create-client: %d %s", code, stderr)
	}
	key := keyRe.FindString(out)
	if key == "" {
		t.Fatalf("no key printed:\n%s", out)
	}

	st, err := store.Open(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	owner, err := st.ActiveKeyByHash(context.Background(), auth.Hash(key))
	if err != nil || owner.ClientName != "acme" {
		t.Fatalf("printed key does not authenticate: %+v, %v", owner, err)
	}

	if c, _, stderr := ctl(t, dbURL, "create-client", "acme"); c != 1 || !strings.Contains(stderr, "already exists") {
		t.Errorf("duplicate client: %d %q", c, stderr)
	}
	code, out, _ = ctl(t, dbURL, "create-key", "acme")
	if second := keyRe.FindString(out); code != 0 || second == "" || second == key {
		t.Errorf("create-key: %d %q", code, out)
	}
	if c, _, stderr := ctl(t, dbURL, "create-key", "nobody"); c != 1 || !strings.Contains(stderr, `no client "nobody"`) {
		t.Errorf("create-key for unknown client: %d %q", c, stderr)
	}

	id := strings.TrimSpace(strings.Split(strings.Split(ctlOut(t, dbURL, "create-key", "acme"), "key id ")[1], ":")[0])
	if c, o, stderr := ctl(t, dbURL, "revoke-key", id); c != 0 || !strings.Contains(o, "revoked") {
		t.Errorf("revoke-key %s: %d %q %q", id, c, o, stderr)
	}
	if c, _, stderr := ctl(t, dbURL, "revoke-key", id); c != 1 || !strings.Contains(stderr, "no active key") {
		t.Errorf("revoke twice: %d %q", c, stderr)
	}
	if c, _, _ := ctl(t, dbURL, "revoke-key", "abc"); c != 2 {
		t.Errorf("revoke-key abc: %d, want usage error", c)
	}

	// usage sums the request log.
	if err := st.LogRequest(context.Background(), store.RequestLog{
		ClientID: owner.ClientID, RequestID: "r", Model: "claude-opus-5-5", Status: 200,
		InputTokens: 1000, OutputTokens: 500, CostMicroUSD: 14_000, Duration: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	code, out, _ = ctl(t, dbURL, "usage", "-since", "1h", "acme")
	if code != 0 || !strings.Contains(out, "requests      1") || !strings.Contains(out, "$0.014000") {
		t.Errorf("usage: %d\n%s", code, out)
	}
}

func ctlOut(t *testing.T, dbURL string, args ...string) string {
	t.Helper()
	code, out, stderr := ctl(t, dbURL, args...)
	if code != 0 {
		t.Fatalf("%v: %d %s", args, code, stderr)
	}
	return out
}

func TestMigrateCommand(t *testing.T) {
	if code, out, stderr := ctl(t, storetest.NewURL(t), "migrate"); code != 0 || !strings.Contains(out, "applied") {
		t.Errorf("migrate on a migrated schema: %d %q %q", code, out, stderr)
	}
}

func TestSetBudget(t *testing.T) {
	dbURL := storetest.NewURL(t)
	ctlOut(t, dbURL, "create-client", "acme")

	if out := ctlOut(t, dbURL, "set-budget", "acme", "25.5"); !strings.Contains(out, "$25.500000") {
		t.Errorf("set-budget: %q", out)
	}
	if out := ctlOut(t, dbURL, "usage", "acme"); !strings.Contains(out, "budget        $25.500000 per month, $0.000000 spent") {
		t.Errorf("usage with a budget:\n%s", out)
	}
	if out := ctlOut(t, dbURL, "set-budget", "acme", "none"); !strings.Contains(out, "no monthly budget") {
		t.Errorf("set-budget none: %q", out)
	}
	if out := ctlOut(t, dbURL, "usage", "acme"); strings.Contains(out, "budget") {
		t.Errorf("budget still shown after removal:\n%s", out)
	}
	if c, _, stderr := ctl(t, dbURL, "set-budget", "acme", "-5"); c != 2 || !strings.Contains(stderr, "non-negative") {
		t.Errorf("negative budget: %d %q", c, stderr)
	}
	if c, _, stderr := ctl(t, dbURL, "set-budget", "nobody", "5"); c != 1 || !strings.Contains(stderr, `no client "nobody"`) {
		t.Errorf("unknown client: %d %q", c, stderr)
	}
}
