package httpx

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/audit"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/eligibility"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/notify"
	"github.com/muhsar27/paysplit-api/internal/pii"
	"github.com/muhsar27/paysplit-api/internal/reports"
)

// --- DASHBOARD (FR-21) ---

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	now := s.NowFn().In(lagosLoc)

	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, lagosLoc)
	to := now
	if raw := strings.TrimSpace(r.URL.Query().Get("from")); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			from = t
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("to")); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			to = t
		}
	}

	u, err := s.Store.GetUserByID(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load user", nil)
		return
	}
	meResp, err := s.buildUserMeResponse(r.Context(), u)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to build user summary", nil)
		return
	}

	var periodSalaryKobo int64
	_ = s.Store.Pool.QueryRow(r.Context(), `
		SELECT COALESCE(SUM(amount_kobo), 0)::bigint
		FROM salary_receipts
		WHERE user_id = $1 AND received_at >= $2 AND received_at <= $3
	`, au.ID, from, to).Scan(&periodSalaryKobo)

	var periodAllocatedKobo int64
	_ = s.Store.Pool.QueryRow(r.Context(), `
		SELECT COALESCE(SUM(allocated_kobo), 0)::bigint
		FROM split_lines sl
		JOIN split_runs sr ON sr.id = sl.split_run_id
		WHERE sr.user_id = $1 AND sl.status = 'successful' AND sr.created_at >= $2 AND sr.created_at <= $3
	`, au.ID, from, to).Scan(&periodAllocatedKobo)

	wallets, _ := s.Store.ListWalletsByUser(r.Context(), s.Store.Pool, au.ID)
	var totalWalletKobo int64
	walletItems := make([]walletResponse, 0, len(wallets))
	for _, wl := range wallets {
		totalWalletKobo += wl.BalanceKobo
		rule, _ := s.Store.GetSplitRuleByWalletForUser(r.Context(), s.Store.Pool, wl.ID, au.ID)
		walletItems = append(walletItems, mapWallet(wl, rule))
	}

	recentRuns, _ := s.Store.ListSplitRunsByUser(r.Context(), s.Store.Pool, au.ID)
	if len(recentRuns) > 5 {
		recentRuns = recentRuns[:5]
	}
	runItems := make([]splitRunResponse, 0, len(recentRuns))
	for _, run := range recentRuns {
		runItems = append(runItems, mapSplitRun(run, nil))
	}

	recentTxs, _, _ := s.Store.ListTransactionsByUser(r.Context(), s.Store.Pool, au.ID, db.TransactionFilter{Limit: 10})
	txItems := make([]transactionResponse, 0, len(recentTxs))
	for _, t := range recentTxs {
		txItems = append(txItems, mapTransaction(t))
	}

	var collectionBalance int64
	if meResp.CollectionAccount != nil {
		collectionBalance = meResp.CollectionAccount.BalanceKobo
	}

	activeRules, _ := s.Store.ListSplitRulesByUser(r.Context(), s.Store.Pool, au.ID, "active")
	_, unsplitErr := s.Store.GetOldestUnsplitReceiptForUser(r.Context(), s.Store.Pool, au.ID)
	canRunNow := meResp.Eligibility.CanExecuteSplits && unsplitErr == nil && len(activeRules) > 0

	var prompts []string
	if u.Country == "" || u.Phone == "" {
		prompts = append(prompts, "Complete profile setup (country and phone number).")
	}
	if u.KYCStatus != "approved" {
		prompts = append(prompts, "Complete identity and liveness verification to unlock salary collection and automated splits.")
	}
	if len(activeRules) == 0 {
		prompts = append(prompts, "Create and activate at least one split rule.")
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"period": map[string]any{
			"from": from.UTC().Format(time.RFC3339),
			"to":   to.UTC().Format(time.RFC3339),
		},
		"collection_account":       meResp.CollectionAccount,
		"salary_received_kobo":     periodSalaryKobo,
		"total_allocated_kobo":     periodAllocatedKobo,
		"total_wallet_balance_kobo": totalWalletKobo,
		"salary_remaining_kobo":    collectionBalance,
		"expected_salary_day":      u.ExpectedSalaryDay,
		"next_expected_salary_date": meResp.NextExpectedSalaryDate,
		"next_expected_split_date": meResp.NextExpectedSalaryDate,
		"expected_date_is_estimate": true,
		"kyc_status":               u.KYCStatus,
		"eligibility":              meResp.Eligibility,
		"can_run_now":              canRunNow,
		"onboarding_prompts":       prompts,
		"wallets":                  walletItems,
		"recent_split_runs":        runItems,
		"recent_transactions":      txItems,
	})
}

