package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/muhsar27/paysplit-api/internal/audit"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/eligibility"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/notify"
	"github.com/muhsar27/paysplit-api/internal/provider"
	"github.com/muhsar27/paysplit-api/internal/split"
)

var (
	ErrReceiptNotFound   = errors.New("salary receipt not found")
	ErrReceiptIneligible = errors.New("user is not eligible to split salary")
	ErrNoActiveRules     = errors.New("user has no active split rules")
	ErrCollectionMissing = errors.New("active collection account not found")
)

// Engine orchestrates salary confirmation, split execution, and transfer state finalization.
// Core package: imports only provider ports, never concrete provider adapters.
type Engine struct {
	Store    *db.Store
	Payments provider.PaymentProvider
	Notifier *notify.Service
	Logger   *slog.Logger
}

func NewEngine(store *db.Store, payments provider.PaymentProvider, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		Store:    store,
		Payments: payments,
		Logger:   logger,
	}
}

// ConfirmSalaryCredit atomically dedupes the webhook event, credits clearing -> collection once,
// creates the salary_receipts row & user transaction projection, and enqueues auto_split in the same DB tx.
func (e *Engine) ConfirmSalaryCredit(ctx context.Context, evt provider.PaymentWebhookEvent, rawBody []byte, requestID string) (db.SalaryReceipt, bool, error) {
	if evt.AmountKobo <= 0 || evt.ProviderReference == "" {
		return db.SalaryReceipt{}, false, fmt.Errorf("invalid salary credit event")
	}

	tx, err := e.Store.Pool.Begin(ctx)
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}
	defer tx.Rollback(ctx)

	inserted, err := e.Store.RecordWebhookEvent(ctx, tx, e.Payments.Name(), evt.EventKey, evt.EventType, rawBody)
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}
	if !inserted {
		// Duplicate webhook event — strictly idempotent no-op.
		return db.SalaryReceipt{}, false, tx.Commit(ctx)
	}

	// Idempotency check by provider_reference even if event_key differed.
	var existing db.SalaryReceipt
	err = tx.QueryRow(ctx, `
		SELECT id, user_id, collection_account_id, provider, provider_reference,
		       amount_kobo, fee_kobo, currency, environment, ledger_transaction_id,
		       status, status_reason, received_at, created_at
		FROM salary_receipts WHERE provider_reference = $1
	`, evt.ProviderReference).Scan(
		&existing.ID, &existing.UserID, &existing.CollectionAccountID, &existing.Provider, &existing.ProviderReference,
		&existing.AmountKobo, &existing.FeeKobo, &existing.Currency, &existing.Environment, &existing.LedgerTransactionID,
		&existing.Status, &existing.StatusReason, &existing.ReceivedAt, &existing.CreatedAt,
	)
	if err == nil {
		return existing, false, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return db.SalaryReceipt{}, false, err
	}

	ca, err := e.Store.GetCollectionAccountByNumber(ctx, tx, evt.AccountNumber)
	if errors.Is(err, db.ErrNotFound) || ca.Status != "active" {
		return db.SalaryReceipt{}, false, ErrCollectionMissing
	}
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}

	clearingID, err := ledger.GetAccountIDByCode(ctx, tx, ledger.SystemClearingCodeNGN)
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}

	ledgerTxID, err := ledger.PostTransaction(ctx, tx, ledger.PostInput{
		Reference:   "salary_credit:" + evt.ProviderReference,
		TxType:      ledger.TxTypeSalaryCredit,
		Description: "Confirmed salary payment into collection account",
		Metadata: map[string]any{
			"provider_reference": evt.ProviderReference,
			"account_number":     ca.AccountNumber,
			"environment":        evt.Environment,
		},
		Entries: []ledger.EntryInput{
			{AccountID: clearingID, AmountKobo: -evt.AmountKobo},
			{AccountID: ca.LedgerAccountID, AmountKobo: evt.AmountKobo},
		},
	})
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}

	cur := evt.Currency
	if cur == "" {
		cur = "NGN"
	}
	env := evt.Environment
	if env == "" {
		env = "test"
	}

	var rec db.SalaryReceipt
	err = tx.QueryRow(ctx, `
		INSERT INTO salary_receipts (
			user_id, collection_account_id, provider, provider_reference,
			amount_kobo, fee_kobo, currency, environment, ledger_transaction_id, status
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'confirmed')
		RETURNING id, user_id, collection_account_id, provider, provider_reference,
		          amount_kobo, fee_kobo, currency, environment, ledger_transaction_id,
		          status, status_reason, received_at, created_at
	`, ca.UserID, ca.ID, e.Payments.Name(), evt.ProviderReference,
		evt.AmountKobo, evt.FeeKobo, cur, env, ledgerTxID).Scan(
		&rec.ID, &rec.UserID, &rec.CollectionAccountID, &rec.Provider, &rec.ProviderReference,
		&rec.AmountKobo, &rec.FeeKobo, &rec.Currency, &rec.Environment, &rec.LedgerTransactionID,
		&rec.Status, &rec.StatusReason, &rec.ReceivedAt, &rec.CreatedAt,
	)
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}

	// User-facing transaction projection.
	_, err = tx.Exec(ctx, `
		INSERT INTO transactions (
			user_id, reference, tx_type, status, amount_kobo, fee_kobo, currency,
			source_label, destination_label, salary_receipt_id, provider_reference, description
		) VALUES ($1,$2,'salary_received','successful',$3,$4,$5,$6,$7,$8,$9,$10)
	`, ca.UserID, "tx_sal_"+rec.ID.String(), rec.AmountKobo, rec.FeeKobo, cur,
		"Employer / Salary Pay-in", ca.BankName+" ("+ca.AccountNumber+")",
		rec.ID, rec.ProviderReference, "Confirmed salary payment")
	if err != nil {
		return db.SalaryReceipt{}, false, err
	}

	// Link admin_payins record if this pay-in was initiated by an admin.
	_, _ = tx.Exec(ctx, `
		UPDATE admin_payins
		SET status = 'confirmed', salary_receipt_id = $2, updated_at = now()
		WHERE provider_reference = $1
	`, rec.ProviderReference, rec.ID)

	// Enqueue auto_split(receipt) in the SAME DB transaction (Brief §9).
	if err := e.Store.EnqueueOutboxJob(ctx, tx, JobTypeAutoSplit, "auto_split:"+rec.ID.String(), map[string]string{
		"receipt_id": rec.ID.String(),
	}); err != nil {
		return db.SalaryReceipt{}, false, err
	}

	_ = audit.Log(ctx, tx, audit.Entry{
		ActorID:      &ca.UserID,
		ActorRole:    "system",
		Action:       "salary.confirmed",
		ResourceType: "salary_receipt",
		ResourceID:   rec.ID.String(),
		Metadata: map[string]any{
			"amount_kobo":        rec.AmountKobo,
			"provider_reference": rec.ProviderReference,
			"environment":        rec.Environment,
		},
		RequestID: requestID,
	})

	if err := tx.Commit(ctx); err != nil {
		return db.SalaryReceipt{}, false, err
	}
	if e.Notifier != nil {
		if u, err := e.Store.GetUserByID(ctx, e.Store.Pool, rec.UserID); err == nil {
			_ = e.Notifier.Emit(ctx, e.Store.Pool, notify.Event{
				UserID:      rec.UserID,
				Email:       u.Email,
				EventKey:    "salary_received:" + rec.ID.String(),
				Category:    notify.CategorySalaryReceived,
				IsMandatory: true,
				Title:       "Salary payment confirmed",
				Body:        fmt.Sprintf("Your salary payment of %d kobo (ref: %s) has been confirmed.", rec.AmountKobo, rec.ProviderReference),
			})
		}
	}
	return rec, true, nil
}

