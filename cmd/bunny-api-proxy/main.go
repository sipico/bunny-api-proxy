// Package main provides the entry point for the Bunny API Proxy server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sipico/bunny-api-proxy/internal/admin"
	"github.com/sipico/bunny-api-proxy/internal/auth"
	"github.com/sipico/bunny-api-proxy/internal/bunny"
	"github.com/sipico/bunny-api-proxy/internal/config"
	"github.com/sipico/bunny-api-proxy/internal/logging"
	"github.com/sipico/bunny-api-proxy/internal/metrics"
	appmiddleware "github.com/sipico/bunny-api-proxy/internal/middleware"
	"github.com/sipico/bunny-api-proxy/internal/proxy"
	"github.com/sipico/bunny-api-proxy/internal/storage"
)

// noVersion is the version of a build that does not know its version.
const noVersion = "dev"

// version is set at build time by the release and image workflows and the
// Dockerfile (go build -ldflags "-X main.version=2026.11.1"). For other builds
// see buildVersion.
var version = noVersion

// buildVersion returns the version in the log and the metrics: the one set at
// build time, or else the one that Go writes into a binary built in a Git
// repository (v0.0.0-<time>-<commit>).
func buildVersion(set string, info *debug.BuildInfo) string {
	if set != "" && set != noVersion {
		return set
	}
	if info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return noVersion
	}
	return info.Main.Version
}

const (
	// requestDeadline is the time for all work of one request, including
	// every call to bunny.net and every retry. After it the client gets 504.
	requestDeadline = 30 * time.Second
	// serverWriteTimeout must be longer than requestDeadline: the server
	// closes the connection after it, and the 504 has to be sent before.
	serverWriteTimeout = 40 * time.Second
	// serverShutdownTimeout must be longer than serverWriteTimeout: a request
	// that started just before the shutdown may still need all of that time.
	serverShutdownTimeout = 45 * time.Second
)

// maxHeaderBytes limits the request line and headers together (431 above it).
// Go's default is 1 MB; requests to this API need a few hundred bytes.
const maxHeaderBytes = 32 << 10

func main() {
	// Handle health check subcommand for distroless container health checks
	if len(os.Args) > 1 && os.Args[1] == "health" { // coverage-ignore: health subcommand only used in container HEALTHCHECK
		os.Exit(runHealthCheck()) // coverage-ignore: health subcommand only used in container HEALTHCHECK
	}

	// Handle backup subcommand: consistent copy of the database (VACUUM INTO)
	if len(os.Args) > 1 && os.Args[1] == "backup" { // coverage-ignore: dispatch only; runBackup is tested
		os.Exit(runBackup(os.Args[2:], os.Getenv, os.Stdout, os.Stderr)) // coverage-ignore: dispatch only; runBackup is tested
	}

	// The same format for errors before the configuration has been read
	slog.SetDefault(slog.New(logging.NewHandler(os.Stdout, slog.LevelInfo, ""))) // coverage-ignore: main is not called in tests

	if err := run(net.Listen); err != nil { // coverage-ignore: run() errors only occur in production failures
		slog.Error("Server failed", "error", err) // coverage-ignore: run() errors only occur in production failures
		os.Exit(1)                                // coverage-ignore: run() errors only occur in production failures
	}
}

// runBackup writes a consistent copy of the database to the path in args[0].
// It is safe while the proxy is running and does not migrate the database.
// The database path comes from DATABASE_PATH (default /data/proxy.db), the
// same variable the server reads. Usage, in the distroless container:
//
//	docker exec bunny-api-proxy /app/bunny-api-proxy backup /data/proxy-backup.db
func runBackup(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] == "" {
		_, _ = fmt.Fprintln(stderr, "usage: bunny-api-proxy backup <target file>") //nolint:errcheck // nothing to do if stderr fails
		return 2
	}
	src := getenv("DATABASE_PATH")
	if src == "" {
		src = "/data/proxy.db"
	}
	if err := storage.Backup(context.Background(), src, args[0]); err != nil {
		_, _ = fmt.Fprintf(stderr, "backup failed: %v\n", err) //nolint:errcheck // nothing to do if stderr fails
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "backup of %s written to %s\n", src, args[0]) //nolint:errcheck // informational
	return 0
}

// runHealthCheck performs an HTTP health check against the local server.
// Returns 0 on success, 1 on failure. Used by container HEALTHCHECK.
// The port comes from LISTEN_ADDR, the same variable the server reads.
func runHealthCheck() int {
	return doHealthCheck(healthCheckURL(os.Getenv("LISTEN_ADDR")))
}