// --- WALLET TO SALARY (FR-11, Brief §2 & §6) ---

func (s *Server) handleWalletMoveToSalary(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	walletID, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "failed to read body", nil)
		return
	}

	idemKey, reqHash, replayed, ok := s.checkIdempotency(w, r, au.ID, "wallet_to_salary:"+walletID.String(), rawBody)
	if !ok || replayed {
		return
	}

	var req struct {
		AmountKobo int64 `json:"amount_kobo"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	if req.AmountKobo <= 0 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "amount_kobo must be positive", nil)
		return
	}

	if _, err := s.checkUserEligibility(r.Context(), au.ID, eligibility.ActionWalletToSalary, req.AmountKobo); err != nil {
		writeEligibilityError(w, r, err)
		return
	}

	wl, err := s.Store.GetWalletByIDForUser(r.Context(), s.Store.Pool, walletID, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "wallet not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load wallet", nil)
		return
	}

	ca, err := s.Store.GetCollectionAccountByUser(r.Context(), s.Store.Pool, au.ID)
	if errors.Is(err, db.ErrNotFound) || ca.Status != "active" {
		writeError(w, r, http.StatusUnprocessableEntity, "collection_account_not_active", "an active salary collection account is required", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load collection account", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	ref := "w2s_" + uuid.NewString()
	_, err = ledger.PostTransaction(r.Context(), tx, ledger.PostInput{
		Reference:   ref,
		TxType:      ledger.TxTypeWalletToSalary,
		Description: fmt.Sprintf("Move funds from wallet %s to salary collection account", wl.Name),
		Metadata:    map[string]any{"wallet_id": wl.ID.String()},
		Entries: []ledger.EntryInput{
			{AccountID: wl.LedgerAccountID, AmountKobo: -req.AmountKobo},
			{AccountID: ca.LedgerAccountID, AmountKobo: req.AmountKobo},
		},
	})
	if errors.Is(err, ledger.ErrInsufficientFunds) {
		writeError(w, r, http.StatusUnprocessableEntity, "insufficient_funds", "amount exceeds available wallet balance", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to post ledger movement", nil)
		return
	}

	var txID uuid.UUID
	err = tx.QueryRow(r.Context(), `
		INSERT INTO transactions (
			user_id, reference, tx_type, status, amount_kobo, fee_kobo, currency,
			source_label, destination_label, wallet_id, description
		) VALUES ($1,$2,'wallet_to_salary','successful',$3,0,'NGN',$4,$5,$6,$7)
		RETURNING id
	`, au.ID, "tx_"+ref, req.AmountKobo, "Wallet: "+wl.Name, "Salary Collection Account",
		wl.ID, "Internal move from wallet to salary account").Scan(&txID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to record transaction", nil)
		return
	}

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "wallet.moved_to_salary",
		ResourceType: "wallet",
		ResourceID:   wl.ID.String(),
		Metadata:     map[string]any{"amount_kobo": req.AmountKobo, "fee_kobo": 0, "transaction_id": txID.String()},
		RequestID:    RequestIDFromContext(r.Context()),
	})

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit movement", nil)
		return
	}

	newWalletBal, _ := ledger.GetBalance(r.Context(), s.Store.Pool, wl.LedgerAccountID)
	newCollBal, _ := ledger.GetBalance(r.Context(), s.Store.Pool, ca.LedgerAccountID)
	s.writeIdempotentJSON(w, r, au.ID, "wallet_to_salary:"+walletID.String(), idemKey, reqHash, http.StatusOK, map[string]any{
		"transaction_id":             txID,
		"reference":                  "tx_" + ref,
		"wallet_id":                  wl.ID,
		"amount_kobo":                req.AmountKobo,
		"fee_kobo":                   0,
		"wallet_balance_kobo":        newWalletBal,
		"collection_balance_kobo":    newCollBal,
		"status":                     "successful",
	})
}

// --- STATEMENTS (CSV & PDF & JSON, FR-23, Brief §11) ---

func (s *Server) handleStatements(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	now := s.NowFn().UTC()
	from := now.AddDate(0, -1, 0)
	to := now

	if raw := strings.TrimSpace(r.URL.Query().Get("from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "from must be RFC3339", nil)
			return
		}
		from = t
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "to must be RFC3339", nil)
			return
		}
		to = t
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "pdf" && format != "json" {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "format must be csv, pdf, or json", nil)
		return
	}

	u, _ := s.Store.GetUserByID(r.Context(), s.Store.Pool, au.ID)
	ca, _ := s.Store.GetCollectionAccountByUser(r.Context(), s.Store.Pool, au.ID)

	rows, err := s.Store.Pool.Query(r.Context(), `
		SELECT created_at, reference, tx_type, status, source_label, destination_label,
		       amount_kobo, fee_kobo, currency, description
		FROM transactions
		WHERE user_id = $1 AND created_at >= $2 AND created_at <= $3
		ORDER BY created_at ASC, id ASC
	`, au.ID, from, to)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to query statement transactions", nil)
		return
	}
	defer rows.Close()

	var stmtRows []reports.StatementRow
	for rows.Next() {
		var sr reports.StatementRow
		if err := rows.Scan(&sr.Date, &sr.Reference, &sr.TxType, &sr.Status, &sr.Source, &sr.Destination,
			&sr.AmountKobo, &sr.FeeKobo, &sr.Currency, &sr.Description); err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to scan statement row", nil)
			return
		}
		stmtRows = append(stmtRows, sr)
	}

	credits, debits, fees, net := reports.ComputeStatementTotals(stmtRows)
	holder := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if holder == "" {
		holder = u.Email
	}
	st := reports.StatementData{
		AccountHolder:    holder,
		AccountNumber:    ca.AccountNumber,
		BankName:         ca.BankName,
		PeriodFrom:       from,
		PeriodTo:         to,
		Currency:         "NGN",
		Rows:             stmtRows,
		TotalCreditsKobo: credits,
		TotalDebitsKobo:  debits,
		TotalFeesKobo:    fees,
		NetMovementKobo:  net,
		GeneratedAt:      now,
	}

	switch format {
	case "json":
		writeJSON(w, http.StatusOK, st)
	case "csv":
		b, err := reports.RenderStatementCSV(st)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to render CSV statement", nil)
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="paysplit-statement.csv"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	case "pdf":
		b, err := reports.RenderStatementPDF(st)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to render PDF statement", nil)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="paysplit-statement.pdf"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	}
}

// --- NOTIFICATIONS & PREFERENCES & DATA EXPORT ---

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	rows, err := s.Store.Pool.Query(r.Context(), `
		SELECT id, event_key, category, is_mandatory, title, body, read_at, created_at
		FROM notifications
		WHERE user_id = $1 AND channel = 'in_app'
		ORDER BY created_at DESC
		LIMIT 50
	`, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list notifications", nil)
		return
	}
	defer rows.Close()

	out := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var key, cat, title, body string
		var mand bool
		var readAt *time.Time
		var createdAt time.Time
		if err := rows.Scan(&id, &key, &cat, &mand, &title, &body, &readAt, &createdAt); err == nil {
			out = append(out, map[string]any{
				"id":           id,
				"event_key":    key,
				"category":     cat,
				"is_mandatory": mand,
				"title":        title,
				"body":         body,
				"read_at":      readAt,
				"created_at":   createdAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleReadNotification(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	tag, err := s.Store.Pool.Exec(r.Context(), `
		UPDATE notifications SET read_at = now()
		WHERE id = $1 AND user_id = $2 AND channel = 'in_app'
	`, id, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to mark notification read", nil)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, r, http.StatusNotFound, "not_found", "notification not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "read"})
}

func (s *Server) handleGetNotificationPrefs(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var raw []byte
	if err := s.Store.Pool.QueryRow(r.Context(), `SELECT notification_prefs FROM users WHERE id = $1`, au.ID).Scan(&raw); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load notification preferences", nil)
		return
	}
	var prefs map[string]bool
	_ = json.Unmarshal(raw, &prefs)
	writeJSON(w, http.StatusOK, map[string]any{
		"mandatory": []string{
			notify.CategoryVerificationResult,
			notify.CategorySalaryReceived,
			notify.CategorySplitResult,
			notify.CategorySkippedRule,
			notify.CategoryTransferFailed,
			notify.CategoryTransferRetrying,
			notify.CategoryReceipt,
		},
		"optional": prefs,
	})
}

func (s *Server) handleUpdateNotificationPrefs(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		EmailUpcomingSplit  *bool `json:"email_upcoming_split"`
		EmailMonthlySummary *bool `json:"email_monthly_summary"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	var raw []byte
	_ = s.Store.Pool.QueryRow(r.Context(), `SELECT notification_prefs FROM users WHERE id = $1`, au.ID).Scan(&raw)
	prefs := map[string]bool{"email_upcoming_split": true, "email_monthly_summary": true}
	_ = json.Unmarshal(raw, &prefs)
	if req.EmailUpcomingSplit != nil {
		prefs["email_upcoming_split"] = *req.EmailUpcomingSplit
	}
	if req.EmailMonthlySummary != nil {
		prefs["email_monthly_summary"] = *req.EmailMonthlySummary
	}
	b, _ := json.Marshal(prefs)
	_, err := s.Store.Pool.Exec(r.Context(), `UPDATE users SET notification_prefs = $2::jsonb, updated_at = now() WHERE id = $1`, au.ID, string(b))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to save preferences", nil)
		return
	}
	s.handleGetNotificationPrefs(w, r)
}

