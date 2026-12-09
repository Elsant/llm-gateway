// Command server runs the gateway's HTTP API.
//
// Usage:
//
//	server [-addr 127.0.0.1:8080] [-provider anthropic|echo[,...]] [flags]
//
// Every flag can also be set through an environment variable (see -h); a
// flag wins over its variable. That is how a container is configured. The
// anthropic provider reads its key from ANTHROPIC_API_KEY only, never from
// a flag (flags show up in ps and shell history). Invalid settings stop the
// server at startup, all reported at once.
//
// Every request to /v1/messages needs an API key (create one with
// gatewayctl). SIGINT or SIGTERM starts a graceful shutdown.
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/elsant/llm-gateway/internal/billing"
	"github.com/elsant/llm-gateway/internal/gateway"
	"github.com/elsant/llm-gateway/internal/httpapi"
	"github.com/elsant/llm-gateway/internal/logctx"
	"github.com/elsant/llm-gateway/internal/metrics"
	"github.com/elsant/llm-gateway/internal/pricing"
	"github.com/elsant/llm-gateway/internal/provider/registry"
	"github.com/elsant/llm-gateway/internal/ratelimit"
	"github.com/elsant/llm-gateway/internal/store"
)

// envDatabaseURL is the conventional name, kept without the GATEWAY_ prefix.
const envDatabaseURL = "DATABASE_URL"

func main() {
	// SIGTERM is what Docker and Kubernetes send; SIGINT is Ctrl+C.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stderr, nil)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		// The configured logger may not exist yet (bad config): plain JSON.
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("server failed", "err", err)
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
	drainDelay      time.Duration
	logLevel        slog.Level
	logFormat       string
	adminAddr       string
	adminToken      string
	anthropicAPIKey string
}

// env reads defaults from the environment, collecting every malformed value
// instead of stopping at the first: fixing a deployment one error per
// restart is slow.
type env struct {
	getenv func(string) string
	errs   []error
}

func (e *env) str(name, def string) string {
	if v := e.getenv(name); v != "" {
		return v
	}
	return def
}

// parse reads name with parseFn; def if unset, def and an error if malformed.
func parse[T any](e *env, name string, def T, parseFn func(string) (T, error)) T {
	v := e.getenv(name)
	if v == "" {
		return def
	}
	got, err := parseFn(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s=%q: %w", name, v, err))
		return def
	}
	return got
}

