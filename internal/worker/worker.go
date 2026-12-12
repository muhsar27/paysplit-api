package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/notify"
	"github.com/muhsar27/paysplit-api/internal/provider"
)

const (
	JobTypeAutoSplit        = "auto_split"
	JobTypeExecuteTransfer  = "execute_transfer"
	JobTypeProvisionAccount = "provision_collection_account"
)

type OutboxJob struct {
	ID          uuid.UUID
	JobType     string
	Payload     []byte
	Attempts    int
	MaxAttempts int
}

// Worker claims transactional outbox rows using FOR UPDATE SKIP LOCKED and processes them safely.
type Worker struct {
	ID          string
	Engine      *Engine
	Notifier    *notify.Service
	ProvisionFn func(ctx context.Context, userID uuid.UUID, requestID string) error
	Logger      *slog.Logger
	BaseBackoff time.Duration
}

func NewWorker(workerID string, engine *Engine, provisionFn func(ctx context.Context, userID uuid.UUID, requestID string) error, logger *slog.Logger) *Worker {
	if workerID == "" {
		workerID = "worker-" + uuid.NewString()[:8]
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Worker{
		ID:          workerID,
		Engine:      engine,
		ProvisionFn: provisionFn,
		Logger:      logger,
		BaseBackoff: 5 * time.Second,
	}
}

// RunLoop continuously polls the outbox and recovers stale processing locks until ctx is canceled.
func (w *Worker) RunLoop(ctx context.Context, pollInterval time.Duration) {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	recoveryTick := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = w.DrainPending(ctx, 20)
			recoveryTick++
			if recoveryTick%15 == 0 {
				_, _ = w.RecoverStaleJobs(ctx, 2*time.Minute)
			}
		}
	}
}