func (s *Server) handleExportUserData(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	u, _ := s.Store.GetUserByID(r.Context(), s.Store.Pool, au.ID)
	meResp, _ := s.buildUserMeResponse(r.Context(), u)
	wallets, _ := s.Store.ListWalletsByUser(r.Context(), s.Store.Pool, au.ID)
	benefs, _ := s.Store.ListBeneficiariesByUser(r.Context(), s.Store.Pool, au.ID)
	rules, _ := s.Store.ListSplitRulesByUser(r.Context(), s.Store.Pool, au.ID, "")
	runs, _ := s.Store.ListSplitRunsByUser(r.Context(), s.Store.Pool, au.ID)
	txs, _, _ := s.Store.ListTransactionsByUser(r.Context(), s.Store.Pool, au.ID, db.TransactionFilter{Limit: 100})

	wOut := make([]walletResponse, 0, len(wallets))
	for _, wl := range wallets {
		wOut = append(wOut, mapWallet(wl, nil))
	}
	bOut := make([]beneficiaryResponse, 0, len(benefs))
	for _, b := range benefs {
		bOut = append(bOut, mapBeneficiary(b, nil))
	}
	rOut := make([]splitRuleResponse, 0, len(rules))
	for _, rl := range rules {
		rOut = append(rOut, mapSplitRule(rl))
	}
	tOut := make([]transactionResponse, 0, len(txs))
	for _, t := range txs {
		tOut = append(tOut, mapTransaction(t))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"exported_at":  s.NowFn().UTC(),
		"profile":      meResp,
		"wallets":      wOut,
		"beneficiaries": bOut,
		"split_rules":  rOut,
		"split_runs":   runs,
		"transactions": tOut,
	})
}