// healthCheckURL returns the /health URL for the given listen address.
// Only the port is taken from listenAddr: the check always connects to
// localhost, because inside the container the server is reachable there
// whatever host it binds to. Accepts ":8080", "0.0.0.0:8080", "[::]:8080"
// and a bare "8080"; an empty address means the default ":8080".
func healthCheckURL(listenAddr string) string {
	if listenAddr == "" {
		listenAddr = ":8080"
	}
	_, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		port = strings.TrimPrefix(listenAddr, ":")
	}
	return fmt.Sprintf("http://localhost:%s/health", port)
}

// doHealthCheck performs the actual health check HTTP request.
// Extracted for testability.
func doHealthCheck(url string) int {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return 1
	}
	//nolint:errcheck // Response body close errors are unrecoverable in health check
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// serverComponents holds all initialized server components for testing
type serverComponents struct {
	logger           *slog.Logger
	logLevel         *slog.LevelVar
	store            *storage.SQLiteStorage
	bunnyClient      *bunny.Client
	bootstrapService *auth.BootstrapService
	proxyRouter      http.Handler
	adminRouter      http.Handler
	mainRouter       *chi.Mux
	metricsRouter    http.Handler
}

// initializeComponents sets up all server components with proper error handling
func initializeComponents(cfg *config.Config) (*serverComponents, error) {
	// 2. Configure structured logging with dynamic level
	logLevel := new(slog.LevelVar)
	if err := logLevel.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return nil, fmt.Errorf("invalid log level %q: %w", cfg.LogLevel, err)
	}

	logger := slog.New(logging.NewHandler(os.Stdout, logLevel, cfg.BunnyAPIKey))
	slog.SetDefault(logger)

	info, _ := debug.ReadBuildInfo() // nil if there is none
	proxyVersion := buildVersion(version, info)
	logger.Info("Server starting",
		"version", proxyVersion,
		"log_level", cfg.LogLevel,
		"listen_addr", cfg.ListenAddr,
	)

	// Initialize Prometheus metrics
	// Note: In tests, this may be called multiple times. We ignore duplicate registration errors
	// since the metrics will already be registered in the global registry.
	if err := metrics.Init(prometheus.DefaultRegisterer, proxyVersion, auth.Reasons()...); err != nil {
		// Check if this is a duplicate registration error (expected in tests)
		if !strings.Contains(err.Error(), "duplicate metrics collector registration") { // coverage-ignore: metrics init failures only occur on malformed metric definitions
			return nil, fmt.Errorf("metrics initialization failed: %w", err) // coverage-ignore: metrics init failures only occur on malformed metric definitions
		}
		// Log that metrics were already initialized
		logger.Debug("Metrics already initialized")
	}

	// 3. Initialize storage
	store, err := storage.New(cfg.DatabasePath)
	if err != nil {
		return nil, fmt.Errorf("storage initialization failed: %w", err)
	}

	// 4. Create bunny client with real API key and logging transport
	var bunnyOpts []bunny.Option
	if cfg.BunnyAPIURL != "" {
		bunnyOpts = append(bunnyOpts, bunny.WithBaseURL(cfg.BunnyAPIURL))
	}

	// Wire up LoggingTransport to log bunny.net API calls
	loggingTransport := &bunny.LoggingTransport{
		Transport: http.DefaultTransport,
		Logger:    logger,
		Prefix:    "BUNNY",
	}
	// Wrap with RetryTransport: retries reads and deletes on 5xx; writes are
	// never retried (they may have been applied)
	retryTransport := &bunny.RetryTransport{
		Transport: loggingTransport,
		Logger:    logger,
	}
	// Proxied requests bring their own deadline (see the main router). The
	// client's timeout is for calls without a request: the key check at startup.
	httpClient := &http.Client{
		Transport: retryTransport,
		Timeout:   requestDeadline,
	}
	bunnyOpts = append(bunnyOpts, bunny.WithHTTPClient(httpClient))

	bunnyClient := bunny.NewClient(cfg.BunnyAPIKey, bunnyOpts...)

	// 5. Create bootstrap service for managing master key and bootstrap state
	bootstrapService := auth.NewBootstrapService(store, cfg.BunnyAPIKey)

	// 6. Create proxy handler and router
	proxyHandler := proxy.NewHandler(bunnyClient, logger)
	proxyAuthenticator := auth.NewAuthenticator(store, bootstrapService)
	// Chain authentication and permission checking middleware. Debug logging of
	// headers and bodies sits in between: only for authenticated requests, but
	// also for those the permission check refuses. No allowlist: the only
	// secrets in the DNS API are the environment variables of Script records,
	// which are always masked.
	debugLogging := appmiddleware.HTTPLogging(logger, nil)
	proxyAuthChain := func(next http.Handler) http.Handler {
		return proxyAuthenticator.Authenticate(debugLogging(proxyAuthenticator.CheckPermissions(next)))
	}
	proxyRouter := proxy.NewRouter(proxyHandler, proxyAuthChain, logger)

	// 7. Create admin handler and router
	adminHandler := admin.NewHandler(store, logLevel, logger)
	adminHandler.SetBootstrapService(bootstrapService)
	adminHandler.SetZoneGetter(bunnyClient)
	// Warn about stored permissions that have no effect (e.g. for record type "SPF")
	adminHandler.LogPermissionProblems(context.Background())
	adminRouter := adminHandler.NewRouter()

	// 8. Assemble main router
	r := chi.NewRouter()
	r.Use(appmiddleware.RequestID) // first: all log lines and answers have it
	r.Use(appmiddleware.AccessLog(logger))
	r.Use(appmiddleware.Recoverer(logger)) // outside metrics, which counts a panic but does not stop it
	r.Use(metrics.Middleware)
	r.Use(appmiddleware.SecurityHeaders)
	r.Use(appmiddleware.Deadline(requestDeadline))

	r.Get("/health", healthHandler)
	r.Get("/ready", readyHandler(store))
	r.Mount("/admin", adminRouter)
	r.Mount("/", proxyRouter)

	// 10. Assemble metrics router on a separate internal listener
	metricsRouter := chi.NewRouter()
	metricsRouter.Handle("/metrics", metrics.Handler())

	return &serverComponents{
		logger:           logger,
		logLevel:         logLevel,
		store:            store,
		bunnyClient:      bunnyClient,
		bootstrapService: bootstrapService,
		proxyRouter:      proxyRouter,
		adminRouter:      adminRouter,
		mainRouter:       r,
		metricsRouter:    metricsRouter,
	}, nil
}