// RecoverStaleJobs resets outbox rows stuck in 'processing' longer than staleAfter back to 'pending'.
func (w *Worker) RecoverStaleJobs(ctx context.Context, staleAfter time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-staleAfter)
	tag, err := w.Engine.Store.Pool.Exec(ctx, `
		UPDATE outbox
		SET status = 'pending', locked_at = NULL, locked_by = NULL, next_run_at = now(), updated_at = now()
		WHERE status = 'processing' AND locked_at < $1
	`, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// DrainPending processes up to maxJobs immediately ready outbox jobs.
func (w *Worker) DrainPending(ctx context.Context, maxJobs int) (int, error) {
	processed := 0
	for processed < maxJobs {
		ran, err := w.ClaimAndProcessOne(ctx)
		if err != nil {
			return processed, err
		}
		if !ran {
			break
		}
		processed++
	}
	return processed, nil
}

// ClaimAndProcessOne claims one ready job via FOR UPDATE SKIP LOCKED, executes it outside the lock,
// and marks it done or reschedules with exponential backoff on transient errors.
func (w *Worker) ClaimAndProcessOne(ctx context.Context) (bool, error) {
	job, found, err := w.claimOne(ctx)
	if err != nil || !found {
		return false, err
	}

	execErr := w.dispatch(ctx, job)
	if execErr == nil {
		_, err = w.Engine.Store.Pool.Exec(ctx, `
			UPDATE outbox SET status = 'done', locked_at = NULL, locked_by = NULL, last_error = '', updated_at = now()
			WHERE id = $1
		`, job.ID)
		return true, err
	}

	// Retry with exponential backoff until MaxAttempts, then fail permanently.
	if job.Attempts >= job.MaxAttempts {
		_, err = w.Engine.Store.Pool.Exec(ctx, `
			UPDATE outbox SET status = 'failed', locked_at = NULL, locked_by = NULL, last_error = $2, updated_at = now()
			WHERE id = $1
		`, job.ID, execErr.Error())
		return true, err
	}

	delay := w.backoff(job.Attempts)
	_, err = w.Engine.Store.Pool.Exec(ctx, `
		UPDATE outbox
		SET status = 'pending', locked_at = NULL, locked_by = NULL,
		    last_error = $2, next_run_at = $3, updated_at = now()
		WHERE id = $1
	`, job.ID, execErr.Error(), time.Now().UTC().Add(delay))
	return true, err
}

func (w *Worker) claimOne(ctx context.Context) (OutboxJob, bool, error) {
	tx, err := w.Engine.Store.Pool.Begin(ctx)
	if err != nil {
		return OutboxJob{}, false, err
	}
	defer tx.Rollback(ctx)

	var job OutboxJob
	err = tx.QueryRow(ctx, `
		SELECT id, job_type, payload, attempts, max_attempts
		FROM outbox
		WHERE status = 'pending' AND next_run_at <= now()
		ORDER BY next_run_at ASC, created_at ASC
		FOR UPDATE SKIP LOCKED
		LIMIT 1
	`).Scan(&job.ID, &job.JobType, &job.Payload, &job.Attempts, &job.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return OutboxJob{}, false, nil
	}
	if err != nil {
		return OutboxJob{}, false, err
	}

	job.Attempts++
	_, err = tx.Exec(ctx, `
		UPDATE outbox
		SET status = 'processing', locked_at = now(), locked_by = $2, attempts = $3, updated_at = now()
		WHERE id = $1
	`, job.ID, w.ID, job.Attempts)
	if err != nil {
		return OutboxJob{}, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return OutboxJob{}, false, err
	}
	return job, true, nil
}

func (w *Worker) dispatch(ctx context.Context, job OutboxJob) error {
	switch job.JobType {
	case JobTypeAutoSplit:
		var p struct {
			ReceiptID string `json:"receipt_id"`
		}
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return nil // malformed payload; do not loop forever
		}
		rid, err := uuid.Parse(p.ReceiptID)
		if err != nil {
			return nil
		}
		_, _, err = w.Engine.ExecuteSplitForReceipt(ctx, rid, "auto", "outbox:"+job.ID.String())
		if errors.Is(err, ErrReceiptIneligible) || errors.Is(err, ErrNoActiveRules) || errors.Is(err, ErrReceiptNotFound) {
			// Expected business outcomes: receipt stays unsplit and user is informed; job is done.
			return nil
		}
		return err

	case JobTypeExecuteTransfer:
		var p struct {
			TransferID string `json:"transfer_id"`
		}
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return nil
		}
		tid, err := uuid.Parse(p.TransferID)
		if err != nil {
			return nil
		}
		return w.executeTransferJob(ctx, tid, job.Attempts >= job.MaxAttempts, "outbox:"+job.ID.String())

	case JobTypeProvisionAccount:
		if w.ProvisionFn == nil {
			return nil
		}
		var p struct {
			UserID string `json:"user_id"`
		}
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return nil
		}
		uid, err := uuid.Parse(p.UserID)
		if err != nil {
			return nil
		}
		return w.ProvisionFn(ctx, uid, "outbox:"+job.ID.String())

	case JobTypeSendEmail:
		if w.Notifier == nil {
			return nil
		}
		var p struct {
			UserID   string `json:"user_id"`
			EventKey string `json:"event_key"`
			To       string `json:"to"`
			Subject  string `json:"subject"`
			Body     string `json:"body"`
		}
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return nil
		}
		uid, err := uuid.Parse(p.UserID)
		if err != nil {
			return nil
		}
		return w.Notifier.DeliverEmail(ctx, uid, p.EventKey, p.To, p.Subject, p.Body)

	default:
		w.Logger.Warn("unknown outbox job type", "job_type", job.JobType, "job_id", job.ID)
		return nil
	}
}

