package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
	paysplit "github.com/muhsar27/paysplit-api"
	"github.com/muhsar27/paysplit-api/internal/config"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/httpx"
	"github.com/muhsar27/paysplit-api/internal/provider"
	"github.com/muhsar27/paysplit-api/internal/provider/dojah"
	"github.com/muhsar27/paysplit-api/internal/provider/paystack"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}

	if cfg.SentryDSN != "" {
		if err := sentry.Init(sentry.ClientOptions{
			Dsn:         cfg.SentryDSN,
			Environment: cfg.AppEnv,
		}); err != nil {
			logger.Warn("sentry init failed", "err", err)
		} else {
			defer sentry.Flush(2 * time.Second)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := db.RunMigrations(ctx, cfg.DatabaseURL); err != nil {
		cancel()
		logger.Error("database migrations failed", "err", err)
		os.Exit(1)
	}
	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		cancel()
		logger.Error("database connect failed", "err", err)
		os.Exit(1)
	}
	cancel()
	defer pool.Close()

	store := db.NewStore(pool)
	verifier := httpx.NewJWKSVerifier(cfg.SupabaseJWKSURL, cfg.SupabaseIssuer, cfg.SupabaseAudience)
	dojahAdapter := dojah.New(cfg.DojahBaseURL, cfg.DojahAppID, cfg.DojahSecretKey, cfg.DojahWebhookSecret)
	kycRouter := provider.NewRegionRouter(map[string]provider.VerificationProvider{
		"NG": dojahAdapter,
	})
	paystackAdapter := paystack.New(cfg.PaystackBaseURL, cfg.PaystackSecretKey)

	srv := httpx.NewServer(cfg, store, verifier, kycRouter, paystackAdapter, logger, paysplit.OpenAPISpec)

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()
	if srv.Worker != nil {
		go srv.Worker.RunLoop(workerCtx, 3*time.Second)
		go func() {
			t := time.NewTicker(5 * time.Minute)
			defer t.Stop()
			for {
				select {
				case <-workerCtx.Done():
					return
				case <-t.C:
					_, _ = srv.Worker.RunSchedulerTick(workerCtx, time.Now())
				}
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Router(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("paysplit-api listening", "addr", httpSrv.Addr, "env", cfg.AppEnv)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server error", "err", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	workerCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}
