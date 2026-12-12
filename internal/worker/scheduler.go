package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/notify"
	"github.com/muhsar27/paysplit-api/internal/provider"
)

const JobTypeSendEmail = "send_email"

var lagosLoc = func() *time.Location {
	loc, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		return time.FixedZone("WAT", 3600)
	}
	return loc
}()

// TickSummary reports what an idempotent scheduler tick executed.
type TickSummary struct {
	RecoveredStaleJobs int64 `json:"recovered_stale_jobs"`
	SweptReceipts      int   `json:"swept_receipts"`
	RemindersSent      int   `json:"reminders_sent"`
	SummariesSent      int   `json:"summaries_sent"`
	TransfersChecked   int   `json:"transfers_checked"`
	TransfersSettled   int   `json:"transfers_settled"`
	IssuesRecorded     int   `json:"issues_recorded"`
	LedgerGlobalSum    int64 `json:"ledger_global_sum"`
}

// RunSchedulerTick executes all idempotent background tasks (Brief §9 & §11):
// 1. Recover stale outbox locks
// 2. Sweep confirmed salary receipts missing an auto_split job
// 3. Emit upcoming-split reminders (Africa/Lagos, clamped day 31)
// 4. Emit monthly split summaries on day 1 (Africa/Lagos)
// 5. Reconcile non-final transfers against the payment provider
func (w *Worker) RunSchedulerTick(ctx context.Context, now time.Time) (TickSummary, error) {
	var sum TickSummary

	// 1. Recover stale jobs
	recovered, err := w.RecoverStaleJobs(ctx, 2*time.Minute)
	if err != nil {
		return sum, err
	}
	sum.RecoveredStaleJobs = recovered

	// 2. Sweep confirmed receipts missing a split_run or auto_split job
	swept, err := w.sweepUnsplitReceipts(ctx)
	if err != nil {
		return sum, err
	}
	sum.SweptReceipts = swept

	// 3. Upcoming-split reminders (day before or day of expected_salary_day in Africa/Lagos)
	if w.Notifier != nil {
		rem, _ := w.sendUpcomingSplitReminders(ctx, now)
		sum.RemindersSent = rem

		// 4. Monthly summary on 1st of month in Africa/Lagos
		if now.In(lagosLoc).Day() == 1 {
			ms, _ := w.sendMonthlySummaries(ctx, now)
			sum.SummariesSent = ms
		}
	}

	// 5. Reconcile non-final transfers against PaymentProvider
	checked, settled, issues, err := w.Engine.ReconcileTransfers(ctx, "scheduler:tick")
	if err != nil {
		return sum, err
	}
	sum.TransfersChecked = checked
	sum.TransfersSettled = settled
	sum.IssuesRecorded = issues

	// Drain any newly recovered/swept jobs
	_, _ = w.DrainPending(ctx, 20)

	// Verify global ledger zero-sum
	gSum, err := ledger.VerifyGlobalZeroSum(ctx, w.Engine.Store.Pool)
	if err != nil {
		return sum, err
	}
	sum.LedgerGlobalSum = gSum
	return sum, nil
}

func (w *Worker) sweepUnsplitReceipts(ctx context.Context) (int, error) {
	rows, err := w.Engine.Store.Pool.Query(ctx, `
		SELECT sr.id
		FROM salary_receipts sr
		LEFT JOIN split_runs run ON run.salary_receipt_id = sr.id
		WHERE sr.status = 'confirmed' AND run.id IS NULL
		LIMIT 50
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	swept := 0
	for _, id := range ids {
		if err := w.Engine.Store.EnqueueOutboxJob(ctx, w.Engine.Store.Pool, JobTypeAutoSplit, "auto_split:"+id.String(), map[string]string{
			"receipt_id": id.String(),
		}); err == nil {
			swept++
		}
	}
	return swept, nil
}

func (w *Worker) sendUpcomingSplitReminders(ctx context.Context, now time.Time) (int, error) {
	local := now.In(lagosLoc)
	tomorrow := local.AddDate(0, 0, 1)
	lastOfMonth := time.Date(tomorrow.Year(), tomorrow.Month()+1, 0, 0, 0, 0, 0, lagosLoc).Day()
	monthKey := tomorrow.Format("2006-01")

	rows, err := w.Engine.Store.Pool.Query(ctx, `
		SELECT id, email, expected_salary_day
		FROM users
		WHERE kyc_status = 'approved' AND expected_salary_day IS NOT NULL
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	sent := 0
	for rows.Next() {
		var uid uuid.UUID
		var email string
		var day int16
		if err := rows.Scan(&uid, &email, &day); err != nil {
			continue
		}
		targetDay := int(day)
		if targetDay > lastOfMonth {
			targetDay = lastOfMonth
		}
		if targetDay == tomorrow.Day() {
			if err := w.Notifier.Emit(ctx, w.Engine.Store.Pool, notify.Event{
				UserID:      uid,
				Email:       email,
				EventKey:    "upcoming_split:" + monthKey,
				Category:    notify.CategoryUpcomingSplit,
				IsMandatory: false,
				Title:       "Upcoming PaySplit salary date",
				Body:        fmt.Sprintf("Your expected salary date (%s) is tomorrow. Active split rules will run automatically once your salary arrives and is confirmed.", tomorrow.Format("2006-01-02")),
			}); err == nil {
				sent++
			}
		}
	}
	return sent, nil
}

func (w *Worker) sendMonthlySummaries(ctx context.Context, now time.Time) (int, error) {
	local := now.In(lagosLoc)
	prevMonthStart := time.Date(local.Year(), local.Month()-1, 1, 0, 0, 0, 0, lagosLoc)
	currMonthStart := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, lagosLoc)
	monthKey := prevMonthStart.Format("2006-01")

	rows, err := w.Engine.Store.Pool.Query(ctx, `
		SELECT u.id, u.email,
		       COALESCE(SUM(sr.total_receipt_kobo), 0)::bigint,
		       COALESCE(SUM(sr.total_wallet_kobo + sr.total_beneficiary_kobo), 0)::bigint,
		       COUNT(sr.id)::bigint
		FROM users u
		JOIN split_runs sr ON sr.user_id = u.id
		WHERE sr.created_at >= $1 AND sr.created_at < $2
		GROUP BY u.id, u.email
	`, prevMonthStart, currMonthStart)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	sent := 0
	for rows.Next() {
		var uid uuid.UUID
		var email string
		var totalSalary, totalAlloc, runCount int64
		if err := rows.Scan(&uid, &email, &totalSalary, &totalAlloc, &runCount); err != nil {
			continue
		}
		if err := w.Notifier.Emit(ctx, w.Engine.Store.Pool, notify.Event{
			UserID:      uid,
			Email:       email,
			EventKey:    "monthly_summary:" + monthKey,
			Category:    notify.CategoryMonthlySummary,
			IsMandatory: false,
			Title:       "Your PaySplit Monthly Summary (" + monthKey + ")",
			Body:        fmt.Sprintf("In %s you completed %d split run(s) totaling %d kobo received and %d kobo allocated.", monthKey, runCount, totalSalary, totalAlloc),
		}); err == nil {
			sent++
		}
	}
	return sent, nil
}

