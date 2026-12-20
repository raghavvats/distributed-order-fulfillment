// Package app wires together the common runtime of a service: logger,
// tracing, HTTP server, background jobs and graceful shutdown.
package app

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/db"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/telemetry"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpserver"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/httpx"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/logging"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/metrics"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
)

// Version is set at build time via -ldflags.
var Version = "dev"

type App struct {
	Name   string
	Log    *slog.Logger
	Router *httpserver.Router

	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	shutdown []func(context.Context) error
}

func New(name string) *App {
	log := logging.New(name, config.String("LOG_LEVEL", "info"))
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	a := &App{
		Name:   name,
		Log:    log,
		Router: httpserver.NewRouter(name, log),
		ctx:    ctx,
		cancel: cancel,
	}
	shutdownTracing, err := telemetry.InitTracing(ctx, name, Version)
	if err != nil {
		a.Fatal("init tracing", err)
	}
	a.OnShutdown(shutdownTracing)
	return a
}

// Database connects to Postgres using DATABASE_URL, scoped to schema, and
// applies the embedded migrations.
func (a *App) Database(schema string, migrations fs.FS) *pgxpool.Pool {
	pool, err := db.Connect(a.ctx, db.Config{
		URL:      config.String("DATABASE_URL", ""),
		Schema:   schema,
		MaxConns: int32(config.Int("DB_MAX_CONNS", 10)),
	}, a.Log)
	if err != nil {
		a.Fatal("connect database", err)
	}
	if err := db.Migrate(a.ctx, pool, schema, migrations, a.Log); err != nil {
		a.Fatal("migrate database", err)
	}
	a.OnShutdown(func(context.Context) error { pool.Close(); return nil })
	a.Router.SetHealthCheck(func(r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		return pool.Ping(ctx)
	})
	return pool
}

// Context is cancelled when the process receives a shutdown signal.
func (a *App) Context() context.Context { return a.ctx }

// OnShutdown registers a cleanup hook, run in reverse order.
func (a *App) OnShutdown(fn func(context.Context) error) { a.shutdown = append(a.shutdown, fn) }

// Client builds an instrumented client for a downstream peer.
func (a *App) Client(peer, baseURL string, timeout time.Duration, maxRetries int) *httpx.Client {
	return httpx.New(a.Name, peer, httpx.Config{
		BaseURL:    baseURL,
		Timeout:    timeout,
		MaxRetries: maxRetries,
	}, a.Log)
}

// Fatal logs and exits; used for startup failures.
func (a *App) Fatal(msg string, err error) {
	a.Log.Error(msg, "error", err.Error())
	os.Exit(1)
}

// Every runs fn periodically until shutdown. Each run gets its own span and
// a context tagged with the job name for logging.
func (a *App) Every(job string, interval time.Duration, fn func(ctx context.Context) error) {
	tracer := otel.Tracer(a.Name)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
			}
			ctx, span := tracer.Start(reqctx.Background(a.ctx, job), "job "+job)
			err := fn(ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				metrics.JobRuns.WithLabelValues(a.Name, job, "error").Inc()
				a.Log.ErrorContext(ctx, "background job failed", "job", job, "error", err.Error())
			} else {
				metrics.JobRuns.WithLabelValues(a.Name, job, "ok").Inc()
			}
			span.End()
		}
	}()
}

// Run serves HTTP on $PORT (default 8080) until a shutdown signal arrives.
func (a *App) Run() {
	addr := ":" + config.String("PORT", "8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           a.Router.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		a.Log.Info("service started", "addr", addr, "version", Version)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-a.ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.Fatal("http server failed", err)
		}
	}

	a.Log.Info("shutting down")
	a.cancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	a.wg.Wait()
	for i := len(a.shutdown) - 1; i >= 0; i-- {
		_ = a.shutdown[i](shutdownCtx)
	}
}
