// Command server runs the gateway's HTTP API.
//
// Usage:
//
//	server -database-url postgres://... [-addr 127.0.0.1:8080] [-provider anthropic|echo[,...]]
//
// Every request to /v1/messages needs an API key (create one with
// gatewayctl). The anthropic provider reads its key from ANTHROPIC_API_KEY,
// the database URL may come from DATABASE_URL. SIGINT or SIGTERM starts a
// graceful shutdown.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/httpapi"
	"github.com/elsant/llm-gateway/internal/pricing"
	"github.com/elsant/llm-gateway/internal/provider/registry"
	"github.com/elsant/llm-gateway/internal/ratelimit"
	"github.com/elsant/llm-gateway/internal/store"
)

// envDatabaseURL is the fallback for -database-url.
const envDatabaseURL = "DATABASE_URL"

func main() {
	// SIGTERM is what Docker and Kubernetes send; SIGINT is Ctrl+C.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	err := run(ctx, os.Args[1:], os.Getenv, logger, nil)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		logger.Error("server failed", "err", err)
		os.Exit(1)
	}
}

// config is everything the server needs, from flags and the environment.
type config struct {
	addr            string
	databaseURL     string
	providers       string
	model           string
	hedgeDelay      time.Duration
	rate            float64
	burst           int
	requestTimeout  time.Duration
	shutdownTimeout time.Duration
	anthropicAPIKey string
}

func loadConfig(args []string, getenv func(string) string, output io.Writer) (config, error) {
	cfg := config{anthropicAPIKey: getenv(registry.EnvAnthropicAPIKey)}
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&cfg.addr, "addr", "127.0.0.1:8080", "listen address (\":8080\" for all interfaces)")
	fs.StringVar(&cfg.databaseURL, "database-url", getenv(envDatabaseURL), "Postgres URL (default $"+envDatabaseURL+")")
	fs.StringVar(&cfg.providers, "provider", "anthropic", "provider: anthropic or echo; a comma-separated list hedges across them")
	fs.StringVar(&cfg.model, "model", "claude-opus-5-5", "model used when a request has none")
	fs.DurationVar(&cfg.hedgeDelay, "hedge-delay", 2*time.Second, "with several providers: start the next one after this long")
	fs.Float64Var(&cfg.rate, "rate", 1, "requests per second per client, sustained (0 = no limit)")
	fs.IntVar(&cfg.burst, "burst", 10, "requests a client may make at once before -rate applies")
	fs.DurationVar(&cfg.requestTimeout, "request-timeout", 2*time.Minute, "upper bound for one request to the provider, streaming included")
	fs.DurationVar(&cfg.shutdownTimeout, "shutdown-timeout", 30*time.Second, "how long in-flight requests get to finish on shutdown")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	switch {
	case fs.NArg() > 0:
		return config{}, fmt.Errorf("unexpected arguments: %q", fs.Args())
	case cfg.databaseURL == "":
		return config{}, errors.New("-database-url or " + envDatabaseURL + " is required (API keys and the request log live there)")
	case cfg.requestTimeout <= 0 || cfg.shutdownTimeout <= 0:
		return config{}, errors.New("-request-timeout and -shutdown-timeout must be positive")
	case cfg.rate < 0 || (cfg.rate > 0 && cfg.burst < 1):
		return config{}, errors.New("-rate must not be negative, and -burst must be at least 1 when -rate is set")
	}
	return cfg, nil
}

// run serves until ctx is done, then shuts down gracefully. ready, if not
// nil, receives the listening address (tests listen on ":0").
func run(ctx context.Context, args []string, getenv func(string) string, logger *slog.Logger, ready func(addr string)) error {
	cfg, err := loadConfig(args, getenv, os.Stderr)
	if err != nil {
		return err
	}
	provider, err := newProvider(cfg)
	if err != nil {
		return err
	}

	st, err := store.Open(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer st.Close() // after Shutdown below: in-flight requests still log

	api := &httpapi.Server{
		Provider:     provider,
		Keys:         st,
		Billing:      &billing.Service{Prices: pricing.Default, Store: st, Logger: logger},
		History:      st,
		Health:       st.Ping,
		DefaultModel: cfg.model,
		Logger:       logger,
	}
	srv := &http.Server{
		Handler: withTimeout(api.Handler(), cfg.requestTimeout),
		// Slowloris protection: a client must send its headers quickly.
		ReadHeaderTimeout: 5 * time.Second,
		// Whole request body; prompts are small.
		ReadTimeout: 30 * time.Second,
		// Keep-alive connections that sit idle are closed after this.
		IdleTimeout: 2 * time.Minute,
		// No WriteTimeout: it is a deadline for the whole response, and an
		// SSE stream legitimately lasts minutes. The per-request bound is
		// the context timeout in withTimeout instead.
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return err
	}
	logger.Info("listening", "addr", ln.Addr().String(), "provider", cfg.providers)
	if ready != nil {
		ready(ln.Addr().String())
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return err // Serve never returns nil; this is a real failure
	case <-ctx.Done():
	}

	// Shutdown closes the listener, then waits for active requests to
	// finish. It does not cancel them: a long stream would hold it until
	// shutdownTimeout. Close then drops the connections, which cancels the
	// requests' contexts, so the provider calls stop too.
	logger.Info("shutting down", "timeout", cfg.shutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("graceful shutdown timed out, closing connections", "err", err)
		_ = srv.Close()
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	logger.Info("stopped")
	return nil
}

// newProvider builds the provider chain: the -provider list (hedged if
// several), behind a per-client rate limiter unless -rate is 0.
func newProvider(cfg config) (gateway.Provider, error) {
	var names []string
	for n := range strings.SplitSeq(cfg.providers, ",") {
		names = append(names, strings.TrimSpace(n))
	}
	p, err := registry.New(names, registry.Options{AnthropicAPIKey: cfg.anthropicAPIKey, HedgeDelay: cfg.hedgeDelay})
	if err != nil || cfg.rate == 0 {
		return p, err
	}
	// Limiting goes in front of the hedge, not behind it: one client
	// request is one token, however many providers it fans out to.
	return &ratelimit.Provider{Next: p, Limiter: &ratelimit.Limiter{Rate: cfg.rate, Burst: cfg.burst}}, nil
}

// withTimeout bounds each request's context. http.TimeoutHandler would
// buffer the whole response, which breaks streaming.
func withTimeout(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}