func parseFloat(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

func parseLevel(s string) (slog.Level, error) {
	var l slog.Level
	err := l.UnmarshalText([]byte(s)) // debug, info, warn, error, or e.g. "info+2"
	return l, err
}

func loadConfig(args []string, getenv func(string) string, output io.Writer) (config, error) {
	e := &env{getenv: getenv}
	cfg := config{anthropicAPIKey: getenv(registry.EnvAnthropicAPIKey), adminToken: getenv(envAdminToken)}
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(output)
	usage := func(text, envName string) string { return text + " (env " + envName + ")" }

	fs.StringVar(&cfg.addr, "addr", e.str("GATEWAY_ADDR", "127.0.0.1:8080"),
		usage(`listen address; ":8080" for all interfaces`, "GATEWAY_ADDR"))
	fs.StringVar(&cfg.databaseURL, "database-url", e.str(envDatabaseURL, ""),
		usage("Postgres URL", envDatabaseURL))
	fs.StringVar(&cfg.providers, "provider", e.str("GATEWAY_PROVIDER", "anthropic"),
		usage("provider: anthropic or echo; a comma-separated list hedges across them", "GATEWAY_PROVIDER"))
	fs.StringVar(&cfg.model, "model", e.str("GATEWAY_MODEL", "claude-opus-5-5"),
		usage("model used when a request has none", "GATEWAY_MODEL"))
	fs.DurationVar(&cfg.hedgeDelay, "hedge-delay", parse(e, "GATEWAY_HEDGE_DELAY", 2*time.Second, time.ParseDuration),
		usage("with several providers: start the next one after this long", "GATEWAY_HEDGE_DELAY"))
	fs.Float64Var(&cfg.rate, "rate", parse(e, "GATEWAY_RATE", 1.0, parseFloat),
		usage("requests per second per client, sustained (0 = no limit)", "GATEWAY_RATE"))
	fs.IntVar(&cfg.burst, "burst", parse(e, "GATEWAY_BURST", 10, strconv.Atoi),
		usage("requests a client may make at once before -rate applies", "GATEWAY_BURST"))
	fs.DurationVar(&cfg.requestTimeout, "request-timeout", parse(e, "GATEWAY_REQUEST_TIMEOUT", 2*time.Minute, time.ParseDuration),
		usage("upper bound for one request to the provider, streaming included", "GATEWAY_REQUEST_TIMEOUT"))
	fs.DurationVar(&cfg.shutdownTimeout, "shutdown-timeout", parse(e, "GATEWAY_SHUTDOWN_TIMEOUT", 30*time.Second, time.ParseDuration),
		usage("how long in-flight requests get to finish on shutdown", "GATEWAY_SHUTDOWN_TIMEOUT"))
	fs.DurationVar(&cfg.drainDelay, "drain-delay", parse(e, "GATEWAY_DRAIN_DELAY", 0, time.ParseDuration),
		usage("on shutdown, fail /readyz this long before refusing connections (e.g. 5s behind a load balancer)", "GATEWAY_DRAIN_DELAY"))
	fs.TextVar(&cfg.logLevel, "log-level", parse(e, "LOG_LEVEL", slog.LevelInfo, parseLevel),
		usage("debug, info, warn or error", "LOG_LEVEL"))
	fs.StringVar(&cfg.logFormat, "log-format", e.str("LOG_FORMAT", "json"),
		usage("json or text", "LOG_FORMAT"))
	fs.StringVar(&cfg.adminAddr, "admin-addr", e.str("GATEWAY_ADMIN_ADDR", "127.0.0.1:9090"),
		usage(`listen address for /metrics and /debug/pprof ("" = off); off loopback it needs `+envAdminToken, "GATEWAY_ADMIN_ADDR"))
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	// Validate everything, report everything: fail at startup, not an hour
	// later on the first request that needs the bad value.
	errs := e.errs
	check := func(bad bool, msg string) {
		if bad {
			errs = append(errs, errors.New(msg))
		}
	}
	check(fs.NArg() > 0, fmt.Sprintf("unexpected arguments: %q", fs.Args()))
	check(cfg.databaseURL == "", "-database-url or "+envDatabaseURL+" is required (API keys and the request log live there)")
	check(cfg.requestTimeout <= 0 || cfg.shutdownTimeout <= 0, "-request-timeout and -shutdown-timeout must be positive")
	check(cfg.drainDelay < 0, "-drain-delay must not be negative")
	check(cfg.rate < 0 || (cfg.rate > 0 && cfg.burst < 1), "-rate must not be negative, and -burst must be at least 1 when -rate is set")
	check(cfg.logFormat != "json" && cfg.logFormat != "text", fmt.Sprintf("-log-format must be json or text, got %q", cfg.logFormat))
	check(cfg.adminAddr != "" && cfg.adminToken == "" && !isLoopback(cfg.adminAddr),
		"-admin-addr "+cfg.adminAddr+" is reachable from other hosts: set "+envAdminToken+" (pprof must not be public)")
	if err := errors.Join(errs...); err != nil {
		return config{}, fmt.Errorf("invalid configuration:\n%w", err)
	}
	return cfg, nil
}

// newLogger builds the process logger: JSON for machines (the default; one
// object per line for Loki and friends), text for a terminal. Wrapped in
// logctx, so every line logged with a request's context names the request.
func newLogger(w io.Writer, format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewJSONHandler(w, opts)
	if format == "text" {
		h = slog.NewTextHandler(w, opts)
	}
	return slog.New(logctx.NewHandler(h))
}

// run serves until ctx is done, then shuts down gracefully. Logs go to
// logOut. ready, if not nil, receives the listening addresses (tests listen
// on ":0"); admin is "" when the admin listener is off.
func run(ctx context.Context, args []string, getenv func(string) string, logOut io.Writer, ready func(api, admin string)) error {
	cfg, err := loadConfig(args, getenv, logOut)
	if err != nil {
		return err
	}
	logger := newLogger(logOut, cfg.logFormat, cfg.logLevel)
	provider, err := newProvider(cfg)
	if err != nil {
		return err
	}

	st, err := store.Open(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer st.Close() // after Shutdown below: in-flight requests still log

	m := metrics.New()
	api := &httpapi.Server{
		Provider:     provider,
		Keys:         st,
		Billing:      &billing.Service{Prices: pricing.Default, Store: st, Logger: logger, Metrics: m},
		Metrics:      m,
		History:      st,
		Ready:        st.Ping,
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

	// Both servers report into one channel; whichever fails first ends run.
	serveErr := make(chan error, 2)
	go func() { serveErr <- srv.Serve(ln) }()
	servers := []*http.Server{srv}

	var adminAddr string
	if cfg.adminAddr != "" {
		adminLn, listenErr := net.Listen("tcp", cfg.adminAddr)
		if listenErr != nil {
			_ = srv.Close()
			return listenErr
		}
		adminAddr = adminLn.Addr().String()
		admin := &http.Server{
			Handler:           adminHandler(m, cfg.adminToken),
			ReadHeaderTimeout: 5 * time.Second,
			// A CPU profile takes ?seconds=N (30 by default); pprof refuses
			// N beyond the write timeout, so leave room.
			WriteTimeout: 2 * time.Minute,
			ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		}
		go func() { serveErr <- admin.Serve(adminLn) }()
		servers = append(servers, admin)
		logger.Info("admin listening", "addr", adminAddr, "token", cfg.adminToken != "")
	}
	if ready != nil {
		ready(ln.Addr().String(), adminAddr)
	}

	select {
	case err := <-serveErr:
		for _, s := range servers {
			_ = s.Close()
		}
		return err // Serve never returns nil; this is a real failure
	case <-ctx.Done():
	}

	// Drain first: /readyz fails, the load balancer notices within a probe
	// interval and stops routing here, while the listener still accepts
	// whatever was already on its way. Without the delay those requests
	// would hit a closed port.
	api.Drain()
	if cfg.drainDelay > 0 {
		logger.Info("draining", "delay", cfg.drainDelay.String())
		time.Sleep(cfg.drainDelay)
	}

	// Shutdown closes the listener, then waits for active requests to
	// finish. It does not cancel them: a long stream would hold it until
	// shutdownTimeout. Close then drops the connections, which cancels the
	// requests' contexts, so the provider calls stop too.
	logger.Info("shutting down", "timeout", cfg.shutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.shutdownTimeout)
	defer cancel()
	// The admin server goes down last: metrics stay scrapeable while the
	// API drains.
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil {
			logger.Warn("graceful shutdown timed out, closing connections", "err", err)
			_ = s.Close()
		}
	}
	for range servers {
		if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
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