// ExecuteSplitForReceipt atomically computes allocations, writes split_runs, split_lines,
// wallet allocations, beneficiary payout_hold reserves, transfers, and outbox transfer jobs.
// Enforces at-most-one run per receipt via FOR UPDATE + UNIQUE(salary_receipt_id).
func (e *Engine) ExecuteSplitForReceipt(ctx context.Context, receiptID uuid.UUID, triggerType, requestID string) (db.SplitRun, bool, error) {
	tx, err := e.Store.Pool.Begin(ctx)
	if err != nil {
		return db.SplitRun{}, false, err
	}
	defer tx.Rollback(ctx)

	// Lock the salary receipt row to serialize auto vs manual and concurrent Run Now races.
	var rec db.SalaryReceipt
	err = tx.QueryRow(ctx, `
		SELECT id, user_id, collection_account_id, provider, provider_reference,
		       amount_kobo, fee_kobo, currency, environment, ledger_transaction_id,
		       status, status_reason, received_at, created_at
		FROM salary_receipts
		WHERE id = $1
		FOR UPDATE
	`, receiptID).Scan(
		&rec.ID, &rec.UserID, &rec.CollectionAccountID, &rec.Provider, &rec.ProviderReference,
		&rec.AmountKobo, &rec.FeeKobo, &rec.Currency, &rec.Environment, &rec.LedgerTransactionID,
		&rec.Status, &rec.StatusReason, &rec.ReceivedAt, &rec.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.SplitRun{}, false, ErrReceiptNotFound
	}
	if err != nil {
		return db.SplitRun{}, false, err
	}

	// If this receipt already has a split run, return it without re-splitting (Brief §3 & §9).
	if existingRun, err := e.Store.GetSplitRunByReceiptID(ctx, tx, rec.ID); err == nil {
		return existingRun, false, tx.Commit(ctx)
	} else if !errors.Is(err, db.ErrNotFound) {
		return db.SplitRun{}, false, err
	}

	// Verify eligibility (Brief §9: ineligible receipts stay unsplit and user is told why).
	user, err := e.Store.GetUserByID(ctx, tx, rec.UserID)
	if err != nil {
		return db.SplitRun{}, false, err
	}
	tier := "unverified"
	if user.KYCStatus == "approved" {
		tier = "verified"
	}
	limCfg, err := e.Store.GetLimitsByTier(ctx, tx, tier)
	if err != nil {
		return db.SplitRun{}, false, err
	}
	limits := eligibility.Limits{PerTransactionKobo: limCfg.PerTransactionKobo, DailyLimitKobo: limCfg.DailyLimitKobo}
	if err := eligibility.Check(eligibility.Subject{EmailVerified: user.EmailVerified, KYCStatus: user.KYCStatus}, limits, eligibility.ActionExecuteSplit, 0); err != nil {
		_, _ = tx.Exec(ctx, `UPDATE salary_receipts SET status = 'unsplit_ineligible', status_reason = $2 WHERE id = $1`, rec.ID, err.Error())
		_ = tx.Commit(ctx)
		return db.SplitRun{}, false, fmt.Errorf("%w: %v", ErrReceiptIneligible, err)
	}

	// Load active split rules in deterministic order.
	dbRules, err := e.Store.ListSplitRulesByUser(ctx, tx, rec.UserID, "active")
	if err != nil {
		return db.SplitRun{}, false, err
	}
	if len(dbRules) == 0 {
		_, _ = tx.Exec(ctx, `UPDATE salary_receipts SET status = 'unsplit_no_rules', status_reason = 'no active split rules configured' WHERE id = $1`, rec.ID)
		_ = tx.Commit(ctx)
		return db.SplitRun{}, false, ErrNoActiveRules
	}

	ca, err := e.Store.GetCollectionAccountByUser(ctx, tx, rec.UserID)
	if err != nil {
		return db.SplitRun{}, false, err
	}
	payoutHoldID, err := ledger.GetAccountIDByCode(ctx, tx, ledger.SystemPayoutHoldCodeNGN)
	if err != nil {
		return db.SplitRun{}, false, err
	}

	// Map DB rules to pure split.Rule slice and run Allocate().
	pureRules := make([]split.Rule, 0, len(dbRules))
	ruleMap := make(map[string]db.SplitRule, len(dbRules))
	for _, r := range dbRules {
		var destID uuid.UUID
		if r.DestinationType == "wallet" && r.WalletID != nil {
			destID = *r.WalletID
		} else if r.BeneficiaryID != nil {
			destID = *r.BeneficiaryID
		}
		var fixed int64
		if r.FixedAmountKobo != nil {
			fixed = *r.FixedAmountKobo
		}
		var bps int32
		if r.PercentageBps != nil {
			bps = *r.PercentageBps
		}
		pureRules = append(pureRules, split.Rule{
			ID:               r.ID.String(),
			Name:             r.Name,
			DestinationType:  r.DestinationType,
			DestinationID:    destID.String(),
			DestinationName:  r.DestinationName,
			AllocationMethod: r.AllocationMethod,
			FixedAmountKobo:  fixed,
			PercentageBps:    bps,
			Priority:         r.Priority,
			CreatedAt:        r.CreatedAt,
		})
		ruleMap[r.ID.String()] = r
	}

	plan := split.Allocate(rec.AmountKobo, pureRules)

	var run db.SplitRun
	err = tx.QueryRow(ctx, `
		INSERT INTO split_runs (
			user_id, salary_receipt_id, trigger_type, total_receipt_kobo,
			total_wallet_kobo, total_beneficiary_kobo, remainder_kobo, status
		) VALUES ($1,$2,$3,$4,$5,$6,$7,'pending')
		RETURNING id, user_id, salary_receipt_id, trigger_type, total_receipt_kobo,
		          total_wallet_kobo, total_beneficiary_kobo, remainder_kobo, status, created_at, updated_at
	`, rec.UserID, rec.ID, triggerType, plan.ReceiptKobo,
		plan.TotalWalletKobo, plan.TotalBeneficiaryKobo, plan.RemainderKobo).Scan(
		&run.ID, &run.UserID, &run.SalaryReceiptID, &run.TriggerType, &run.TotalReceiptKobo,
		&run.TotalWalletKobo, &run.TotalBeneficiaryKobo, &run.RemainderKobo, &run.Status, &run.CreatedAt, &run.UpdatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			existingRun, gErr := e.Store.GetSplitRunByReceiptID(ctx, e.Store.Pool, rec.ID)
			return existingRun, false, gErr
		}
		return db.SplitRun{}, false, err
	}

	var lineStatuses []string
	var actualWalletTotal, actualBenefTotal, actualAllocTotal int64

	for _, line := range plan.Lines {
		srcRule := ruleMap[line.Rule.ID]
		destUUID := uuid.MustParse(line.Rule.DestinationID)

		if line.Status == split.LineStatusSkipped {
			_, err := tx.Exec(ctx, `
				INSERT INTO split_lines (
					split_run_id, split_rule_id, rule_name, destination_type, destination_id, destination_name,
					priority, allocation_method, requested_kobo, available_kobo, allocated_kobo, status, skip_reason
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,0,'skipped',$11)
			`, run.ID, srcRule.ID, srcRule.Name, srcRule.DestinationType, destUUID, srcRule.DestinationName,
				srcRule.Priority, srcRule.AllocationMethod, line.RequestedKobo, line.AvailableKobo, line.SkipReason)
			if err != nil {
				return db.SplitRun{}, false, err
			}
			lineStatuses = append(lineStatuses, "skipped")
			continue
		}

		if srcRule.DestinationType == split.DestWallet {
			wl, err := e.Store.GetWalletByIDForUser(ctx, tx, destUUID, rec.UserID)
			if err != nil {
				return db.SplitRun{}, false, fmt.Errorf("wallet %s missing: %w", destUUID, err)
			}
			ltxID, err := ledger.PostTransaction(ctx, tx, ledger.PostInput{
				Reference:   fmt.Sprintf("wallet_alloc:%s:%s", run.ID, srcRule.ID),
				TxType:      ledger.TxTypeWalletAllocation,
				Description: "Salary split allocation to wallet " + wl.Name,
				Metadata:    map[string]any{"split_run_id": run.ID.String(), "wallet_id": wl.ID.String()},
				Entries: []ledger.EntryInput{
					{AccountID: ca.LedgerAccountID, AmountKobo: -line.AllocatedKobo},
					{AccountID: wl.LedgerAccountID, AmountKobo: line.AllocatedKobo},
				},
			})
			if err != nil {
				return db.SplitRun{}, false, err
			}

			var splitLineID uuid.UUID
			err = tx.QueryRow(ctx, `
				INSERT INTO split_lines (
					split_run_id, split_rule_id, rule_name, destination_type, destination_id, destination_name,
					priority, allocation_method, requested_kobo, available_kobo, allocated_kobo, status, ledger_transaction_id
				) VALUES ($1,$2,$3,'wallet',$4,$5,$6,$7,$8,$9,$10,'successful',$11)
				RETURNING id
			`, run.ID, srcRule.ID, srcRule.Name, wl.ID, wl.Name, srcRule.Priority, srcRule.AllocationMethod,
				line.RequestedKobo, line.AvailableKobo, line.AllocatedKobo, ltxID).Scan(&splitLineID)
			if err != nil {
				return db.SplitRun{}, false, err
			}

			_, err = tx.Exec(ctx, `
				INSERT INTO transactions (
					user_id, reference, tx_type, status, amount_kobo, fee_kobo, currency,
					source_label, destination_label, wallet_id, split_run_id, split_line_id, salary_receipt_id, description
				) VALUES ($1,$2,'wallet_allocation','successful',$3,0,'NGN',$4,$5,$6,$7,$8,$9,$10)
			`, rec.UserID, "tx_wa_"+splitLineID.String(), line.AllocatedKobo,
				"Salary Collection Account", "Wallet: "+wl.Name, wl.ID, run.ID, splitLineID, rec.ID,
				"Split rule: "+srcRule.Name)
			if err != nil {
				return db.SplitRun{}, false, err
			}

			actualWalletTotal += line.AllocatedKobo
			actualAllocTotal += line.AllocatedKobo
			lineStatuses = append(lineStatuses, "successful")
			continue
		}

		// External beneficiary transfer: check per-transaction limit first.
		if err := eligibility.Check(eligibility.Subject{EmailVerified: user.EmailVerified, KYCStatus: user.KYCStatus}, limits, eligibility.ActionExternalTransfer, line.AllocatedKobo); err != nil {
			_, err := tx.Exec(ctx, `
				INSERT INTO split_lines (
					split_run_id, split_rule_id, rule_name, destination_type, destination_id, destination_name,
					priority, allocation_method, requested_kobo, available_kobo, allocated_kobo, status, skip_reason
				) VALUES ($1,$2,$3,'beneficiary',$4,$5,$6,$7,$8,$9,0,'skipped','limit_exceeded')
			`, run.ID, srcRule.ID, srcRule.Name, destUUID, srcRule.DestinationName, srcRule.Priority,
				srcRule.AllocationMethod, line.RequestedKobo, line.AvailableKobo)
			if err != nil {
				return db.SplitRun{}, false, err
			}
			lineStatuses = append(lineStatuses, "skipped")
			continue
		}

		benef, err := e.Store.GetBeneficiaryByIDForUser(ctx, tx, destUUID, rec.UserID)
		if err != nil {
			return db.SplitRun{}, false, fmt.Errorf("beneficiary %s missing: %w", destUUID, err)
		}

		// Reserve funds: collection -> payout_hold inside the same DB transaction (Brief §6 & §8).
		holdTxID, err := ledger.PostTransaction(ctx, tx, ledger.PostInput{
			Reference:   fmt.Sprintf("transfer_reserve:%s:%s", run.ID, srcRule.ID),
			TxType:      ledger.TxTypeTransferReserve,
			Description: "Reserve funds for beneficiary transfer to " + benef.Name,
			Metadata:    map[string]any{"split_run_id": run.ID.String(), "beneficiary_id": benef.ID.String()},
			Entries: []ledger.EntryInput{
				{AccountID: ca.LedgerAccountID, AmountKobo: -line.AllocatedKobo},
				{AccountID: payoutHoldID, AmountKobo: line.AllocatedKobo},
			},
		})
		if err != nil {
			return db.SplitRun{}, false, err
		}

		var splitLineID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO split_lines (
				split_run_id, split_rule_id, rule_name, destination_type, destination_id, destination_name,
				priority, allocation_method, requested_kobo, available_kobo, allocated_kobo, status, ledger_transaction_id
			) VALUES ($1,$2,$3,'beneficiary',$4,$5,$6,$7,$8,$9,$10,'pending',$11)
			RETURNING id
		`, run.ID, srcRule.ID, srcRule.Name, benef.ID, benef.Name, srcRule.Priority, srcRule.AllocationMethod,
			line.RequestedKobo, line.AvailableKobo, line.AllocatedKobo, holdTxID).Scan(&splitLineID)
		if err != nil {
			return db.SplitRun{}, false, err
		}

		// Generate and store provider_reference ONCE before any provider call (Brief §8).
		provRef := "ps_trf_" + uuid.NewString()
		var transferID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO transfers (
				user_id, split_run_id, split_line_id, beneficiary_id, provider,
				provider_reference, recipient_code, amount_kobo, fee_kobo, currency, status, hold_ledger_tx_id
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,0,'NGN','pending',$9)
			RETURNING id
		`, rec.UserID, run.ID, splitLineID, benef.ID, e.Payments.Name(),
			provRef, benef.ProviderRecipientCode, line.AllocatedKobo, holdTxID).Scan(&transferID)
		if err != nil {
			return db.SplitRun{}, false, err
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO transactions (
				user_id, reference, tx_type, status, amount_kobo, fee_kobo, currency,
				source_label, destination_label, beneficiary_id, split_run_id, split_line_id,
				transfer_id, salary_receipt_id, provider_reference, description
			) VALUES ($1,$2,'beneficiary_transfer','pending',$3,0,'NGN',$4,$5,$6,$7,$8,$9,$10,$11,$12)
		`, rec.UserID, "tx_trf_"+transferID.String(), line.AllocatedKobo,
			"Salary Collection Account", fmt.Sprintf("%s (%s ****%s)", benef.Name, benef.BankName, benef.AccountNumberLast4),
			benef.ID, run.ID, splitLineID, transferID, rec.ID, provRef, "Split rule: "+srcRule.Name)
		if err != nil {
			return db.SplitRun{}, false, err
		}

		// Enqueue outbox transfer job in the SAME DB transaction (Brief §8).
		if err := e.Store.EnqueueOutboxJob(ctx, tx, JobTypeExecuteTransfer, "transfer:"+transferID.String(), map[string]string{
			"transfer_id": transferID.String(),
		}); err != nil {
			return db.SplitRun{}, false, err
		}

		actualBenefTotal += line.AllocatedKobo
		actualAllocTotal += line.AllocatedKobo
		lineStatuses = append(lineStatuses, "pending")
	}

	overallStatus := split.ComputeOverallStatus(lineStatuses)
	remainder := rec.AmountKobo - actualAllocTotal

	err = tx.QueryRow(ctx, `
		UPDATE split_runs
		SET total_wallet_kobo = $2, total_beneficiary_kobo = $3, remainder_kobo = $4, status = $5, updated_at = now()
		WHERE id = $1
		RETURNING id, user_id, salary_receipt_id, trigger_type, total_receipt_kobo,
		          total_wallet_kobo, total_beneficiary_kobo, remainder_kobo, status, created_at, updated_at
	`, run.ID, actualWalletTotal, actualBenefTotal, remainder, overallStatus).Scan(
		&run.ID, &run.UserID, &run.SalaryReceiptID, &run.TriggerType, &run.TotalReceiptKobo,
		&run.TotalWalletKobo, &run.TotalBeneficiaryKobo, &run.RemainderKobo, &run.Status, &run.CreatedAt, &run.UpdatedAt,
	)
	if err != nil {
		return db.SplitRun{}, false, err
	}

	_, err = tx.Exec(ctx, `UPDATE salary_receipts SET status = 'split', status_reason = '' WHERE id = $1`, rec.ID)
	if err != nil {
		return db.SplitRun{}, false, err
	}
	_, _ = tx.Exec(ctx, `UPDATE admin_payins SET split_run_id = $2, updated_at = now() WHERE salary_receipt_id = $1`, rec.ID, run.ID)

	_ = audit.Log(ctx, tx, audit.Entry{
		ActorID:      &rec.UserID,
		ActorRole:    "system",
		Action:       "split_run.executed",
		ResourceType: "split_run",
		ResourceID:   run.ID.String(),
		Metadata: map[string]any{
			"salary_receipt_id":      rec.ID.String(),
			"trigger_type":           triggerType,
			"total_wallet_kobo":      actualWalletTotal,
			"total_beneficiary_kobo": actualBenefTotal,
			"remainder_kobo":         remainder,
			"status":                 run.Status,
		},
		RequestID: requestID,
	})

	if err := tx.Commit(ctx); err != nil {
		return db.SplitRun{}, false, err
	}
	if e.Notifier != nil {
		_ = e.Notifier.Emit(ctx, e.Store.Pool, notify.Event{
			UserID:      rec.UserID,
			Email:       user.Email,
			EventKey:    "split_result:" + run.ID.String(),
			Category:    notify.CategorySplitResult,
			IsMandatory: true,
			Title:       "Salary split " + run.Status,
			Body:        fmt.Sprintf("Split run %s completed with status %s (wallets=%d kobo, beneficiaries=%d kobo, remainder=%d kobo).", run.ID, run.Status, run.TotalWalletKobo, run.TotalBeneficiaryKobo, run.RemainderKobo),
		})
		for _, l := range plan.Lines {
			if l.Status == split.LineStatusSkipped {
				_ = e.Notifier.Emit(ctx, e.Store.Pool, notify.Event{
					UserID:      rec.UserID,
					Email:       user.Email,
					EventKey:    fmt.Sprintf("skipped_rule:%s:%s", run.ID, l.Rule.ID),
					Category:    notify.CategorySkippedRule,
					IsMandatory: true,
					Title:       "Split rule skipped: " + l.Rule.Name,
					Body:        fmt.Sprintf("Rule %s was skipped (%s): requested %d kobo, available %d kobo.", l.Rule.Name, l.SkipReason, l.RequestedKobo, l.AvailableKobo),
				})
			}
		}
	}
	return run, true, nil
}

// FinalizeTransfer transitions a transfer monotonically to success, failed, or reversed,
// settles or releases the payout_hold ledger balance, and recomputes split_runs.status.
// Never regresses a final status (Brief §8).
func (e *Engine) FinalizeTransfer(ctx context.Context, providerRef, targetStatus, transferCode, failureReason, requestID string) error {
	tx, err := e.Store.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var tr db.Transfer
	err = tx.QueryRow(ctx, `
		SELECT id, user_id, split_run_id, split_line_id, beneficiary_id, provider,
		       provider_reference, provider_transfer_code, recipient_code, amount_kobo,
		       fee_kobo, currency, status, attempts, last_error, hold_ledger_tx_id,
		       final_ledger_tx_id, created_at, updated_at
		FROM transfers
		WHERE provider_reference = $1
		FOR UPDATE
	`, providerRef).Scan(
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

	// Enforce monotonic state transitions — NEVER regress final statuses.
	switch targetStatus {
	case "success":
		if tr.Status != "pending" && tr.Status != "retrying" {
			return tx.Commit(ctx)
		}
	case "failed":
		if tr.Status != "pending" && tr.Status != "retrying" {
			return tx.Commit(ctx)
		}
	case "reversed":
		if tr.Status != "success" && tr.Status != "pending" && tr.Status != "retrying" {
			return tx.Commit(ctx)
		}
	default:
		return tx.Commit(ctx)
	}

	payoutHoldID, err := ledger.GetAccountIDByCode(ctx, tx, ledger.SystemPayoutHoldCodeNGN)
	if err != nil {
		return err
	}
	clearingID, err := ledger.GetAccountIDByCode(ctx, tx, ledger.SystemClearingCodeNGN)
	if err != nil {
		return err
	}
	ca, err := e.Store.GetCollectionAccountByUser(ctx, tx, tr.UserID)
	if err != nil {
		return err
	}

	var finalLedgerTxID uuid.UUID
	var lineStatus, txStatus string

	switch targetStatus {
	case "success":
		// Hold -> Clearing
		finalLedgerTxID, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
			Reference:   "transfer_settle:" + tr.ProviderReference,
			TxType:      ledger.TxTypeTransferSettlement,
			Description: "Beneficiary transfer settled",
			Metadata:    map[string]any{"transfer_id": tr.ID.String(), "provider_reference": tr.ProviderReference},
			Entries: []ledger.EntryInput{
				{AccountID: payoutHoldID, AmountKobo: -tr.AmountKobo},
				{AccountID: clearingID, AmountKobo: tr.AmountKobo},
			},
		})
		lineStatus = "successful"
		txStatus = "successful"
	case "failed":
		// Failure releases hold: Hold -> Collection
		finalLedgerTxID, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
			Reference:   "transfer_release:" + tr.ProviderReference,
			TxType:      ledger.TxTypeTransferRelease,
			Description: "Beneficiary transfer failed; hold released back to collection account",
			Metadata:    map[string]any{"transfer_id": tr.ID.String(), "reason": failureReason},
			Entries: []ledger.EntryInput{
				{AccountID: payoutHoldID, AmountKobo: -tr.AmountKobo},
				{AccountID: ca.LedgerAccountID, AmountKobo: tr.AmountKobo},
			},
		})
		lineStatus = "failed"
		txStatus = "failed"
	case "reversed":
		if tr.Status == "success" {
			// Settled transfer reversed: Clearing -> Collection
			finalLedgerTxID, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
				Reference:   "transfer_reverse:" + tr.ProviderReference,
				TxType:      ledger.TxTypeReversal,
				Description: "Beneficiary transfer reversed back to collection account",
				ReversalOf:  tr.FinalLedgerTxID,
				Metadata:    map[string]any{"transfer_id": tr.ID.String(), "reason": failureReason},
				Entries: []ledger.EntryInput{
					{AccountID: clearingID, AmountKobo: -tr.AmountKobo},
					{AccountID: ca.LedgerAccountID, AmountKobo: tr.AmountKobo},
				},
			})
		} else {
			// Still in hold: Hold -> Collection
			finalLedgerTxID, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
				Reference:   "transfer_release:" + tr.ProviderReference,
				TxType:      ledger.TxTypeTransferRelease,
				Description: "Beneficiary transfer reversed before settlement; hold released",
				Entries: []ledger.EntryInput{
					{AccountID: payoutHoldID, AmountKobo: -tr.AmountKobo},
					{AccountID: ca.LedgerAccountID, AmountKobo: tr.AmountKobo},
				},
			})
		}
		lineStatus = "failed"
		txStatus = "reversed"
	}
	if err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		UPDATE transfers
		SET status = $2,
		    provider_transfer_code = COALESCE(NULLIF($3::text, ''), provider_transfer_code),
		    last_error = $4,
		    final_ledger_tx_id = $5,
		    updated_at = now()
		WHERE id = $1
	`, tr.ID, targetStatus, transferCode, failureReason, finalLedgerTxID)
	if err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		UPDATE split_lines
		SET status = $2, updated_at = now()
		WHERE id = $1
	`, tr.SplitLineID, lineStatus)
	if err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		UPDATE transactions
		SET status = $2, failure_reason = $3, updated_at = now()
		WHERE transfer_id = $1
	`, tr.ID, txStatus, failureReason)
	if err != nil {
		return err
	}

	if err := e.recomputeSplitRunStatusTx(ctx, tx, tr.SplitRunID); err != nil {
		return err
	}

	_ = audit.Log(ctx, tx, audit.Entry{
		ActorID:      &tr.UserID,
		ActorRole:    "system",
		Action:       "transfer." + targetStatus,
		ResourceType: "transfer",
		ResourceID:   tr.ID.String(),
		Metadata: map[string]any{
			"provider_reference": tr.ProviderReference,
			"amount_kobo":        tr.AmountKobo,
			"reason":             failureReason,
		},
		RequestID: requestID,
	})

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if e.Notifier != nil {
		if u, err := e.Store.GetUserByID(ctx, e.Store.Pool, tr.UserID); err == nil {
			switch targetStatus {
			case "success":
				_ = e.Notifier.Emit(ctx, e.Store.Pool, notify.Event{
					UserID:      tr.UserID,
					Email:       u.Email,
					EventKey:    "receipt:" + tr.ID.String(),
					Category:    notify.CategoryReceipt,
					IsMandatory: true,
					Title:       "Disbursement receipt (" + tr.ProviderReference + ")",
					Body:        fmt.Sprintf("Your beneficiary disbursement of %d kobo (ref: %s) succeeded.", tr.AmountKobo, tr.ProviderReference),
				})
			case "failed", "reversed":
				_ = e.Notifier.Emit(ctx, e.Store.Pool, notify.Event{
					UserID:      tr.UserID,
					Email:       u.Email,
					EventKey:    "transfer_failed:" + tr.ID.String() + ":" + targetStatus,
					Category:    notify.CategoryTransferFailed,
					IsMandatory: true,
					Title:       "Beneficiary transfer " + targetStatus,
					Body:        fmt.Sprintf("Transfer %s for %d kobo %s (%s). Funds have been returned to your salary collection account.", tr.ProviderReference, tr.AmountKobo, targetStatus, failureReason),
				})
			}
		}
	}
	return nil
}

