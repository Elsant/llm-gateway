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
)

func noEnv(string) string { return "" }

func TestLoadConfig(t *testing.T) {
	cfg, err := loadConfig([]string{"-addr", "127.0.0.1:9", "-provider", "echo", "-request-timeout", "5s"}, noEnv, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.addr != "127.0.0.1:9" || cfg.providers != "echo" || cfg.requestTimeout != 5*time.Second || cfg.shutdownTimeout != 30*time.Second {
		t.Errorf("cfg = %+v", cfg)
	}

	for _, args := range [][]string{
		{"extra"},
		{"-request-timeout", "0"},
		{"-shutdown-timeout", "-1s"},
		{"-nope"},
	} {
		if _, err := loadConfig(args, noEnv, io.Discard); err == nil {
			t.Errorf("loadConfig(%q) succeeded, want an error", args)
		}
	}
	if _, err := loadConfig([]string{"-h"}, noEnv, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: err = %v, want flag.ErrHelp", err)
	}
}

func TestRun_UnknownProvider(t *testing.T) {
	err := run(context.Background(), []string{"-provider", "openai"}, noEnv, slog.New(slog.DiscardHandler), nil)
	if err == nil || !strings.Contains(err.Error(), "unknown -provider") {
		t.Errorf("err = %v", err)
	}
}

func TestRun_ServesAndShutsDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	addrc := make(chan string, 1)
	errc := make(chan error, 1)
	go func() {
		errc <- run(ctx, []string{"-addr", "127.0.0.1:0", "-provider", "echo"}, noEnv,
			slog.New(slog.DiscardHandler), func(addr string) { addrc <- addr })
	}()

	var addr string
	select {
	case addr = <-addrc:
	case err := <-errc:
		t.Fatalf("run exited early: %v", err)
	}

	body := `{"max_tokens": 8, "messages": [{"role": "user", "content": "ping"}]}`
	resp, err := http.Post("http://"+addr+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), `"content":"ping"`) {
		t.Errorf("POST /v1/messages: %d %s", resp.StatusCode, got)
	}

	cancel() // what SIGTERM does in main
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("run = %v, want nil after a graceful shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after ctx was canceled")
	}
	if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
		_ = resp.Body.Close()
		t.Error("server still accepts connections after shutdown")
	}
}