// createServer creates and returns an HTTP server with the given configuration
func createServer(cfg *config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:           cfg.ListenAddr,
		Handler:        handler,
		ReadTimeout:    15 * time.Second,
		WriteTimeout:   serverWriteTimeout,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: maxHeaderBytes,
	}
}

// createMetricsServer creates and returns an HTTP server for metrics on the internal listener
func createMetricsServer(cfg *config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:           cfg.MetricsListenAddr,
		Handler:        handler,
		ReadTimeout:    15 * time.Second,
		WriteTimeout:   15 * time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: maxHeaderBytes,
	}
}

// startServersAndWaitForShutdown starts the main server on mainListener and
// runs both servers until a signal arrives or one of them fails. Then it shuts
// both down, the main one first: a server takes no new requests, and gets time
// to finish those in progress. A second signal ends the process at once. If a
// server failed, it returns that error.
func startServersAndWaitForShutdown(logger *slog.Logger, mainServer *http.Server, mainListener net.Listener, metricsServer *http.Server, metricsErrors chan error) error {
	// Before the first request is answered, so that a signal always gives a graceful shutdown
	ctx, stopNotify := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopNotify()

	logger.Info("Server listening", "address", mainServer.Addr)

	// Start main server in a goroutine
	mainErrors := make(chan error, 1)
	go func() {
		mainErrors <- mainServer.Serve(mainListener)
	}()

	var failure error
	select {
	case err := <-mainErrors:
		failure = fmt.Errorf("server error: %w", err)
	case err := <-metricsErrors:
		failure = fmt.Errorf("metrics server error: %w", err)
	case <-ctx.Done():
	}
	stopNotify() // from now on, a signal ends the process
	if failure != nil {
		logger.Error("A listener failed, shutting down", "error", failure)
	} else {
		logger.Info("Received signal, shutting down", "signal", context.Cause(ctx).Error())
	}

	// Graceful shutdown with timeout. A server that failed has nothing left to
	// do, and its Shutdown returns at once.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
	defer cancel()
	mainErr := mainServer.Shutdown(shutdownCtx)
	metricsErr := metricsServer.Shutdown(shutdownCtx)

	if mainErr != nil {
		mainErr = fmt.Errorf("main server shutdown failed: %w", mainErr) // coverage-ignore: only when a request takes longer than serverShutdownTimeout
	}
	if metricsErr != nil {
		metricsErr = fmt.Errorf("metrics server shutdown failed: %w", metricsErr) // coverage-ignore: only when a request takes longer than serverShutdownTimeout
	}
	if err := errors.Join(failure, mainErr, metricsErr); err != nil {
		return err
	}

	logger.Info("Server shut down gracefully")
	return nil
}