// --- ADMIN READS (FR-30, FR-31, Brief §11) ---

func (s *Server) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	qStr := strings.TrimSpace(r.URL.Query().Get("q"))
	kycFilter := strings.TrimSpace(r.URL.Query().Get("kyc_status"))

	rows, err := s.Store.Pool.Query(r.Context(), `
		SELECT u.id, u.email, u.first_name, u.last_name, u.country, u.role, u.kyc_status,
		       COALESCE(ca.status, 'not_provisioned'), COALESCE(ca.account_number, ''), u.created_at
		FROM users u
		LEFT JOIN collection_accounts ca ON ca.user_id = u.id
		WHERE ($1::text = '' OR u.email ILIKE $1 OR u.first_name ILIKE $1 OR u.last_name ILIKE $1)
		  AND ($2::text = '' OR u.kyc_status = $2)
		ORDER BY u.created_at DESC
		LIMIT 100
	`, func() string {
		if qStr == "" {
			return ""
		}
		return "%" + qStr + "%"
	}(), kycFilter)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list users", nil)
		return
	}
	defer rows.Close()

	out := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var email, first, last, country, role, kycSt, caSt, acctNum string
		var createdAt time.Time
		if err := rows.Scan(&id, &email, &first, &last, &country, &role, &kycSt, &caSt, &acctNum, &createdAt); err == nil {
			eligible := kycSt == "approved" && caSt == "active"
			reason := ""
			if kycSt != "approved" {
				reason = "KYC not approved"
			} else if caSt != "active" {
				reason = "Collection account not active"
			}
			out = append(out, map[string]any{
				"id":                       id,
				"email":                    email,
				"first_name":               first,
				"last_name":                last,
				"country":                  country,
				"role":                     role,
				"kyc_status":               kycSt,
				"collection_account_status": caSt,
				"collection_account_masked": pii.Mask(pii.Last4(acctNum)),
				"payin_eligible":           eligible,
				"payin_ineligible_reason":  reason,
				"created_at":               createdAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleAdminGetUser(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	u, err := s.Store.GetUserByID(r.Context(), s.Store.Pool, id)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "user not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load user", nil)
		return
	}
	meResp, _ := s.buildUserMeResponse(r.Context(), u)
	wallets, _ := s.Store.ListWalletsByUser(r.Context(), s.Store.Pool, u.ID)
	benefs, _ := s.Store.ListBeneficiariesByUser(r.Context(), s.Store.Pool, u.ID)
	rules, _ := s.Store.ListSplitRulesByUser(r.Context(), s.Store.Pool, u.ID, "")
	receipts, _ := s.Store.ListSalaryReceiptsByUser(r.Context(), s.Store.Pool, u.ID)
	runs, _ := s.Store.ListSplitRunsByUser(r.Context(), s.Store.Pool, u.ID)

	wOut := make([]walletResponse, 0, len(wallets))
	for _, wl := range wallets {
		rule, _ := s.Store.GetSplitRuleByWalletForUser(r.Context(), s.Store.Pool, wl.ID, u.ID)
		wOut = append(wOut, mapWallet(wl, rule))
	}
	bOut := make([]beneficiaryResponse, 0, len(benefs))
	for _, b := range benefs {
		rule, _ := s.Store.GetSplitRuleByBeneficiaryForUser(r.Context(), s.Store.Pool, b.ID, u.ID)
		bOut = append(bOut, mapBeneficiary(b, rule))
	}
	rOut := make([]splitRuleResponse, 0, len(rules))
	for _, rl := range rules {
		rOut = append(rOut, mapSplitRule(rl))
	}
	recOut := make([]salaryReceiptResponse, 0, len(receipts))
	for _, rec := range receipts {
		recOut = append(recOut, mapSalaryReceipt(rec))
	}
	runOut := make([]splitRunResponse, 0, len(runs))
	for _, run := range runs {
		lines, _ := s.Store.ListSplitLinesByRunID(r.Context(), s.Store.Pool, run.ID)
		runOut = append(runOut, mapSplitRun(run, lines))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user":            meResp,
		"wallets":         wOut,
		"beneficiaries":   bOut,
		"split_rules":     rOut,
		"salary_receipts": recOut,
		"split_runs":      runOut,
	})
}

