package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/elsant/llm-gateway/internal/auth"
	"github.com/elsant/llm-gateway/internal/ratelimit"
	"github.com/elsant/llm-gateway/internal/store"
	"github.com/elsant/llm-gateway/internal/store/storetest"
)

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

var withDB = env(map[string]string{envDatabaseURL: "postgres://localhost/x"})

func TestLoadConfig(t *testing.T) {
	cfg, err := loadConfig([]string{"-addr", "127.0.0.1:9", "-provider", "echo", "-request-timeout", "5s"}, withDB, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.addr != "127.0.0.1:9" || cfg.providers != "echo" || cfg.databaseURL != "postgres://localhost/x" ||
		cfg.requestTimeout != 5*time.Second || cfg.shutdownTimeout != 30*time.Second || cfg.rate != 1 || cfg.burst != 10 {
		t.Errorf("cfg = %+v", cfg)
	}

	for _, args := range [][]string{
		{"extra"},
		{"-request-timeout", "0"},
		{"-shutdown-timeout", "-1s"},
		{"-rate", "-1"},
		{"-rate", "2", "-burst", "0"},
		{"-nope"},
	} {
		if _, err := loadConfig(args, withDB, io.Discard); err == nil {
			t.Errorf("loadConfig(%q) succeeded, want an error", args)
		}
	}
	if _, err := loadConfig(nil, env(nil), io.Discard); err == nil || !strings.Contains(err.Error(), "database-url") {
		t.Errorf("no database URL: err = %v", err)
	}
	if _, err := loadConfig([]string{"-h"}, withDB, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: err = %v, want flag.ErrHelp", err)
	}
}

func TestNewProvider(t *testing.T) {
	p, err := newProvider(config{providers: "echo", rate: 1, burst: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(*ratelimit.Provider); !ok {
		t.Errorf("provider = %T, want rate limited", p)
	}
	if p, _ := newProvider(config{providers: "echo"}); p == nil {
		t.Error("rate 0: no provider")
	} else if _, limited := p.(*ratelimit.Provider); limited {
		t.Error("rate 0 must disable limiting")
	}
	if _, err := newProvider(config{providers: "openai"}); err == nil || !strings.Contains(err.Error(), "unknown -provider") {
		t.Errorf("err = %v", err)
	}
}

func TestRun_ServesAndShutsDown(t *testing.T) {
	dbURL := storetest.NewURL(t)
	key := auth.NewKey()
	st, err := store.Open(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := st.CreateClientWithKey(context.Background(), "acme", key.Display, key.Hash)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan string, 1)
	errc := make(chan error, 1)
	go func() {
		errc <- run(ctx, []string{"-addr", "127.0.0.1:0", "-provider", "echo", "-database-url", dbURL}, env(nil),
			slog.New(slog.DiscardHandler), func(addr string) { addrc <- addr })
	}()

	var addr string
	select {
	case addr = <-addrc:
	case runErr := <-errc:
		t.Fatalf("run exited early: %v", runErr)
	}

	post := func(apiKey string) (int, string) {
		t.Helper()
		body := `{"model": "echo", "max_tokens": 8, "messages": [{"role": "user", "content": "ping"}]}`
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		defer func() { _ = resp.Body.Close() }()
		got, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(got)
	}

	if status, body := post(key.Plain); status != http.StatusOK || !strings.Contains(body, `"content":"ping"`) {
		t.Errorf("with key: %d %s", status, body)
	}
	if status, _ := post(auth.NewKey().Plain); status != http.StatusUnauthorized {
		t.Errorf("unknown key: %d, want 401", status)
	}

	// The client's own view of the log. The row is inserted after the
	// response is flushed, so it may take a moment to appear.
	var usageBody string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/usage", nil)
		req.Header.Set("Authorization", "Bearer "+key.Plain)
		resp, getErr := http.DefaultClient.Do(req)
		if getErr != nil {
			t.Fatal(getErr)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if usageBody = string(b); strings.Contains(usageBody, `"requests":1`) {
			break
		}
	}
	if !strings.Contains(usageBody, `"requests":1`) {
		t.Errorf("GET /v1/usage = %s, want one request", usageBody)
	}

	cancel() // what SIGTERM does in main
	select {
	case runErr := <-errc:
		if runErr != nil {
			t.Errorf("run = %v, want nil after a graceful shutdown", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after ctx was canceled")
	}
	if resp, getErr := http.Get("http://" + addr + "/healthz"); getErr == nil {
		_ = resp.Body.Close()
		t.Error("server still accepts connections after shutdown")
	}

	// The successful request is in the log; the 401 is not (no client).
	rows, err := st.Requests(context.Background(), c.ID, store.Cursor{}, 10)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != 200 || rows[0].Model != "echo" || rows[0].InputTokens != 1 {
		t.Errorf("request log = %+v, want one 200 row for echo", rows)
	}
}
