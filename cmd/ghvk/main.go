// Command ghvk bridges GitHub issues and Vikunja kanban cards.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/OctopusET/ghvk/internal/config"
	"github.com/OctopusET/ghvk/internal/gh"
	"github.com/OctopusET/ghvk/internal/httpapi"
	"github.com/OctopusET/ghvk/internal/metrics"
	"github.com/OctopusET/ghvk/internal/store"
	ghsync "github.com/OctopusET/ghvk/internal/sync"
	"github.com/OctopusET/ghvk/internal/vk"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// Drain of the pending queue lands with the queue itself in M3; until then a
// shutdown only has to close the listener.
const shutdownMax = 30 * time.Second

// GitHub redelivers within hours, so a day of history is enough to block
// duplicates (SPEC 4).
const (
	deliveryRetention = 24 * time.Hour
	purgeInterval     = time.Hour
)

// The cursor doubles as the last success timestamp (SPEC 10).
var kvLastReconcile = ghsync.KVReconcileCursor

func main() {
	// The image ships no tzdata, so every timestamp is UTC (DEPLOY 4.7).
	time.Local = time.UTC

	var (
		cfgPath     = flag.String("config", "/etc/ghvk/config.yaml", "path to config.yaml")
		healthcheck = flag.Bool("healthcheck", false, "probe a running instance and exit")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("ghvk", version)
		return
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}

	if *healthcheck {
		if err := httpapi.Check(cfg.Listen); err != nil {
			fmt.Fprintln(os.Stderr, "healthcheck:", err)
			os.Exit(1)
		}
		return
	}

	if err := run(cfg); err != nil {
		// slog is already configured by the time run can fail this way.
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(cfg *config.Config) error {
	log := newLogger(cfg.LogLevel)
	slog.SetDefault(log)

	// Fail before opening anything if the deployment forgot a secret (SPEC 5).
	secrets, err := config.ResolveSecrets(cfg)
	if err != nil {
		return err
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	schema, err := st.Version()
	if err != nil {
		return err
	}

	vkClient := vk.NewClient(cfg.Vikunja.APIBase, secrets.VikunjaToken, log)
	ghClient := gh.NewClient(cfg.GitHub.APIBase, secrets.GitHubToken, log)

	met := metrics.New()
	seedMetrics(st, met, log)

	last := lastReconcile(st, log)
	status := ghsync.NewStatus(last, nil)
	met.SetLastReconcile(last)

	engine := ghsync.NewEngine(ghsync.Options{
		Config: cfg, Store: st, Vikunja: vkClient, GitHub: ghClient,
		Log: log, Status: status, Metrics: met,
	})
	status.SetQueueDepth(engine.QueueDepth)
	log.Info("starting", "version", version, "db", cfg.DBPath, "schema", schema, "listen", cfg.Listen)

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: httpapi.New(httpapi.Options{
			Config:     cfg,
			Secrets:    secrets,
			Deliveries: st,
			Sink:       engine,
			Status:     status,
			Metrics:    met,
			Log:        log,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	go purgeDeliveries(ctx, st, log)

	// The worker also runs the preflight checks and reconciliation, so that
	// everything touching the caches and the link table stays on one goroutine.
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		engine.Run(ctx)
	}()
	go engine.ReconcileTicker(ctx)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownMax)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		return err
	}
	// The listener is closed, so nothing new can arrive; let the worker finish
	// what it holds (DEPLOY 4.5).
	select {
	case <-workerDone:
	case <-shutCtx.Done():
		log.Warn("worker did not finish within the shutdown budget")
	}
	log.Info("stopped")
	return nil
}

// purgeDeliveries trims seen_delivery so it does not grow without bound. A
// failure here is never fatal: the table only serves deduplication.
func purgeDeliveries(ctx context.Context, st *store.Store, log *slog.Logger) {
	t := time.NewTicker(purgeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := st.PurgeDeliveries(time.Now().UTC().Add(-deliveryRetention))
			if err != nil {
				log.Error("purging seen deliveries failed", "err", err)
				continue
			}
			if n > 0 {
				log.Debug("purged seen deliveries", "rows", n)
			}
		}
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	// stdout only; docker and journald handle the rest (DEPLOY 4.6).
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

// seedMetrics loads the counters that survive a restart, once, so that no
// scrape ever reads the database.
func seedMetrics(st *store.Store, met *metrics.Metrics, log *slog.Logger) {
	n, err := st.DeadLetterCount()
	if err != nil {
		log.Error("counting dead letters failed", "err", err)
		return
	}
	met.SetDeadLetters(n)
}

// lastReconcile seeds the in-memory status once at startup so that /healthz
// never reads the database (internal/sync.Status).
func lastReconcile(st *store.Store, log *slog.Logger) time.Time {
	v, ok, err := st.GetKV(kvLastReconcile)
	if err != nil {
		log.Error("reading the last reconcile time failed", "err", err)
		return time.Time{}
	}
	if !ok {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		log.Warn("stored reconcile time is unparseable", "value", v, "err", err)
		return time.Time{}
	}
	return t
}
