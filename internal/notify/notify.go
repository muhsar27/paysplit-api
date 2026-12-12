package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/smtp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/muhsar27/paysplit-api/internal/db"
)

const (
	CategoryVerificationResult = "verification_result"
	CategorySalaryReceived     = "salary_received"
	CategorySplitResult        = "split_result"
	CategorySkippedRule        = "skipped_rule"
	CategoryTransferFailed     = "transfer_failed"
	CategoryTransferRetrying   = "transfer_retrying"
	CategoryReceipt            = "receipt"
	CategoryUpcomingSplit      = "upcoming_split"
	CategoryMonthlySummary     = "monthly_summary"
)

// EmailMessage is a provider-agnostic transactional email.
type EmailMessage struct {
	To      string
	Subject string
	Body    string
}

// Mailer abstracts transactional email delivery (Mailtrap SMTP in sandbox, fake in tests).
type Mailer interface {
	Send(ctx context.Context, msg EmailMessage) error
}

// MailtrapSMTPMailer delivers emails via Mailtrap SMTP with >= 1.1s pacing (D-010)
// to stay safely under Mailtrap's free-tier per-second rate limit.
type MailtrapSMTPMailer struct {
	host     string
	port     string
	user     string
	pass     string
	from     string
	mu       sync.Mutex
	lastSent time.Time
}

func NewMailtrapSMTPMailer(host, port, user, pass, from string) *MailtrapSMTPMailer {
	return &MailtrapSMTPMailer{
		host: host,
		port: port,
		user: user,
		pass: pass,
		from: from,
	}
}

func (m *MailtrapSMTPMailer) Send(ctx context.Context, msg EmailMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if wait := 1100*time.Millisecond - time.Since(m.lastSent); wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}

	raw := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=\"utf-8\"\r\n\r\n%s\r\n",
		m.from, msg.To, sanitizeHeader(msg.Subject), msg.Body)
	auth := smtp.PlainAuth("", m.user, m.pass, m.host)
	err := smtp.SendMail(m.host+":"+m.port, auth, m.from, []string{msg.To}, []byte(raw))
	if err == nil {
		m.lastSent = time.Now()
	}
	return err
}

func sanitizeHeader(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// NoopMailer records emails in memory when SMTP is not configured (or during tests).
type NoopMailer struct {
	mu   sync.Mutex
	Sent []EmailMessage
}

func (n *NoopMailer) Send(_ context.Context, msg EmailMessage) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.Sent = append(n.Sent, msg)
	return nil
}

// Event describes an in-app + email notification deduped by (user_id, event_key, channel).
type Event struct {
	UserID      uuid.UUID
	Email       string
	EventKey    string
	Category    string
	IsMandatory bool
	Title       string
	Body        string
	Metadata    map[string]any
}

// Service manages deduplicated in-app notifications and Mailer delivery.
type Service struct {
	Pool   *pgxpool.Pool
	Mailer Mailer
	Logger *slog.Logger
}

func NewService(pool *pgxpool.Pool, mailer Mailer, logger *slog.Logger) *Service {
	if mailer == nil {
		mailer = &NoopMailer{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{Pool: pool, Mailer: mailer, Logger: logger}
}

// Emit stores an in-app notification and, when permitted by mandatory/optional prefs,
// records and sends the deduplicated email notification. Never exposes raw PII.
func (s *Service) Emit(ctx context.Context, q db.Querier, ev Event) error {
	if q == nil {
		q = s.Pool
	}
	meta := []byte("{}")
	if ev.Metadata != nil {
		if b, err := json.Marshal(ev.Metadata); err == nil {
			meta = b
		}
	}

	// 1. In-app notification (deduped by unique constraint)
	_, err := q.Exec(ctx, `
		INSERT INTO notifications (user_id, event_key, channel, category, is_mandatory, title, body, metadata)
		VALUES ($1, $2, 'in_app', $3, $4, $5, $6, $7::jsonb)
		ON CONFLICT (user_id, event_key, channel) DO NOTHING
	`, ev.UserID, ev.EventKey, ev.Category, ev.IsMandatory, ev.Title, ev.Body, string(meta))
	if err != nil {
		return err
	}

	// 2. Email notification (check optional prefs when not mandatory)
	if ev.Email == "" {
		return nil
	}
	if !ev.IsMandatory {
		if allowed, _ := s.optionalEmailAllowed(ctx, q, ev.UserID, ev.Category); !allowed {
			return nil
		}
	}

	tag, err := q.Exec(ctx, `
		INSERT INTO notifications (user_id, event_key, channel, category, is_mandatory, title, body, metadata)
		VALUES ($1, $2, 'email', $3, $4, $5, $6, $7::jsonb)
		ON CONFLICT (user_id, event_key, channel) DO NOTHING
	`, ev.UserID, ev.EventKey, ev.Category, ev.IsMandatory, ev.Title, ev.Body, string(meta))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // Already sent/enqueued for this event_key
	}

	// Enqueue send_email outbox job so SMTP pacing/retries stay asynchronous and reliable.
	payload, _ := json.Marshal(map[string]string{
		"user_id":   ev.UserID.String(),
		"event_key": ev.EventKey,
		"to":        ev.Email,
		"subject":   ev.Title,
		"body":      ev.Body,
	})
	_, err = q.Exec(ctx, `
		INSERT INTO outbox (job_type, dedupe_key, payload)
		VALUES ('send_email', $1, $2::jsonb)
		ON CONFLICT (dedupe_key) DO NOTHING
	`, "email:"+ev.UserID.String()+":"+ev.EventKey, string(payload))
	return err
}

// DeliverEmail sends the email via Mailer and marks sent_at on the notification row.
func (s *Service) DeliverEmail(ctx context.Context, userID uuid.UUID, eventKey, to, subject, body string) error {
	if err := s.Mailer.Send(ctx, EmailMessage{To: to, Subject: subject, Body: body}); err != nil {
		return err
	}
	_, _ = s.Pool.Exec(ctx, `
		UPDATE notifications SET sent_at = now()
		WHERE user_id = $1 AND event_key = $2 AND channel = 'email'
	`, userID, eventKey)
	return nil
}

func (s *Service) optionalEmailAllowed(ctx context.Context, q db.Querier, userID uuid.UUID, category string) (bool, error) {
	var raw []byte
	if err := q.QueryRow(ctx, `SELECT notification_prefs FROM users WHERE id = $1`, userID).Scan(&raw); err != nil {
		return true, err
	}
	var prefs map[string]bool
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return true, nil
	}
	key := "email_" + category
	if v, ok := prefs[key]; ok {
		return v, nil
	}
	return true, nil
}
