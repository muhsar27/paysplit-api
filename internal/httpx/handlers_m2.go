package httpx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/audit"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/eligibility"
	"github.com/muhsar27/paysplit-api/internal/provider"
	"github.com/muhsar27/paysplit-api/internal/reports"
	"github.com/muhsar27/paysplit-api/internal/split"
	"github.com/muhsar27/paysplit-api/internal/worker"
)

type salaryReceiptResponse struct {
	ID                uuid.UUID `json:"id"`
	Provider          string    `json:"provider"`
	ProviderReference string    `json:"provider_reference"`
	AmountKobo        int64     `json:"amount_kobo"`
	FeeKobo           int64     `json:"fee_kobo"`
	Currency          string    `json:"currency"`
	Environment       string    `json:"environment"`
	Status            string    `json:"status"`
	StatusReason      string    `json:"status_reason,omitempty"`
	ReceivedAt        time.Time `json:"received_at"`
}

func mapSalaryReceipt(r db.SalaryReceipt) salaryReceiptResponse {
	return salaryReceiptResponse{
		ID:                r.ID,
		Provider:          r.Provider,
		ProviderReference: r.ProviderReference,
		AmountKobo:        r.AmountKobo,
		FeeKobo:           r.FeeKobo,
		Currency:          r.Currency,
		Environment:       r.Environment,
		Status:            r.Status,
		StatusReason:      r.StatusReason,
		ReceivedAt:        r.ReceivedAt,
	}
}

type splitLineResponse struct {
	ID               uuid.UUID `json:"id"`
	SplitRuleID      uuid.UUID `json:"split_rule_id"`
	RuleName         string    `json:"rule_name"`
	DestinationType  string    `json:"destination_type"`
	DestinationID    uuid.UUID `json:"destination_id"`
	DestinationName  string    `json:"destination_name"`
	Priority         int16     `json:"priority"`
	AllocationMethod string    `json:"allocation_method"`
	RequestedKobo    int64     `json:"requested_kobo"`
	AvailableKobo    int64     `json:"available_kobo"`
	AllocatedKobo    int64     `json:"allocated_kobo"`
	Status           string    `json:"status"`
	SkipReason       string    `json:"skip_reason,omitempty"`
}

type splitRunResponse struct {
	ID                   uuid.UUID           `json:"id"`
	SalaryReceiptID      uuid.UUID           `json:"salary_receipt_id"`
	TriggerType          string              `json:"trigger_type"`
	TotalReceiptKobo     int64               `json:"total_receipt_kobo"`
	TotalWalletKobo      int64               `json:"total_wallet_kobo"`
	TotalBeneficiaryKobo int64               `json:"total_beneficiary_kobo"`
	RemainderKobo        int64               `json:"remainder_kobo"`
	Status               string              `json:"status"`
	Lines                []splitLineResponse `json:"lines,omitempty"`
	CreatedAt            time.Time           `json:"created_at"`
}

func mapSplitRun(run db.SplitRun, lines []db.SplitLine) splitRunResponse {
	mapped := make([]splitLineResponse, 0, len(lines))
	for _, l := range lines {
		mapped = append(mapped, splitLineResponse{
			ID:               l.ID,
			SplitRuleID:      l.SplitRuleID,
			RuleName:         l.RuleName,
			DestinationType:  l.DestinationType,
			DestinationID:    l.DestinationID,
			DestinationName:  l.DestinationName,
			Priority:         l.Priority,
			AllocationMethod: l.AllocationMethod,
			RequestedKobo:    l.RequestedKobo,
			AvailableKobo:    l.AvailableKobo,
			AllocatedKobo:    l.AllocatedKobo,
			Status:           l.Status,
			SkipReason:       l.SkipReason,
		})
	}
	return splitRunResponse{
		ID:                   run.ID,
		SalaryReceiptID:      run.SalaryReceiptID,
		TriggerType:          run.TriggerType,
		TotalReceiptKobo:     run.TotalReceiptKobo,
		TotalWalletKobo:      run.TotalWalletKobo,
		TotalBeneficiaryKobo: run.TotalBeneficiaryKobo,
		RemainderKobo:        run.RemainderKobo,
		Status:               run.Status,
		Lines:                mapped,
		CreatedAt:            run.CreatedAt,
	}
}