func (s *Server) handleAdminSalaryTransactions(w http.ResponseWriter, r *http.Request) {
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	qStr := strings.TrimSpace(r.URL.Query().Get("q"))
	var userFilter *uuid.UUID
	if uidStr := strings.TrimSpace(r.URL.Query().Get("user_id")); uidStr != "" {
		if id, err := uuid.Parse(uidStr); err == nil {
			userFilter = &id
		}
	}

	rows, err := s.Store.Pool.Query(r.Context(), `
		SELECT sr.id, sr.user_id, u.email, sr.provider, sr.provider_reference, sr.amount_kobo,
		       sr.fee_kobo, sr.currency, sr.environment, sr.status, sr.status_reason, sr.received_at
		FROM salary_receipts sr
		JOIN users u ON u.id = sr.user_id
		WHERE ($1::uuid IS NULL OR sr.user_id = $1)
		  AND ($2::text = '' OR sr.status = $2)
		  AND ($3::text = '' OR sr.provider_reference ILIKE $3 OR u.email ILIKE $3)
		ORDER BY sr.received_at DESC
		LIMIT 100
	`, userFilter, statusFilter, func() string {
		if qStr == "" {
			return ""
		}
		return "%" + qStr + "%"
	}())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to query salary transactions", nil)
		return
	}
	defer rows.Close()

	out := make([]map[string]any, 0)
	for rows.Next() {
		var id, uid uuid.UUID
		var email, prov, pref, cur, env, st, reason string
		var amt, fee int64
		var recAt time.Time
		if err := rows.Scan(&id, &uid, &email, &prov, &pref, &amt, &fee, &cur, &env, &st, &reason, &recAt); err == nil {
			out = append(out, map[string]any{
				"id":                 id,
				"user_id":            uid,
				"user_email":         email,
				"provider":           prov,
				"provider_reference": pref,
				"amount_kobo":        amt,
				"fee_kobo":           fee,
				"currency":           cur,
				"environment":        env,
				"status":             st,
				"status_reason":      reason,
				"received_at":        recAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleAdminReconciliation(w http.ResponseWriter, r *http.Request) {
	globalSum, _ := ledger.VerifyGlobalZeroSum(r.Context(), s.Store.Pool)
	rows, err := s.Store.Pool.Query(r.Context(), `
		SELECT id, transfer_id, provider, provider_reference, local_status, provider_status,
		       issue_type, details, resolved_at, created_at
		FROM reconciliation_issues
		ORDER BY created_at DESC
		LIMIT 100
	`)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list reconciliation issues", nil)
		return
	}
	defer rows.Close()

	issues := make([]map[string]any, 0)
	for rows.Next() {
		var id uuid.UUID
		var tid *uuid.UUID
		var prov, ref, locSt, provSt, issueType string
		var details []byte
		var resolvedAt *time.Time
		var createdAt time.Time
		if err := rows.Scan(&id, &tid, &prov, &ref, &locSt, &provSt, &issueType, &details, &resolvedAt, &createdAt); err == nil {
			var d any
			_ = json.Unmarshal(details, &d)
			issues = append(issues, map[string]any{
				"id":                 id,
				"transfer_id":        tid,
				"provider":           prov,
				"provider_reference": ref,
				"local_status":       locSt,
				"provider_status":    provSt,
				"issue_type":         issueType,
				"details":            d,
				"resolved_at":        resolvedAt,
				"created_at":         createdAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"global_ledger_sum_kobo": globalSum,
		"zero_drift":             globalSum == 0 && len(issues) == 0,
		"issues":                 issues,
	})
}

// --- INTERNAL SCHEDULER TICK (Brief §9) ---

func (s *Server) handleSchedulerTick(w http.ResponseWriter, r *http.Request) {
	secret := s.Cfg.SchedulerSecret
	provided := strings.TrimSpace(r.Header.Get("X-Scheduler-Secret"))
	if secret == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(secret)) != 1 {
		writeError(w, r, http.StatusUnauthorized, "unauthorized", "invalid scheduler secret", nil)
		return
	}
	summary, err := s.Worker.RunSchedulerTick(r.Context(), s.NowFn())
	if err != nil {
		s.Logger.Error("scheduler tick failed", "err", err)
		writeError(w, r, http.StatusInternalServerError, "internal_error", "scheduler tick failed", nil)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}
