package config

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Config holds all runtime settings for the PaySplit API.
type Config struct {
	AppEnv          string
	Port            string
	PublicBaseURL   string
	DatabaseURL     string
	TestDatabaseURL string

	SupabaseOrigin   string
	SupabaseJWKSURL  string
	SupabaseIssuer   string
	SupabaseAudience string

	PaystackSecretKey string
	PaystackBaseURL   string

	DojahAppID         string
	DojahSecretKey     string
	DojahBaseURL       string
	DojahWebhookSecret string

	MailtrapSMTPHost string
	MailtrapSMTPPort string
	MailtrapSMTPUser string
	MailtrapSMTPPass string
	MailFrom         string

	SchedulerSecret string
	SentryDSN       string

	CORSAllowOrigins []string
	PIIEncryptionKey []byte // 32 bytes for AES-256-GCM when configured
}

// LoadDotEnv loads a local .env file if present without overriding already-set env vars.
func LoadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// Load reads Config from environment variables and validates required fields.
func Load() (Config, error) {
	LoadDotEnv(".env")

	cfg := Config{
		AppEnv:             envOr("APP_ENV", "development"),
		Port:               envOr("PORT", "8080"),
		PublicBaseURL:      strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/"),
		DatabaseURL:        strings.TrimSpace(os.Getenv("DATABASE_URL")),
		TestDatabaseURL:    strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")),
		SupabaseAudience:   envOr("SUPABASE_JWT_AUDIENCE", "authenticated"),
		PaystackSecretKey:  strings.TrimSpace(os.Getenv("PAYSTACK_SECRET_KEY")),
		PaystackBaseURL:    strings.TrimRight(envOr("PAYSTACK_BASE_URL", "https://api.paystack.co"), "/"),
		DojahAppID:         strings.TrimSpace(os.Getenv("DOJAH_APP_ID")),
		DojahSecretKey:     strings.TrimSpace(os.Getenv("DOJAH_SECRET_KEY")),
		DojahBaseURL:       strings.TrimRight(envOr("DOJAH_BASE_URL", "https://sandbox.dojah.io"), "/"),
		DojahWebhookSecret: strings.TrimSpace(os.Getenv("DOJAH_WEBHOOK_SECRET")),
		MailtrapSMTPHost:   strings.TrimSpace(os.Getenv("MAILTRAP_SMTP_HOST")),
		MailtrapSMTPPort:   envOr("MAILTRAP_SMTP_PORT", "2525"),
		MailtrapSMTPUser:   strings.TrimSpace(os.Getenv("MAILTRAP_SMTP_USER")),
		MailtrapSMTPPass:   strings.TrimSpace(os.Getenv("MAILTRAP_SMTP_PASS")),
		MailFrom:           envOr("MAIL_FROM", "no-reply@paysplit.test"),
		SchedulerSecret:    strings.TrimSpace(os.Getenv("SCHEDULER_SECRET")),
		SentryDSN:          strings.TrimSpace(os.Getenv("SENTRY_DSN")),
	}

	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}

	rawSupa := strings.TrimSpace(os.Getenv("SUPABASE_URL"))
	if rawSupa != "" {
		origin, err := NormalizeOrigin(rawSupa)
		if err != nil {
			return Config{}, fmt.Errorf("invalid SUPABASE_URL: %w", err)
		}
		cfg.SupabaseOrigin = origin
		cfg.SupabaseJWKSURL = envOr("SUPABASE_JWKS_URL", origin+"/auth/v1/.well-known/jwks.json")
		cfg.SupabaseIssuer = envOr("SUPABASE_JWT_ISSUER", origin+"/auth/v1")
	}

	if rawOrigins := strings.TrimSpace(os.Getenv("CORS_ALLOW_ORIGINS")); rawOrigins != "" {
		for _, o := range strings.Split(rawOrigins, ",") {
			if s := strings.TrimSpace(o); s != "" {
				cfg.CORSAllowOrigins = append(cfg.CORSAllowOrigins, s)
			}
		}
	} else {
		cfg.CORSAllowOrigins = []string{"http://localhost:3000", "http://localhost:5173"}
		if cfg.PublicBaseURL != "" {
			cfg.CORSAllowOrigins = append(cfg.CORSAllowOrigins, cfg.PublicBaseURL)
		}
	}

	if rawKey := strings.TrimSpace(os.Getenv("PII_ENCRYPTION_KEY")); rawKey != "" {
		sum := sha256.Sum256([]byte(rawKey))
		cfg.PIIEncryptionKey = sum[:]
	}

	return cfg, nil
}

// NormalizeOrigin strips any trailing path (such as /rest/v1/) and returns scheme://host.
func NormalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("must include scheme and host")
	}
	return u.Scheme + "://" + u.Host, nil
}

func envOr(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}