type transactionResponse struct {
	ID                uuid.UUID  `json:"id"`
	Reference         string     `json:"reference"`
	TxType            string     `json:"tx_type"`
	Status            string     `json:"status"`
	AmountKobo        int64      `json:"amount_kobo"`
	FeeKobo           int64      `json:"fee_kobo"`
	Currency          string     `json:"currency"`
	SourceLabel       string     `json:"source_label"`
	DestinationLabel  string     `json:"destination_label"`
	WalletID          *uuid.UUID `json:"wallet_id"`
	BeneficiaryID     *uuid.UUID `json:"beneficiary_id"`
	SplitRunID        *uuid.UUID `json:"split_run_id"`
	ProviderReference string     `json:"provider_reference,omitempty"`
	Description       string     `json:"description"`
	FailureReason     string     `json:"failure_reason,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

func mapTransaction(t db.Transaction) transactionResponse {
	return transactionResponse{
		ID:                t.ID,
		Reference:         t.Reference,
		TxType:            t.TxType,
		Status:            t.Status,
		AmountKobo:        t.AmountKobo,
		FeeKobo:           t.FeeKobo,
		Currency:          t.Currency,
		SourceLabel:       t.SourceLabel,
		DestinationLabel:  t.DestinationLabel,
		WalletID:          t.WalletID,
		BeneficiaryID:     t.BeneficiaryID,
		SplitRunID:        t.SplitRunID,
		ProviderReference: t.ProviderReference,
		Description:       t.Description,
		FailureReason:     t.FailureReason,
		CreatedAt:         t.CreatedAt,
	}
}

type adminPayInResponse struct {
	ID                uuid.UUID         `json:"id"`
	AdminUserID       uuid.UUID         `json:"admin_user_id"`
	TargetUserID      uuid.UUID         `json:"target_user_id"`
	AmountKobo        int64             `json:"amount_kobo"`
	ProviderReference string            `json:"provider_reference"`
	Environment       string            `json:"environment"`
	Status            string            `json:"status"`
	SalaryReceiptID   *uuid.UUID        `json:"salary_receipt_id"`
	SplitRun          *splitRunResponse `json:"split_run,omitempty"`
	CreatedAt         time.Time         `json:"created_at"`
}

// --- IDEMPOTENCY HELPER ---

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Server) checkIdempotency(w http.ResponseWriter, r *http.Request, userID uuid.UUID, scope string, rawBody []byte) (key, reqHash string, replayed bool, ok bool) {
	key = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		writeError(w, r, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key header is required (1-128 chars)", nil)
		return "", "", false, false
	}
	reqHash = hashBytes(rawBody)
	rec, err := s.Store.GetIdempotencyRecord(r.Context(), s.Store.Pool, userID, scope, key)
	if errors.Is(err, db.ErrNotFound) {
		return key, reqHash, false, true
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to check idempotency key", nil)
		return "", "", false, false
	}
	if rec.RequestHash != reqHash {
		writeError(w, r, http.StatusConflict, "idempotency_conflict", "Idempotency-Key already used with a different request payload", nil)
		return "", "", false, false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Idempotent-Replayed", "true")
	w.WriteHeader(rec.StatusCode)
	_, _ = w.Write(rec.ResponseBody)
	return key, reqHash, true, true
}

func (s *Server) writeIdempotentJSON(w http.ResponseWriter, r *http.Request, userID uuid.UUID, scope, key, reqHash string, status int, payload any) {
	b, _ := json.Marshal(payload)
	_ = s.Store.SaveIdempotencyRecord(r.Context(), s.Store.Pool, userID, scope, key, reqHash, status, b)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// --- PAYSTACK WEBHOOK ---

func (s *Server) handlePaystackWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "failed to read webhook body", nil)
		return
	}

	evt, err := s.Payments.HandleWebhook(r.Context(), rawBody, r.Header)
	if errors.Is(err, provider.ErrInvalidWebhookSig) {
		writeError(w, r, http.StatusUnauthorized, "invalid_signature", "invalid Paystack webhook signature", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid webhook payload", nil)
		return
	}

	processed, err := s.Engine.HandlePaymentWebhook(r.Context(), evt, rawBody, RequestIDFromContext(r.Context()))
	if errors.Is(err, worker.ErrCollectionMissing) {
		writeError(w, r, http.StatusUnprocessableEntity, "collection_account_not_found", "no active collection account matches webhook destination", nil)
		return
	}
	if err != nil {
		s.Logger.Error("paystack webhook processing failed", "err", err, "event_key", evt.EventKey, "request_id", RequestIDFromContext(r.Context()))
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to process webhook", nil)
		return
	}

	// Drain outbox jobs triggered by a newly confirmed salary receipt (auto_split + transfers).
	if processed && evt.EventType == "salary_credit" && s.Worker != nil {
		_, _ = s.Worker.DrainPending(r.Context(), 20)
	}

	status := "duplicate_ignored"
	if processed {
		status = "processed"
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

// --- SALARY RECEIPTS & SPLIT RUNS ---

func (s *Server) handleListSalaryReceipts(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	recs, err := s.Store.ListSalaryReceiptsByUser(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list salary receipts", nil)
		return
	}
	out := make([]salaryReceiptResponse, 0, len(recs))
	for _, rec := range recs {
		out = append(out, mapSalaryReceipt(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handlePreviewSplitRun(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		AmountKobo *int64 `json:"amount_kobo"`
	}
	rawBody, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
			return
		}
	}

	var amountKobo int64
	var receiptID *uuid.UUID
	if req.AmountKobo != nil {
		if *req.AmountKobo <= 0 {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "amount_kobo must be positive", nil)
			return
		}
		amountKobo = *req.AmountKobo
	} else {
		rec, err := s.Store.GetOldestUnsplitReceiptForUser(r.Context(), s.Store.Pool, au.ID)
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, r, http.StatusUnprocessableEntity, "no_unsplit_receipt", "no eligible unsplit salary receipt available; provide amount_kobo to simulate", nil)
			return
		}
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load unsplit salary receipt", nil)
			return
		}
		amountKobo = rec.AmountKobo
		id := rec.ID
		receiptID = &id
	}

	dbRules, err := s.Store.ListSplitRulesByUser(r.Context(), s.Store.Pool, au.ID, "active")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load active split rules", nil)
		return
	}

	pureRules := make([]split.Rule, 0, len(dbRules))
	for _, rl := range dbRules {
		var destID uuid.UUID
		if rl.DestinationType == "wallet" && rl.WalletID != nil {
			destID = *rl.WalletID
		} else if rl.BeneficiaryID != nil {
			destID = *rl.BeneficiaryID
		}
		var fixed int64
		if rl.FixedAmountKobo != nil {
			fixed = *rl.FixedAmountKobo
		}
		var bps int32
		if rl.PercentageBps != nil {
			bps = *rl.PercentageBps
		}
		pureRules = append(pureRules, split.Rule{
			ID:               rl.ID.String(),
			Name:             rl.Name,
			DestinationType:  rl.DestinationType,
			DestinationID:    destID.String(),
			DestinationName:  rl.DestinationName,
			AllocationMethod: rl.AllocationMethod,
			FixedAmountKobo:  fixed,
			PercentageBps:    bps,
			Priority:         rl.Priority,
			CreatedAt:        rl.CreatedAt,
		})
	}

	plan := split.Allocate(amountKobo, pureRules)
	lines := make([]map[string]any, 0, len(plan.Lines))
	for _, l := range plan.Lines {
		lines = append(lines, map[string]any{
			"split_rule_id":     l.Rule.ID,
			"rule_name":         l.Rule.Name,
			"destination_type":  l.Rule.DestinationType,
			"destination_id":    l.Rule.DestinationID,
			"destination_name":  l.Rule.DestinationName,
			"priority":          l.Rule.Priority,
			"allocation_method": l.Rule.AllocationMethod,
			"requested_kobo":    l.RequestedKobo,
			"available_kobo":    l.AvailableKobo,
			"allocated_kobo":    l.AllocatedKobo,
			"status":            l.Status,
			"skip_reason":       l.SkipReason,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"salary_receipt_id":      receiptID,
		"total_receipt_kobo":     plan.ReceiptKobo,
		"total_allocated_kobo":   plan.TotalAllocatedKobo,
		"total_wallet_kobo":      plan.TotalWalletKobo,
		"total_beneficiary_kobo": plan.TotalBeneficiaryKobo,
		"remainder_kobo":         plan.RemainderKobo,
		"expected_status":        plan.OverallStatus,
		"lines":                  lines,
	})
}

func (s *Server) handleRunNow(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "failed to read body", nil)
		return
	}

	idemKey, reqHash, replayed, ok := s.checkIdempotency(w, r, au.ID, "run_now", rawBody)
	if !ok || replayed {
		return
	}

	var req struct {
		SalaryReceiptID *uuid.UUID `json:"salary_receipt_id"`
	}
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &req); err != nil {
			writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
			return
		}
	}

	if _, err := s.checkUserEligibility(r.Context(), au.ID, eligibility.ActionExecuteSplit, 0); err != nil {
		writeEligibilityError(w, r, err)
		return
	}

	var rec db.SalaryReceipt
	if req.SalaryReceiptID != nil {
		rec, err = s.Store.GetSalaryReceiptByIDForUser(r.Context(), s.Store.Pool, *req.SalaryReceiptID, au.ID)
	} else {
		rec, err = s.Store.GetOldestUnsplitReceiptForUser(r.Context(), s.Store.Pool, au.ID)
	}
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusConflict, "no_unsplit_receipt", "no eligible unsplit salary receipt available", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load salary receipt", nil)
		return
	}

	run, created, err := s.Engine.ExecuteSplitForReceipt(r.Context(), rec.ID, "manual", RequestIDFromContext(r.Context()))
	if errors.Is(err, worker.ErrReceiptIneligible) {
		writeError(w, r, http.StatusForbidden, "kyc_required", err.Error(), nil)
		return
	}
	if errors.Is(err, worker.ErrNoActiveRules) {
		writeError(w, r, http.StatusUnprocessableEntity, "no_active_rules", "activate at least one split rule before running a split", nil)
		return
	}
	if err != nil {
		s.Logger.Error("manual split failed", "err", err, "receipt_id", rec.ID)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to execute split", nil)
		return
	}
	if !created {
		writeError(w, r, http.StatusConflict, "already_split", "this salary receipt has already been split", map[string]any{"split_run_id": run.ID})
		return
	}

	// Drain newly enqueued beneficiary transfer jobs.
	if s.Worker != nil {
		_, _ = s.Worker.DrainPending(r.Context(), 20)
	}

	freshRun, err := s.Store.GetSplitRunByIDForUser(r.Context(), s.Store.Pool, run.ID, au.ID)
	if err == nil {
		run = freshRun
	}
	lines, _ := s.Store.ListSplitLinesByRunID(r.Context(), s.Store.Pool, run.ID)
	s.writeIdempotentJSON(w, r, au.ID, "run_now", idemKey, reqHash, http.StatusCreated, mapSplitRun(run, lines))
}

func (s *Server) handleListSplitRuns(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	runs, err := s.Store.ListSplitRunsByUser(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list split runs", nil)
		return
	}
	out := make([]splitRunResponse, 0, len(runs))
	for _, run := range runs {
		out = append(out, mapSplitRun(run, nil))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleGetSplitRun(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	run, err := s.Store.GetSplitRunByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "split run not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load split run", nil)
		return
	}
	lines, err := s.Store.ListSplitLinesByRunID(r.Context(), s.Store.Pool, run.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load split lines", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapSplitRun(run, lines))
}

// --- TRANSACTION HISTORY & JSON RECEIPT ---

func (s *Server) handleListTransactions(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	q := r.URL.Query()
	filter := db.TransactionFilter{
		TxType: strings.TrimSpace(q.Get("type")),
		Status: strings.TrimSpace(q.Get("status")),
		Query:  strings.TrimSpace(q.Get("q")),
		Cursor: strings.TrimSpace(q.Get("cursor")),
	}
	if limStr := strings.TrimSpace(q.Get("limit")); limStr != "" {
		lim, err := strconv.Atoi(limStr)
		if err != nil || lim < 1 || lim > 100 {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "limit must be between 1 and 100", nil)
			return
		}
		filter.Limit = lim
	}
	if widStr := strings.TrimSpace(q.Get("wallet_id")); widStr != "" {
		wid, err := uuid.Parse(widStr)
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid wallet_id", nil)
			return
		}
		filter.WalletID = &wid
	}
	if bidStr := strings.TrimSpace(q.Get("beneficiary_id")); bidStr != "" {
		bid, err := uuid.Parse(bidStr)
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid beneficiary_id", nil)
			return
		}
		filter.BeneficiaryID = &bid
	}
	if fromStr := strings.TrimSpace(q.Get("from")); fromStr != "" {
		t, err := time.Parse(time.RFC3339, fromStr)
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "from must be RFC3339 timestamp", nil)
			return
		}
		filter.From = &t
	}
	if toStr := strings.TrimSpace(q.Get("to")); toStr != "" {
		t, err := time.Parse(time.RFC3339, toStr)
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "to must be RFC3339 timestamp", nil)
			return
		}
		filter.To = &t
	}

	txs, nextCursor, err := s.Store.ListTransactionsByUser(r.Context(), s.Store.Pool, au.ID, filter)
	if err != nil {
		if strings.Contains(err.Error(), "invalid cursor") {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid cursor", nil)
			return
		}
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to query transactions", nil)
		return
	}
	out := make([]transactionResponse, 0, len(txs))
	for _, t := range txs {
		out = append(out, mapTransaction(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":        out,
		"next_cursor": nextCursor,
	})
}

func (s *Server) handleGetTransaction(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	txRec, err := s.Store.GetTransactionByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "transaction not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load transaction", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapTransaction(txRec))
}

func (s *Server) handleGetTransactionReceipt(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	txRec, err := s.Store.GetTransactionByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "transaction not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load transaction", nil)
		return
	}
	if txRec.Status != "successful" {
		writeError(w, r, http.StatusConflict, "receipt_unavailable", "receipt is only available for completed transactions", map[string]any{"status": txRec.Status})
		return
	}

	issuedAt := s.NowFn().UTC()
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "pdf") {
		pdfBytes, err := reports.RenderReceiptPDF(reports.ReceiptData{
			TransactionID:     txRec.ID.String(),
			Reference:         txRec.Reference,
			TxType:            txRec.TxType,
			Status:            txRec.Status,
			AmountKobo:        txRec.AmountKobo,
			FeeKobo:           txRec.FeeKobo,
			Currency:          txRec.Currency,
			Source:            txRec.SourceLabel,
			Destination:       txRec.DestinationLabel,
			ProviderReference: txRec.ProviderReference,
			Description:       txRec.Description,
			TransactionDate:   txRec.CreatedAt,
			IssuedAt:          issuedAt,
		})
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to render PDF receipt", nil)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="paysplit-receipt-`+txRec.Reference+`.pdf"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(pdfBytes)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"transaction_id":     txRec.ID,
		"reference":          txRec.Reference,
		"tx_type":            txRec.TxType,
		"status":             txRec.Status,
		"amount_kobo":        txRec.AmountKobo,
		"fee_kobo":           txRec.FeeKobo,
		"currency":           txRec.Currency,
		"source":             txRec.SourceLabel,
		"destination":        txRec.DestinationLabel,
		"provider_reference": txRec.ProviderReference,
		"split_run_id":       txRec.SplitRunID,
		"description":        txRec.Description,
		"transaction_date":   txRec.CreatedAt,
		"issued_at":          issuedAt,
	})
}

// --- ADMIN PAY-INS ---

func (s *Server) handleListAdminPayIns(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.ListAdminPayIns(r.Context(), s.Store.Pool, 50)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list admin pay-ins", nil)
		return
	}
	out := make([]adminPayInResponse, 0, len(list))
	for _, p := range list {
		out = append(out, adminPayInResponse{
			ID:                p.ID,
			AdminUserID:       p.AdminUserID,
			TargetUserID:      p.TargetUserID,
			AmountKobo:        p.AmountKobo,
			ProviderReference: p.ProviderReference,
			Environment:       p.Environment,
			Status:            p.Status,
			SalaryReceiptID:   p.SalaryReceiptID,
			CreatedAt:         p.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleAdminPayIn(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "failed to read body", nil)
		return
	}

	idemKey, reqHash, replayed, ok := s.checkIdempotency(w, r, au.ID, "admin_payin", rawBody)
	if !ok || replayed {
		return
	}

	var req struct {
		UserID     uuid.UUID `json:"user_id"`
		AmountKobo int64     `json:"amount_kobo"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	if req.UserID == uuid.Nil || req.AmountKobo < 100 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "valid user_id and amount_kobo >= 100 are required", nil)
		return
	}

	// Enforce Brief §11 & FR-32: verified users with an active collection account ONLY.
	targetUser, err := s.Store.GetUserByID(r.Context(), s.Store.Pool, req.UserID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "target user not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load target user", nil)
		return
	}
	if targetUser.KYCStatus != "approved" {
		writeError(w, r, http.StatusUnprocessableEntity, "user_not_eligible", "target user must have approved KYC before receiving a salary pay-in", map[string]any{"kyc_status": targetUser.KYCStatus})
		return
	}
	ca, err := s.Store.GetCollectionAccountByUser(r.Context(), s.Store.Pool, targetUser.ID)
	if errors.Is(err, db.ErrNotFound) || ca.Status != "active" {
		writeError(w, r, http.StatusUnprocessableEntity, "user_not_eligible", "target user does not have an active collection account", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load collection account", nil)
		return
	}

	envName := "test"
	if s.Cfg.AppEnv == "production" && !strings.HasPrefix(s.Cfg.PaystackSecretKey, "sk_test_") {
		envName = "live"
	}
	provRef := "ps_payin_" + uuid.NewString()

	payinRec, err := s.Store.CreateAdminPayIn(r.Context(), s.Store.Pool, db.AdminPayIn{
		AdminUserID:         au.ID,
		TargetUserID:        targetUser.ID,
		CollectionAccountID: ca.ID,
		AmountKobo:          req.AmountKobo,
		ProviderReference:   provRef,
		Environment:         envName,
		Status:              "submitted",
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to record admin pay-in", nil)
		return
	}

	_ = audit.Log(r.Context(), s.Store.Pool, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "admin.payin_initiated",
		ResourceType: "admin_payin",
		ResourceID:   payinRec.ID.String(),
		Metadata: map[string]any{
			"target_user_id":     targetUser.ID.String(),
			"amount_kobo":        req.AmountKobo,
			"provider_reference": provRef,
			"environment":        envName,
		},
		RequestID: RequestIDFromContext(r.Context()),
	})

	// Exercise the real signed webhook event flow over HTTP (Brief §8).
	webhookURL := s.resolveWebhookTargetURL(r)
	if err := s.Payments.PayIn(r.Context(), provider.PayInInput{
		Reference:        provRef,
		AccountNumber:    ca.AccountNumber,
		CustomerEmail:    targetUser.Email,
		AmountKobo:       req.AmountKobo,
		Currency:         "NGN",
		WebhookTargetURL: webhookURL,
	}); err != nil {
		_, _ = s.Store.Pool.Exec(r.Context(), `UPDATE admin_payins SET status = 'failed', updated_at = now() WHERE id = $1`, payinRec.ID)
		s.Logger.Error("admin pay-in webhook trigger failed", "err", err, "target_url", webhookURL)
		writeError(w, r, http.StatusBadGateway, "provider_error", "failed to deliver pay-in event to webhook", nil)
		return
	}

	// Reload updated admin_payin and resulting split run (if rules were active).
	if updated, err := s.Store.GetAdminPayInByRef(r.Context(), s.Store.Pool, provRef); err == nil {
		payinRec = updated
	}
	var splitResp *splitRunResponse
	if payinRec.SplitRunID != nil {
		if run, err := s.Store.GetSplitRunByIDForUser(r.Context(), s.Store.Pool, *payinRec.SplitRunID, targetUser.ID); err == nil {
			lines, _ := s.Store.ListSplitLinesByRunID(r.Context(), s.Store.Pool, run.ID)
			sr := mapSplitRun(run, lines)
			splitResp = &sr
		}
	}

	resp := adminPayInResponse{
		ID:                payinRec.ID,
		AdminUserID:       payinRec.AdminUserID,
		TargetUserID:      payinRec.TargetUserID,
		AmountKobo:        payinRec.AmountKobo,
		ProviderReference: payinRec.ProviderReference,
		Environment:       payinRec.Environment,
		Status:            payinRec.Status,
		SalaryReceiptID:   payinRec.SalaryReceiptID,
		SplitRun:          splitResp,
		CreatedAt:         payinRec.CreatedAt,
	}
	s.writeIdempotentJSON(w, r, au.ID, "admin_payin", idemKey, reqHash, http.StatusCreated, resp)
}

func (s *Server) resolveWebhookTargetURL(r *http.Request) string {
	if s.Cfg.PublicBaseURL != "" && !strings.Contains(s.Cfg.PublicBaseURL, "your-service") {
		return strings.TrimRight(s.Cfg.PublicBaseURL, "/") + "/webhooks/paystack"
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/webhooks/paystack"
}

// Helper for provisioning callback used by outbox worker.
func (s *Server) ProvisionForWorker(ctx context.Context, userID uuid.UUID, requestID string) error {
	_, err := s.ProvisionCollectionAccountForUser(ctx, userID, requestID)
	return err
}