// executeTransferJob guarantees at-most-once beneficiary payout (Brief §8 & §14):
// 1. Reuses the pre-stored provider_reference on every attempt.
// 2. If a prior attempt already started (tr.Attempts > 0, e.g. timeout or worker crash),
//    ALWAYS calls VerifyTransfer FIRST before ever retrying Transfer().
// 3. Increments tr.Attempts in DB BEFORE calling Transfer() so a mid-call crash triggers VerifyTransfer on recovery.
// 4. Never displays uncertain/timeout outcomes as success or failure (marks 'retrying').
func (w *Worker) executeTransferJob(ctx context.Context, transferID uuid.UUID, isFinalAttempt bool, requestID string) error {
	var tr db.Transfer
	err := w.Engine.Store.Pool.QueryRow(ctx, `
		SELECT id, user_id, split_run_id, split_line_id, beneficiary_id, provider,
		       provider_reference, provider_transfer_code, recipient_code, amount_kobo,
		       fee_kobo, currency, status, attempts, last_error, hold_ledger_tx_id,
		       final_ledger_tx_id, created_at, updated_at
		FROM transfers
		WHERE id = $1
	`, transferID).Scan(
		&tr.ID, &tr.UserID, &tr.SplitRunID, &tr.SplitLineID, &tr.BeneficiaryID, &tr.Provider,
		&tr.ProviderReference, &tr.ProviderTransferCode, &tr.RecipientCode, &tr.AmountKobo,
		&tr.FeeKobo, &tr.Currency, &tr.Status, &tr.Attempts, &tr.LastError, &tr.HoldLedgerTxID,
		&tr.FinalLedgerTxID, &tr.CreatedAt, &tr.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Already finalized — never pay twice.
	if tr.Status == "success" || tr.Status == "failed" || tr.Status == "reversed" {
		return nil
	}

	// CRITICAL INVARIANT: VerifyTransfer BEFORE any retry when a prior attempt occurred.
	if tr.Attempts > 0 {
		ver, verErr := w.Engine.Payments.VerifyTransfer(ctx, tr.ProviderReference)
		if verErr == nil {
			switch ver.Status {
			case "success", "failed", "reversed":
				return w.Engine.FinalizeTransfer(ctx, tr.ProviderReference, ver.Status, ver.ProviderTransferCode, ver.FailureReason, requestID)
			default:
				// Still pending at provider — never call Transfer() again; mark retrying and recheck later.
				_ = w.Engine.MarkTransferRetrying(ctx, tr.ID, "transfer still pending at provider")
				return fmt.Errorf("transfer %s still pending at provider", tr.ProviderReference)
			}
		}
		if !errors.Is(verErr, provider.ErrTransferNotFound) {
			// Uncertain verify failure (network/timeout/5xx) — do NOT blindly resend Transfer()!
			_ = w.Engine.MarkTransferRetrying(ctx, tr.ID, "verify failed: "+verErr.Error())
			return verErr
		}
		// ErrTransferNotFound proves provider never recorded the previous attempt -> safe to retry Transfer().
	}

	// Record attempt BEFORE issuing provider call so a crash mid-request triggers VerifyTransfer on recovery.
	_, err = w.Engine.Store.Pool.Exec(ctx, `
		UPDATE transfers SET attempts = attempts + 1, updated_at = now() WHERE id = $1
	`, tr.ID)
	if err != nil {
		return err
	}

	res, callErr := w.Engine.Payments.Transfer(ctx, provider.TransferInput{
		Reference:     tr.ProviderReference,
		RecipientCode: tr.RecipientCode,
		AmountKobo:    tr.AmountKobo,
		Currency:      tr.Currency,
		Reason:        "PaySplit automated salary split",
	})
	if callErr != nil {
		if errors.Is(callErr, provider.ErrProviderRejected) {
			// Definitive permanent rejection -> release hold back to collection account.
			return w.Engine.FinalizeTransfer(ctx, tr.ProviderReference, "failed", "", callErr.Error(), requestID)
		}
		// Transient error or timeout -> show 'retrying', NEVER mark success or failure prematurely.
		_ = w.Engine.MarkTransferRetrying(ctx, tr.ID, callErr.Error())
		if isFinalAttempt {
			// Even on exhausted retries after an uncertain timeout, do NOT mark failed without verification.
			w.Logger.Error("transfer retries exhausted with uncertain outcome; needs reconciliation",
				"transfer_id", tr.ID, "provider_reference", tr.ProviderReference, "err", callErr)
		}
		return callErr
	}

	switch res.Status {
	case "success", "failed", "reversed":
		return w.Engine.FinalizeTransfer(ctx, tr.ProviderReference, res.Status, res.ProviderTransferCode, res.FailureReason, requestID)
	default:
		// Pending asynchronously at provider (webhook or reconciliation will finalize).
		_, _ = w.Engine.Store.Pool.Exec(ctx, `
			UPDATE transfers SET provider_transfer_code = $2, updated_at = now() WHERE id = $1
		`, tr.ID, res.ProviderTransferCode)
		return nil
	}
}

func (w *Worker) backoff(attempt int) time.Duration {
	mult := math.Pow(2, float64(attempt-1))
	d := time.Duration(mult) * w.BaseBackoff
	if d > 5*time.Minute {
		return 5 * time.Minute
	}
	return d
}
