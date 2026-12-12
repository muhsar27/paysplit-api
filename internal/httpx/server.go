package httpx

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/muhsar27/paysplit-api/internal/config"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/notify"
	"github.com/muhsar27/paysplit-api/internal/provider"
	"github.com/muhsar27/paysplit-api/internal/worker"
)

// Server wires all HTTP routes, middleware, and dependencies.
type Server struct {
	Cfg         config.Config
	Store       *db.Store
	Verifier    TokenVerifier
	KYCRouter   *provider.RegionRouter
	Payments    provider.PaymentProvider
	Notifier    *notify.Service
	Engine      *worker.Engine
	Worker      *worker.Worker
	KYCLimiter  *RateLimiter
	Logger      *slog.Logger
	OpenAPISpec []byte
	NowFn       func() time.Time
}

func NewServer(cfg config.Config, store *db.Store, verifier TokenVerifier, kycRouter *provider.RegionRouter, payments provider.PaymentProvider, logger *slog.Logger, openAPISpec []byte) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		Cfg:         cfg,
		Store:       store,
		Verifier:    verifier,
		KYCRouter:   kycRouter,
		Payments:    payments,
		KYCLimiter:  NewRateLimiter(20, time.Minute),
		Logger:      logger,
		OpenAPISpec: openAPISpec,
		NowFn:       time.Now,
	}
	if store != nil {
		var mailer notify.Mailer = &notify.NoopMailer{}
		if cfg.MailtrapSMTPHost != "" && cfg.MailtrapSMTPUser != "" && cfg.MailtrapSMTPPass != "" {
			mailer = notify.NewMailtrapSMTPMailer(cfg.MailtrapSMTPHost, cfg.MailtrapSMTPPort, cfg.MailtrapSMTPUser, cfg.MailtrapSMTPPass, cfg.MailFrom)
		}
		s.Notifier = notify.NewService(store.Pool, mailer, logger)
	}
	if store != nil && payments != nil {
		s.Engine = worker.NewEngine(store, payments, logger)
		s.Engine.Notifier = s.Notifier
		s.Worker = worker.NewWorker("", s.Engine, s.ProvisionForWorker, logger)
		s.Worker.Notifier = s.Notifier
	}
	return s
}