// ReconcileTransfers compares non-final local transfers against the payment provider by reference.
// Resolves pending/retrying transfers when provider has reached a terminal state, and records
// any mismatches into reconciliation_issues (Brief §11).
func (e *Engine) ReconcileTransfers(ctx context.Context, requestID string) (checked, settled, issues int, err error) {
	rows, err := e.Store.Pool.Query(ctx, `
		SELECT id, provider, provider_reference, status, amount_kobo
		FROM transfers
		WHERE provider = $1
		  AND (status IN ('pending', 'retrying') OR updated_at > now() - interval '24 hours')
		ORDER BY updated_at ASC
		LIMIT 100
	`, e.Payments.Name())
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()

	type row struct {
		id     uuid.UUID
		prov   string
		ref    string
		status string
		amount int64
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.prov, &r.ref, &r.status, &r.amount); err == nil {
			list = append(list, r)
		}
	}

	for _, tr := range list {
		checked++
		ver, verErr := e.Payments.VerifyTransfer(ctx, tr.ref)
		if errors.Is(verErr, provider.ErrTransferNotFound) {
			if tr.status == "success" {
				// Severe mismatch: local says success, provider has no record!
				e.recordReconciliationIssue(ctx, tr.id, tr.prov, tr.ref, tr.status, "not_found", "missing_at_provider", map[string]any{"amount_kobo": tr.amount})
				issues++
			}
			continue
		}
		if verErr != nil {
			continue // transient network error; skip without false alarm
		}

		// Local non-final, provider terminal -> reconcile automatically!
		if (tr.status == "pending" || tr.status == "retrying") && (ver.Status == "success" || ver.Status == "failed" || ver.Status == "reversed") {
			if err := e.FinalizeTransfer(ctx, tr.ref, ver.Status, ver.ProviderTransferCode, ver.FailureReason, requestID); err == nil {
				settled++
			}
			continue
		}

		// Local terminal, provider disagrees -> record mismatch in reconciliation_issues!
		if tr.status != ver.Status && tr.status != "pending" && tr.status != "retrying" {
			if tr.status == "success" && ver.Status == "reversed" {
				if err := e.FinalizeTransfer(ctx, tr.ref, "reversed", ver.ProviderTransferCode, ver.FailureReason, requestID); err == nil {
					settled++
				}
				continue
			}
			e.recordReconciliationIssue(ctx, tr.id, tr.prov, tr.ref, tr.status, ver.Status, "status_mismatch", map[string]any{
				"transfer_code": ver.ProviderTransferCode,
				"reason":        ver.FailureReason,
			})
			issues++
		}
	}
	return checked, settled, issues, nil
}

func (e *Engine) recordReconciliationIssue(ctx context.Context, transferID uuid.UUID, prov, ref, localSt, provSt, issueType string, details map[string]any) {
	b, _ := json.Marshal(details)
	_, _ = e.Store.Pool.Exec(ctx, `
		INSERT INTO reconciliation_issues (transfer_id, provider, provider_reference, local_status, provider_status, issue_type, details)
		SELECT $1, $2, $3, $4, $5, $6, $7::jsonb
		WHERE NOT EXISTS (
			SELECT 1 FROM reconciliation_issues
			WHERE provider_reference = $3 AND issue_type = $6 AND resolved_at IS NULL
		)
	`, transferID, prov, ref, localSt, provSt, issueType, string(b))
}
