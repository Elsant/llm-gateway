package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/elsant/llm-gateway/internal/metrics"
)

func TestAdmin_Token(t *testing.T) {
	h := adminHandler(metrics.New(), "s3cret")
	for header, want := range map[string]int{
		"":              http.StatusUnauthorized,
		"Bearer nope":   http.StatusUnauthorized,
		"s3cret":        http.StatusUnauthorized, // no scheme
		"Bearer s3cret": http.StatusOK,
	} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Authorization %q: %d, want %d", header, rec.Code, want)
		}
	}
}

func TestAdmin_NoTokenOnLoopback(t *testing.T) {
	rec := httptest.NewRecorder()
	adminHandler(metrics.New(), "").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "goroutine") {
		t.Errorf("pprof index: %d", rec.Code)
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:9090": true, "localhost:9090": true, "[::1]:9090": true,
		":9090": false, "0.0.0.0:9090": false, "[::]:9090": false, "10.0.0.5:9090": false, "nonsense": false,
	} {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestLoadConfig_PublicAdminNeedsToken(t *testing.T) {
	vars := map[string]string{envDatabaseURL: "postgres://db/x"}
	if _, err := loadConfig([]string{"-admin-addr", ":9090"}, envOf(vars), io.Discard); err == nil || !strings.Contains(err.Error(), envAdminToken) {
		t.Errorf("public admin without a token: err = %v", err)
	}
	vars[envAdminToken] = "s3cret"
	if cfg, err := loadConfig([]string{"-admin-addr", ":9090"}, envOf(vars), io.Discard); err != nil || cfg.adminToken != "s3cret" {
		t.Errorf("with a token: %+v, %v", cfg, err)
	}
	if _, err := loadConfig([]string{"-admin-addr", ""}, envOf(map[string]string{envDatabaseURL: "x"}), io.Discard); err != nil {
		t.Errorf("admin off: %v", err)
	}
}