func (s *Server) Router() chi.Router {
	r := chi.NewRouter()
	r.Use(requestIDMiddleware)
	r.Use(middleware.Recoverer)
	r.Use(corsMiddleware(s.Cfg.CORSAllowOrigins))
	r.Use(loggingMiddleware(s.Logger))

	// Public & Ops routes
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/docs", http.StatusFound)
	})
	r.Get("/healthz", s.handleHealthz)
	r.Get("/openapi.yaml", s.handleOpenAPISpec)
	r.Get("/docs", s.handleDocs)
	r.Post("/webhooks/dojah", s.handleDojahWebhook)
	r.Post("/webhooks/paystack", s.handlePaystackWebhook)
	r.Post("/internal/scheduler/tick", s.handleSchedulerTick)

	// Authenticated API v1
	r.Route("/v1", func(r chi.Router) {
		r.Use(s.requireAuth)

		// Me, Profile, Preferences & Export
		r.Get("/me", s.handleGetMe)
		r.Patch("/me/profile", s.handleUpdateProfile)
		r.Put("/me/salary-date", s.handleUpdateSalaryDate)
		r.Get("/me/notification-prefs", s.handleGetNotificationPrefs)
		r.Put("/me/notification-prefs", s.handleUpdateNotificationPrefs)
		r.Get("/me/export", s.handleExportUserData)

		// Dashboard & Notifications
		r.Get("/dashboard", s.handleDashboard)
		r.Get("/notifications", s.handleListNotifications)
		r.Post("/notifications/{id}/read", s.handleReadNotification)

		// KYC (rate-limited), Dedicated Collection Account & Salary Receipts
		r.Group(func(r chi.Router) {
			r.Use(s.KYCLimiter.Middleware)
			r.Get("/kyc", s.handleGetKYC)
			r.Post("/kyc/identity", s.handleKYCIdentity)
			r.Post("/kyc/identity/code", s.handleKYCIdentityCode)
			r.Post("/kyc/liveness", s.handleKYCLiveness)
		})
		r.Get("/collection-account", s.handleGetCollectionAccount)
		r.Post("/collection-account", s.handleProvisionCollectionAccount)
		r.Get("/salary-receipts", s.handleListSalaryReceipts)

		// Wallets CRUD + Move to Salary
		r.Get("/wallets", s.handleListWallets)
		r.Post("/wallets", s.handleCreateWallet)
		r.Get("/wallets/{id}", s.handleGetWallet)
		r.Patch("/wallets/{id}", s.handleUpdateWallet)
		r.Delete("/wallets/{id}", s.handleDeleteWallet)
		r.Post("/wallets/{id}/move-to-salary", s.handleWalletMoveToSalary)

		// Beneficiaries CRUD + Lookup
		r.Post("/beneficiaries/lookup", s.handleLookupBeneficiary)
		r.Get("/beneficiaries", s.handleListBeneficiaries)
		r.Post("/beneficiaries", s.handleCreateBeneficiary)
		r.Get("/beneficiaries/{id}", s.handleGetBeneficiary)
		r.Patch("/beneficiaries/{id}", s.handleUpdateBeneficiary)
		r.Delete("/beneficiaries/{id}", s.handleDeleteBeneficiary)

		// Split Rules CRUD + Lifecycle
		r.Get("/split-rules", s.handleListSplitRules)
		r.Post("/split-rules", s.handleCreateSplitRule)
		r.Get("/split-rules/{id}", s.handleGetSplitRule)
		r.Patch("/split-rules/{id}", s.handleUpdateSplitRule)
		r.Delete("/split-rules/{id}", s.handleDeleteSplitRule)
		r.Post("/split-rules/{id}/activate", s.handleActivateSplitRule)
		r.Post("/split-rules/{id}/pause", s.handlePauseSplitRule)
		r.Post("/split-rules/{id}/resume", s.handleResumeSplitRule)

		// Split Runs (Preview, Run Now, History, Detail)
		r.Post("/split-runs/preview", s.handlePreviewSplitRun)
		r.Get("/split-runs", s.handleListSplitRuns)
		r.Post("/split-runs", s.handleRunNow)
		r.Get("/split-runs/{id}", s.handleGetSplitRun)

		// Transaction History, Receipts (JSON/PDF) & Statements (CSV/PDF/JSON)
		r.Get("/transactions", s.handleListTransactions)
		r.Get("/transactions/{id}", s.handleGetTransaction)
		r.Get("/transactions/{id}/receipt", s.handleGetTransactionReceipt)
		r.Get("/statements", s.handleStatements)

		// Admin (server-controlled admin role required)
		r.Route("/admin", func(r chi.Router) {
			r.Use(s.requireAdmin)
			r.Get("/stats", s.handleAdminStats)
			r.Get("/users", s.handleAdminListUsers)
			r.Get("/users/{id}", s.handleAdminGetUser)
			r.Get("/salary-transactions", s.handleAdminSalaryTransactions)
			r.Get("/reconciliation", s.handleAdminReconciliation)
			r.Get("/payins", s.handleListAdminPayIns)
			r.Post("/payins", s.handleAdminPayIn)
		})
	})

	return r
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authz := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(strings.ToLower(authz), "bearer ") {
			writeError(w, r, http.StatusUnauthorized, "unauthorized", "missing bearer token", nil)
			return
		}
		tok := strings.TrimSpace(authz[7:])
		if tok == "" {
			writeError(w, r, http.StatusUnauthorized, "unauthorized", "missing bearer token", nil)
			return
		}

		user, err := s.Verifier.Verify(r.Context(), tok)
		if errors.Is(err, ErrEmailUnverified) {
			writeError(w, r, http.StatusForbidden, "email_not_verified", "email address must be verified before accessing PaySplit", nil)
			return
		}
		if err != nil {
			writeError(w, r, http.StatusUnauthorized, "unauthorized", "invalid or expired token", nil)
			return
		}

		// Sync user row from authoritative JWT claims on first/subsequent calls.
		if _, err := s.Store.UpsertUserFromAuth(r.Context(), user.ID, user.Email, user.EmailVerified, user.FirstName, user.LastName, user.Role); err != nil {
			s.Logger.Error("upsert user from auth failed", "err", err, "request_id", RequestIDFromContext(r.Context()))
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load user profile", nil)
			return
		}

		ctx := context.WithValue(r.Context(), authCtxKey{}, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFromContext(r.Context())
		if !ok || u.Role != "admin" {
			writeError(w, r, http.StatusForbidden, "forbidden", "administrator role required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var one int
	if err := s.Store.Pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status":  "degraded",
			"db":      "error",
			"service": "paysplit-api",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"db":      "ok",
		"service": "paysplit-api",
	})
}

func (s *Server) handleOpenAPISpec(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.OpenAPISpec)
}

func (s *Server) handleDocs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!doctype html>
<html>
<head>
  <meta charset="utf-8" />
  <title>PaySplit API Docs</title>
  <link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css" />
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
  <script>
    window.onload = function () {
      SwaggerUIBundle({
        url: '/openapi.yaml',
        dom_id: '#swagger-ui',
        docExpansion: 'none',
        defaultModelsExpandDepth: 0,
        filter: true,
        displayRequestDuration: true
      });
    };
  </script>
</body>
</html>`))
}