// MarkTransferRetrying sets an uncertain/transient transfer to retrying (never success or failure).
func (e *Engine) MarkTransferRetrying(ctx context.Context, transferID uuid.UUID, errMsg string) error {
	tx, err := e.Store.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var lineID, userID uuid.UUID
	var provRef string
	err = tx.QueryRow(ctx, `
		UPDATE transfers
		SET status = 'retrying', last_error = $2, updated_at = now()
		WHERE id = $1 AND status IN ('pending', 'retrying')
		RETURNING split_line_id, user_id, provider_reference
	`, transferID, errMsg).Scan(&lineID, &userID, &provRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}

	_, _ = tx.Exec(ctx, `UPDATE split_lines SET status = 'retrying', updated_at = now() WHERE id = $1 AND status IN ('pending', 'retrying')`, lineID)
	_, _ = tx.Exec(ctx, `UPDATE transactions SET status = 'retrying', failure_reason = $2, updated_at = now() WHERE transfer_id = $1 AND status IN ('pending', 'retrying')`, transferID, errMsg)
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if e.Notifier != nil {
		if u, err := e.Store.GetUserByID(ctx, e.Store.Pool, userID); err == nil {
			_ = e.Notifier.Emit(ctx, e.Store.Pool, notify.Event{
				UserID:      userID,
				Email:       u.Email,
				EventKey:    "transfer_retrying:" + transferID.String(),
				Category:    notify.CategoryTransferRetrying,
				IsMandatory: true,
				Title:       "Transfer delayed — retrying",
				Body:        fmt.Sprintf("Transfer %s encountered a temporary provider delay and is being reconciled/retried safely.", provRef),
			})
		}
	}
	return nil
}

func (e *Engine) recomputeSplitRunStatusTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) error {
	rows, err := tx.Query(ctx, `
		SELECT status, destination_type, allocated_kobo
		FROM split_lines
		WHERE split_run_id = $1
	`, runID)
	if err != nil {
		return err
	}
	defer rows.Close()

	var statuses []string
	var walletOK, benefOK int64
	for rows.Next() {
		var st, dest string
		var amt int64
		if err := rows.Scan(&st, &dest, &amt); err != nil {
			return err
		}
		statuses = append(statuses, st)
		if st == "successful" || st == "pending" || st == "retrying" {
			if dest == split.DestWallet {
				walletOK += amt
			} else {
				benefOK += amt
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	overall := split.ComputeOverallStatus(statuses)
	totalAllocated := walletOK + benefOK
	_, err = tx.Exec(ctx, `
		UPDATE split_runs
		SET total_wallet_kobo = $2::bigint,
		    total_beneficiary_kobo = $3::bigint,
		    remainder_kobo = total_receipt_kobo - $4::bigint,
		    status = $5,
		    updated_at = now()
		WHERE id = $1
	`, runID, walletOK, benefOK, totalAllocated, overall)
	return err
}

// HandlePaymentWebhook processes any normalized Paystack webhook event idempotently.
func (e *Engine) HandlePaymentWebhook(ctx context.Context, evt provider.PaymentWebhookEvent, rawBody []byte, requestID string) (bool, error) {
	switch evt.EventType {
	case "salary_credit":
		_, created, err := e.ConfirmSalaryCredit(ctx, evt, rawBody, requestID)
		return created, err
	case "transfer_success", "transfer_failed", "transfer_reversed":
		tx, err := e.Store.Pool.Begin(ctx)
		if err != nil {
			return false, err
		}
		inserted, err := e.Store.RecordWebhookEvent(ctx, tx, e.Payments.Name(), evt.EventKey, evt.EventType, rawBody)
		if err != nil {
			_ = tx.Rollback(ctx)
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		if !inserted {
			return false, nil
		}
		target := map[string]string{
			"transfer_success":  "success",
			"transfer_failed":   "failed",
			"transfer_reversed": "reversed",
		}[evt.EventType]
		return true, e.FinalizeTransfer(ctx, evt.ProviderReference, target, "", evt.FailureReason, requestID)
	default:
		return false, nil
	}
}