// run initializes all components and starts the server with graceful shutdown.
// listen is net.Listen; tests pass their own to know the address and when the
// server accepts connections.
func run(listen func(network, address string) (net.Listener, error)) error {
	// 1. Load and validate configuration
	cfg, err := config.Load() // coverage-ignore: config.Load only fails if os.Getenv fails (internal error)
	if err != nil {           // coverage-ignore: config.Load only fails if os.Getenv fails (internal error)
		return fmt.Errorf("config load failed: %w", err) // coverage-ignore: config.Load only fails if os.Getenv fails (internal error)
	}

	if err := cfg.Validate(); err != nil { // coverage-ignore: config.Validate only fails if BUNNY_API_KEY missing (caught by CI)
		return fmt.Errorf("config validation failed: %w", err) // coverage-ignore: config.Validate only fails if BUNNY_API_KEY missing (caught by CI)
	}

	// Initialize all components
	components, err := initializeComponents(cfg)
	if err != nil {
		return err
	}

	// Ensure storage is closed when we exit
	defer func() {
		if closeErr := components.store.Close(); closeErr != nil { // coverage-ignore: storage.Close only fails on I/O errors
			components.logger.Error("storage close failed", "error", closeErr) // coverage-ignore: storage.Close only fails on I/O errors
		}
	}()

	// Create servers
	mainServer := createServer(cfg, components.mainRouter)
	metricsServer := createMetricsServer(cfg, components.metricsRouter)

	mainListener, err := listen("tcp", mainServer.Addr)
	if err != nil {
		return fmt.Errorf("server error: %w", err)
	}
	metricsListener, err := listen("tcp", metricsServer.Addr)
	if err != nil {
		_ = mainListener.Close() //nolint:errcheck // run ends with the more important error
		return fmt.Errorf("metrics server error: %w", err)
	}

	// Start metrics server in a goroutine
	metricsErrors := make(chan error, 1)
	go func() {
		components.logger.Info("Metrics listener starting", "address", metricsServer.Addr)
		metricsErrors <- metricsServer.Serve(metricsListener)
	}()

	// Check the bunny.net key in the background, until the shutdown at most
	checkCtx, stopCheck := context.WithCancel(context.Background())
	defer stopCheck()
	mainServer.RegisterOnShutdown(stopCheck)
	go checkBunnyKey(checkCtx, components.bunnyClient, components.store, cfg.BunnyAPIKey, components.logger)

	// Start main server and handle graceful shutdown for both
	return startServersAndWaitForShutdown(components.logger, mainServer, mainListener, metricsServer, metricsErrors)
}

// healthHandler returns OK if the process is alive
func healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	//nolint:errcheck // Response write errors are unrecoverable
	fmt.Fprint(w, `{"status":"ok"}`)
}

// databaseState logs when the database becomes unavailable and when it works
// again, not every probe in between.
type databaseState struct {
	mu          sync.Mutex
	started     uint64 // number of probes that have started
	latest      uint64 // the latest probe whose result counted
	unavailable bool
}

// start returns the number of a new probe.
func (s *databaseState) start() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started++
	return s.started
}

// finish takes the result of a probe. It is ignored if one that started later
// has already finished: it would bring back an older state.
func (s *databaseState) finish(logger *slog.Logger, probe uint64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if probe < s.latest {
		return
	}
	s.latest = probe
	if s.unavailable == (err != nil) {
		return
	}
	s.unavailable = err != nil
	if s.unavailable {
		logger.Error("database unavailable", "error", err)
	} else {
		logger.Info("database available again")
	}
}

// readyHandler returns OK if the service is ready to serve requests (DB
// connected). Only the log has the reason if it is not: anyone can ask.
func readyHandler(store interface{ Ping(context.Context) error }) http.HandlerFunc {
	var state databaseState
	return func(w http.ResponseWriter, r *http.Request) {
		// Check database connectivity with a lightweight ping
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		// Test database connectivity with Ping (lightweight SELECT 1)
		probe := state.start()
		err := store.Ping(ctx)
		// A client that has disconnected says nothing about the database
		if !errors.Is(r.Context().Err(), context.Canceled) {
			state.finish(logging.FromContext(r.Context(), slog.Default()), probe, err)
		}
		if err != nil {
			// Database error
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			//nolint:errcheck // Response write errors are unrecoverable
			fmt.Fprint(w, `{"status":"not_ready","error":"database unavailable"}`)
			return
		}

		// Database is accessible
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		//nolint:errcheck // Response write errors are unrecoverable
		fmt.Fprint(w, `{"status":"ok"}`)
	}
}
