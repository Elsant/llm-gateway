// Command server runs the gateway's HTTP API.
//
// Usage:
//
//	server [-addr :8080] [-provider anthropic|echo[,...]] [-model ID]
//
// The anthropic provider reads its key from ANTHROPIC_API_KEY. SIGINT or
// SIGTERM starts a graceful shutdown.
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

	"github.com/elsant/llm-gateway/internal/httpapi"
	"github.com/elsant/llm-gateway/internal/provider/registry"
)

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
	providers       string
	model           string
	hedgeDelay      time.Duration
	requestTimeout  time.Duration
	shutdownTimeout time.Duration
	anthropicAPIKey string
}

func loadConfig(args []string, getenv func(string) string, output io.Writer) (config, error) {
	cfg := config{anthropicAPIKey: getenv(registry.EnvAnthropicAPIKey)}
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(output)
	// Loopback by default: until API keys land, anyone who can reach the
	// port spends the gateway's provider key.
	fs.StringVar(&cfg.addr, "addr", "127.0.0.1:8080", "listen address (\":8080\" for all interfaces)")
	fs.StringVar(&cfg.providers, "provider", "anthropic", "provider: anthropic or echo; a comma-separated list hedges across them")
	fs.StringVar(&cfg.model, "model", "claude-opus-5-5", "model used when a request has none")
	fs.DurationVar(&cfg.hedgeDelay, "hedge-delay", 2*time.Second, "with several providers: start the next one after this long")
	fs.DurationVar(&cfg.requestTimeout, "request-timeout", 2*time.Minute, "upper bound for one request to the provider, streaming included")
	fs.DurationVar(&cfg.shutdownTimeout, "shutdown-timeout", 30*time.Second, "how long in-flight requests get to finish on shutdown")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected arguments: %q", fs.Args())
	}
	if cfg.requestTimeout <= 0 || cfg.shutdownTimeout <= 0 {
		return config{}, errors.New("-request-timeout and -shutdown-timeout must be positive")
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
	var names []string
	for n := range strings.SplitSeq(cfg.providers, ",") {
		names = append(names, strings.TrimSpace(n))
	}
	provider, err := registry.New(names, registry.Options{AnthropicAPIKey: cfg.anthropicAPIKey, HedgeDelay: cfg.hedgeDelay})
	if err != nil {
		return err
	}

	api := &httpapi.Server{Provider: provider, DefaultModel: cfg.model, Logger: logger}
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
		// the context timeout below instead.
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

// withTimeout bounds each request's context. http.TimeoutHandler would
// buffer the whole response, which breaks streaming.
func withTimeout(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}
