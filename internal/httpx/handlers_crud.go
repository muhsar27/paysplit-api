package httpx

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/audit"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/eligibility"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/pii"
	"github.com/muhsar27/paysplit-api/internal/provider"
)

var (
	reTenDigits         = regexp.MustCompile(`^\d{10}$`)
	validWalletCats     = map[string]bool{"Savings": true, "Emergency": true, "Rent": true, "Bills": true, "Education": true, "Travel": true, "Investment": true, "Other": true}
	validBeneficiaryCat = map[string]bool{"Family": true, "Personal": true, "Rent": true, "Utilities": true, "Education": true, "Bills": true, "Other": true}
)

type splitRuleResponse struct {
	ID               uuid.UUID `json:"id"`
	Name             string    `json:"name"`
	DestinationType  string    `json:"destination_type"`
	DestinationID    uuid.UUID `json:"destination_id"`
	DestinationName  string    `json:"destination_name,omitempty"`
	AllocationMethod string    `json:"allocation_method"`
	FixedAmountKobo  *int64    `json:"fixed_amount_kobo"`
	PercentageBps    *int32    `json:"percentage_bps"`
	Priority         int16     `json:"priority"`
	Status           string    `json:"status"`
	CreatedAt        time.Time `json:"created_at"`
}

func mapSplitRule(r db.SplitRule) splitRuleResponse {
	var destID uuid.UUID
	if r.DestinationType == "wallet" && r.WalletID != nil {
		destID = *r.WalletID
	} else if r.BeneficiaryID != nil {
		destID = *r.BeneficiaryID
	}
	return splitRuleResponse{
		ID:               r.ID,
		Name:             r.Name,
		DestinationType:  r.DestinationType,
		DestinationID:    destID,
		DestinationName:  r.DestinationName,
		AllocationMethod: r.AllocationMethod,
		FixedAmountKobo:  r.FixedAmountKobo,
		PercentageBps:    r.PercentageBps,
		Priority:         r.Priority,
		Status:           r.Status,
		CreatedAt:        r.CreatedAt,
	}
}

type walletResponse struct {
	ID                     uuid.UUID          `json:"id"`
	Name                   string             `json:"name"`
	Category               string             `json:"category"`
	TargetAmountKobo       *int64             `json:"target_amount_kobo"`
	TargetProgressBps      *int64             `json:"target_progress_bps"`
	Description            string             `json:"description"`
	BalanceKobo            int64              `json:"balance_kobo"`
	TotalAllocatedKobo     int64              `json:"total_allocated_kobo"`
	TotalMovedToSalaryKobo int64              `json:"total_moved_to_salary_kobo"`
	Currency               string             `json:"currency"`
	LinkedRule             *splitRuleResponse `json:"linked_rule,omitempty"`
	CreatedAt              time.Time          `json:"created_at"`
}

func mapWallet(w db.Wallet, linked *db.SplitRule) walletResponse {
	var progress *int64
	if w.TargetAmountKobo != nil && *w.TargetAmountKobo > 0 {
		p := (w.BalanceKobo * 10000) / *w.TargetAmountKobo
		if p < 0 {
			p = 0
		}
		progress = &p
	}
	var lr *splitRuleResponse
	if linked != nil {
		m := mapSplitRule(*linked)
		lr = &m
	}
	return walletResponse{
		ID:                     w.ID,
		Name:                   w.Name,
		Category:               w.Category,
		TargetAmountKobo:       w.TargetAmountKobo,
		TargetProgressBps:      progress,
		Description:            w.Description,
		BalanceKobo:            w.BalanceKobo,
		TotalAllocatedKobo:     w.TotalAllocatedKobo,
		TotalMovedToSalaryKobo: w.TotalMovedToSalaryKobo,
		Currency:               "NGN",
		LinkedRule:             lr,
		CreatedAt:              w.CreatedAt,
	}
}

type beneficiaryResponse struct {
	ID                    uuid.UUID          `json:"id"`
	Name                  string             `json:"name"`
	Category              string             `json:"category"`
	BankName              string             `json:"bank_name"`
	BankCode              string             `json:"bank_code"`
	AccountNumberMasked   string             `json:"account_number_masked"`
	AccountName           string             `json:"account_name"`
	Narration             string             `json:"narration"`
	ProviderRecipientCode string             `json:"provider_recipient_code"`
	LinkedRule            *splitRuleResponse `json:"linked_rule,omitempty"`
	CreatedAt             time.Time          `json:"created_at"`
}

func mapBeneficiary(b db.Beneficiary, linked *db.SplitRule) beneficiaryResponse {
	var lr *splitRuleResponse
	if linked != nil {
		m := mapSplitRule(*linked)
		lr = &m
	}
	return beneficiaryResponse{
		ID:                    b.ID,
		Name:                  b.Name,
		Category:              b.Category,
		BankName:              b.BankName,
		BankCode:              b.BankCode,
		AccountNumberMasked:   pii.Mask(b.AccountNumberLast4),
		AccountName:           b.AccountName,
		Narration:             b.Narration,
		ProviderRecipientCode: b.ProviderRecipientCode,
		LinkedRule:            lr,
		CreatedAt:             b.CreatedAt,
	}
}

func parseUUIDParam(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	raw := chi.URLParam(r, name)
	id, err := uuid.Parse(raw)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "not_found", "resource not found", nil)
		return uuid.Nil, false
	}
	return id, true
}

// --- WALLETS ---

func (s *Server) handleListWallets(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	wallets, err := s.Store.ListWalletsByUser(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list wallets", nil)
		return
	}
	out := make([]walletResponse, 0, len(wallets))
	for _, wl := range wallets {
		rule, _ := s.Store.GetSplitRuleByWalletForUser(r.Context(), s.Store.Pool, wl.ID, au.ID)
		out = append(out, mapWallet(wl, rule))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleCreateWallet(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		Name             string `json:"name"`
		Category         string `json:"category"`
		TargetAmountKobo *int64 `json:"target_amount_kobo"`
		Description      string `json:"description"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 100 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "wallet name must be 1-100 characters", nil)
		return
	}
	if !validWalletCats[req.Category] {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid wallet category", nil)
		return
	}
	if req.TargetAmountKobo != nil && *req.TargetAmountKobo <= 0 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "target_amount_kobo must be positive", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	ledgerAccID, err := ledger.CreateAccount(r.Context(), tx, &au.ID, "user:"+au.ID.String()+":wallet:"+uuid.NewString()+":NGN", ledger.AccountTypeWallet, "NGN", false)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to create wallet ledger account", nil)
		return
	}
	wl, err := s.Store.CreateWallet(r.Context(), tx, au.ID, ledgerAccID, name, req.Category, req.TargetAmountKobo, strings.TrimSpace(req.Description))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to create wallet", nil)
		return
	}
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "wallet.created",
		ResourceType: "wallet",
		ResourceID:   wl.ID.String(),
		Metadata:     map[string]any{"category": wl.Category},
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit wallet", nil)
		return
	}
	writeJSON(w, http.StatusCreated, mapWallet(wl, nil))
}

func (s *Server) handleGetWallet(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	wl, err := s.Store.GetWalletByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "wallet not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load wallet", nil)
		return
	}
	rule, _ := s.Store.GetSplitRuleByWalletForUser(r.Context(), s.Store.Pool, wl.ID, au.ID)
	writeJSON(w, http.StatusOK, mapWallet(wl, rule))
}

func (s *Server) handleUpdateWallet(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	var req struct {
		Name             string  `json:"name"`
		Category         string  `json:"category"`
		TargetAmountKobo *int64  `json:"target_amount_kobo"`
		ClearTarget      bool    `json:"clear_target"`
		Description      *string `json:"description"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	if req.Category != "" && !validWalletCats[req.Category] {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid wallet category", nil)
		return
	}
	if req.TargetAmountKobo != nil && *req.TargetAmountKobo <= 0 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "target_amount_kobo must be positive", nil)
		return
	}

	if _, err := s.Store.UpdateWallet(r.Context(), s.Store.Pool, id, au.ID, strings.TrimSpace(req.Name), req.Category, req.ClearTarget, req.TargetAmountKobo, req.Description); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "not_found", "wallet not found", nil)
			return
		}
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update wallet", nil)
		return
	}
	wl, err := s.Store.GetWalletByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load updated wallet", nil)
		return
	}
	rule, _ := s.Store.GetSplitRuleByWalletForUser(r.Context(), s.Store.Pool, wl.ID, au.ID)
	writeJSON(w, http.StatusOK, mapWallet(wl, rule))
}

func (s *Server) handleDeleteWallet(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	wl, err := s.Store.GetWalletByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "wallet not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load wallet", nil)
		return
	}
	if wl.BalanceKobo != 0 {
		writeError(w, r, http.StatusConflict, "wallet_has_balance", "wallet with a non-zero balance cannot be deleted", map[string]any{"balance_kobo": wl.BalanceKobo})
		return
	}
	pendingCount, err := s.Store.CountPendingItemsForWallet(r.Context(), s.Store.Pool, id, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to check pending items", nil)
		return
	}
	if pendingCount > 0 {
		writeError(w, r, http.StatusConflict, "wallet_has_pending_items", "wallet with pending transactions cannot be deleted", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	if err := s.Store.SoftDeleteWallet(r.Context(), tx, id, au.ID); err != nil {
		writeError(w, r, http.StatusNotFound, "not_found", "wallet not found", nil)
		return
	}
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "wallet.deleted",
		ResourceType: "wallet",
		ResourceID:   id.String(),
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit deletion", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- BENEFICIARIES ---

func (s *Server) handleLookupBeneficiary(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BankCode      string `json:"bank_code"`
		AccountNumber string `json:"account_number"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	bankCode := strings.TrimSpace(req.BankCode)
	acctNum := strings.TrimSpace(req.AccountNumber)
	if bankCode == "" || !reTenDigits.MatchString(acctNum) {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "bank_code and 10-digit account_number are required", nil)
		return
	}

	resolved, err := s.Payments.ResolveAccount(r.Context(), bankCode, acctNum)
	if err != nil {
		switch {
		case errors.Is(err, provider.ErrProviderRateLimited):
			writeError(w, r, http.StatusTooManyRequests, "provider_rate_limited", "account lookup rate limit reached; try test bank code 001 in sandbox", nil)
		case errors.Is(err, provider.ErrProviderRejected):
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "could not resolve bank account number", nil)
		default:
			writeError(w, r, http.StatusBadGateway, "provider_error", "account lookup provider unavailable", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"bank_code":      resolved.BankCode,
		"account_number": resolved.AccountNumber,
		"account_name":   resolved.AccountName,
	})
}

func (s *Server) handleListBeneficiaries(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	list, err := s.Store.ListBeneficiariesByUser(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list beneficiaries", nil)
		return
	}
	out := make([]beneficiaryResponse, 0, len(list))
	for _, b := range list {
		rule, _ := s.Store.GetSplitRuleByBeneficiaryForUser(r.Context(), s.Store.Pool, b.ID, au.ID)
		out = append(out, mapBeneficiary(b, rule))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func (s *Server) handleCreateBeneficiary(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		Name          string `json:"name"`
		Category      string `json:"category"`
		BankName      string `json:"bank_name"`
		BankCode      string `json:"bank_code"`
		AccountNumber string `json:"account_number"`
		AccountName   string `json:"account_name"`
		Narration     string `json:"narration"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	name := strings.TrimSpace(req.Name)
	bankName := strings.TrimSpace(req.BankName)
	bankCode := strings.TrimSpace(req.BankCode)
	acctNum := strings.TrimSpace(req.AccountNumber)
	if name == "" || bankName == "" || bankCode == "" || !reTenDigits.MatchString(acctNum) {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "name, bank_name, bank_code, and 10-digit account_number are required", nil)
		return
	}
	if !validBeneficiaryCat[req.Category] {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid beneficiary category", nil)
		return
	}

	recip, err := s.Payments.CreateRecipient(r.Context(), provider.CreateRecipientInput{
		Name:          name,
		BankCode:      bankCode,
		AccountNumber: acctNum,
		Currency:      "NGN",
	})
	if err != nil {
		switch {
		case errors.Is(err, provider.ErrProviderRateLimited):
			writeError(w, r, http.StatusTooManyRequests, "provider_rate_limited", "payment provider rate limited", nil)
		case errors.Is(err, provider.ErrProviderRejected):
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid bank or account details rejected by payment provider", nil)
		default:
			writeError(w, r, http.StatusBadGateway, "provider_error", "failed to register beneficiary with payment provider", nil)
		}
		return
	}

	// Beneficiary account_name comes from provider lookup/recipient details when returned (Brief §11).
	acctName := strings.TrimSpace(recip.AccountName)
	if acctName == "" {
		acctName = strings.TrimSpace(req.AccountName)
	}
	if acctName == "" {
		acctName = name
	}
	if recip.BankName != "" {
		bankName = recip.BankName
	}

	acctEnc, err := pii.Encrypt(s.Cfg.PIIEncryptionKey, acctNum)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to protect account number", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	b, err := s.Store.CreateBeneficiary(r.Context(), tx, db.Beneficiary{
		UserID:                au.ID,
		Name:                  name,
		Category:              req.Category,
		BankName:              bankName,
		BankCode:              bankCode,
		AccountNumberLast4:    pii.Last4(acctNum),
		AccountName:           acctName,
		Narration:             strings.TrimSpace(req.Narration),
		Provider:              s.Payments.Name(),
		ProviderRecipientCode: recip.RecipientCode,
	}, pii.Hash(acctNum), acctEnc)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to create beneficiary", nil)
		return
	}

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "beneficiary.created",
		ResourceType: "beneficiary",
		ResourceID:   b.ID.String(),
		Metadata:     map[string]any{"category": b.Category, "bank_code": b.BankCode, "last4": b.AccountNumberLast4},
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit beneficiary", nil)
		return
	}
	writeJSON(w, http.StatusCreated, mapBeneficiary(b, nil))
}

func (s *Server) handleGetBeneficiary(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	b, err := s.Store.GetBeneficiaryByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "beneficiary not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load beneficiary", nil)
		return
	}
	rule, _ := s.Store.GetSplitRuleByBeneficiaryForUser(r.Context(), s.Store.Pool, b.ID, au.ID)
	writeJSON(w, http.StatusOK, mapBeneficiary(b, rule))
}

func (s *Server) handleUpdateBeneficiary(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	existing, err := s.Store.GetBeneficiaryByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "beneficiary not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load beneficiary", nil)
		return
	}

	var req struct {
		Name          string  `json:"name"`
		Category      string  `json:"category"`
		BankName      string  `json:"bank_name"`
		BankCode      string  `json:"bank_code"`
		AccountNumber string  `json:"account_number"`
		AccountName   string  `json:"account_name"`
		Narration     *string `json:"narration"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	if req.Category != "" && !validBeneficiaryCat[req.Category] {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "invalid beneficiary category", nil)
		return
	}

	var acctHash, last4, acctName, recipCode string
	var acctEnc []byte
	bankCode := strings.TrimSpace(req.BankCode)
	acctNum := strings.TrimSpace(req.AccountNumber)
	bankName := strings.TrimSpace(req.BankName)

	// Revalidate with payment provider when bank or account changes (FR-12).
	if bankCode != "" || acctNum != "" {
		if bankCode == "" {
			bankCode = existing.BankCode
		}
		if !reTenDigits.MatchString(acctNum) {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "10-digit account_number is required when updating bank details", nil)
			return
		}
		dispName := strings.TrimSpace(req.Name)
		if dispName == "" {
			dispName = existing.Name
		}
		recip, err := s.Payments.CreateRecipient(r.Context(), provider.CreateRecipientInput{
			Name:          dispName,
			BankCode:      bankCode,
			AccountNumber: acctNum,
			Currency:      "NGN",
		})
		if err != nil {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "failed to revalidate beneficiary account with provider", nil)
			return
		}
		acctHash = pii.Hash(acctNum)
		last4 = pii.Last4(acctNum)
		acctEnc, _ = pii.Encrypt(s.Cfg.PIIEncryptionKey, acctNum)
		recipCode = recip.RecipientCode
		acctName = recip.AccountName
		if recip.BankName != "" {
			bankName = recip.BankName
		}
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	updated, err := s.Store.UpdateBeneficiary(r.Context(), tx, id, au.ID,
		strings.TrimSpace(req.Name), req.Category, bankName, bankCode,
		acctHash, last4, acctEnc, acctName, req.Narration, recipCode,
	)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update beneficiary", nil)
		return
	}
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "beneficiary.updated",
		ResourceType: "beneficiary",
		ResourceID:   id.String(),
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit", nil)
		return
	}
	rule, _ := s.Store.GetSplitRuleByBeneficiaryForUser(r.Context(), s.Store.Pool, updated.ID, au.ID)
	writeJSON(w, http.StatusOK, mapBeneficiary(updated, rule))
}

func (s *Server) handleDeleteBeneficiary(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	if err := s.Store.SoftDeleteBeneficiary(r.Context(), tx, id, au.ID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "not_found", "beneficiary not found", nil)
			return
		}
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to delete beneficiary", nil)
		return
	}
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "beneficiary.deleted",
		ResourceType: "beneficiary",
		ResourceID:   id.String(),
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- SPLIT RULES ---

func (s *Server) handleListSplitRules(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	st := strings.TrimSpace(r.URL.Query().Get("status"))
	if st != "" && st != "draft" && st != "active" && st != "paused" {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "status must be draft, active, or paused", nil)
		return
	}
	rules, err := s.Store.ListSplitRulesByUser(r.Context(), s.Store.Pool, au.ID, st)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to list split rules", nil)
		return
	}
	out := make([]splitRuleResponse, 0, len(rules))
	for _, rl := range rules {
		out = append(out, mapSplitRule(rl))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

func validateAllocation(method string, fixed *int64, pctBps *int32, priority int) string {
	if priority < 1 || priority > 10 {
		return "priority must be between 1 and 10"
	}
	switch method {
	case "fixed":
		if fixed == nil || *fixed <= 0 || pctBps != nil {
			return "fixed allocation requires positive fixed_amount_kobo and no percentage_bps"
		}
	case "percentage":
		if pctBps == nil || *pctBps <= 0 || *pctBps > 10000 || fixed != nil {
			return "percentage allocation requires percentage_bps between 1 and 10000 and no fixed_amount_kobo"
		}
	default:
		return "allocation_method must be fixed or percentage"
	}
	return ""
}

func (s *Server) handleCreateSplitRule(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		Name             string    `json:"name"`
		DestinationType  string    `json:"destination_type"`
		DestinationID    uuid.UUID `json:"destination_id"`
		AllocationMethod string    `json:"allocation_method"`
		FixedAmountKobo  *int64    `json:"fixed_amount_kobo"`
		PercentageBps    *int32    `json:"percentage_bps"`
		Priority         int       `json:"priority"`
		Activate         bool      `json:"activate"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 100 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "rule name must be 1-100 characters", nil)
		return
	}
	if msg := validateAllocation(req.AllocationMethod, req.FixedAmountKobo, req.PercentageBps, req.Priority); msg != "" {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", msg, nil)
		return
	}

	status := "draft"
	if req.Activate {
		if _, err := s.checkUserEligibility(r.Context(), au.ID, eligibility.ActionActivateRule, 0); err != nil {
			writeEligibilityError(w, r, err)
			return
		}
		status = "active"
	}

	// Verify ownership of destination before creating rule (returns 404 if owned by another user).
	var walletID, beneficiaryID *uuid.UUID
	var destName string
	switch req.DestinationType {
	case "wallet":
		wl, err := s.Store.GetWalletByIDForUser(r.Context(), s.Store.Pool, req.DestinationID, au.ID)
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "not_found", "wallet not found", nil)
			return
		}
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to verify wallet", nil)
			return
		}
		id := wl.ID
		walletID = &id
		destName = wl.Name
	case "beneficiary":
		b, err := s.Store.GetBeneficiaryByIDForUser(r.Context(), s.Store.Pool, req.DestinationID, au.ID)
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "not_found", "beneficiary not found", nil)
			return
		}
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to verify beneficiary", nil)
			return
		}
		id := b.ID
		beneficiaryID = &id
		destName = b.Name
	default:
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "destination_type must be wallet or beneficiary", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	rl, err := s.Store.CreateSplitRule(r.Context(), tx, db.SplitRule{
		UserID:           au.ID,
		Name:             name,
		DestinationType:  req.DestinationType,
		WalletID:         walletID,
		BeneficiaryID:    beneficiaryID,
		AllocationMethod: req.AllocationMethod,
		FixedAmountKobo:  req.FixedAmountKobo,
		PercentageBps:    req.PercentageBps,
		Priority:         int16(req.Priority),
		Status:           status,
	})
	if errors.Is(err, db.ErrConflict) {
		writeError(w, r, http.StatusConflict, "conflict", "a split rule already exists for this destination; reconfigure it instead", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to create split rule", nil)
		return
	}
	rl.DestinationName = destName

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "split_rule.created",
		ResourceType: "split_rule",
		ResourceID:   rl.ID.String(),
		Metadata:     map[string]any{"status": rl.Status, "priority": rl.Priority, "method": rl.AllocationMethod},
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit rule", nil)
		return
	}
	writeJSON(w, http.StatusCreated, mapSplitRule(rl))
}

func (s *Server) handleGetSplitRule(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	rl, err := s.Store.GetSplitRuleByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "split rule not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load split rule", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapSplitRule(rl))
}

func (s *Server) handleUpdateSplitRule(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	existing, err := s.Store.GetSplitRuleByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "split rule not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load split rule", nil)
		return
	}

	var req struct {
		Name             *string `json:"name"`
		AllocationMethod *string `json:"allocation_method"`
		FixedAmountKobo  *int64  `json:"fixed_amount_kobo"`
		PercentageBps    *int32  `json:"percentage_bps"`
		Priority         *int    `json:"priority"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}

	name := existing.Name
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		name = strings.TrimSpace(*req.Name)
	}
	method := existing.AllocationMethod
	fixed := existing.FixedAmountKobo
	pct := existing.PercentageBps
	if req.AllocationMethod != nil {
		method = *req.AllocationMethod
		fixed = req.FixedAmountKobo
		pct = req.PercentageBps
	} else {
		if req.FixedAmountKobo != nil {
			fixed = req.FixedAmountKobo
		}
		if req.PercentageBps != nil {
			pct = req.PercentageBps
		}
	}
	prio := int(existing.Priority)
	if req.Priority != nil {
		prio = *req.Priority
	}
	if msg := validateAllocation(method, fixed, pct, prio); msg != "" {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", msg, nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	updated, err := s.Store.UpdateSplitRule(r.Context(), tx, id, au.ID, name, method, fixed, pct, int16(prio))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update split rule", nil)
		return
	}
	updated.DestinationName = existing.DestinationName
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "split_rule.updated",
		ResourceType: "split_rule",
		ResourceID:   id.String(),
		Metadata:     map[string]any{"priority": updated.Priority, "method": updated.AllocationMethod},
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapSplitRule(updated))
}

func (s *Server) handleDeleteSplitRule(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	if err := s.Store.SoftDeleteSplitRule(r.Context(), tx, id, au.ID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, r, http.StatusNotFound, "not_found", "split rule not found", nil)
			return
		}
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to delete split rule", nil)
		return
	}
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "split_rule.deleted",
		ResourceType: "split_rule",
		ResourceID:   id.String(),
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) transitionSplitRule(w http.ResponseWriter, r *http.Request, targetStatus string, requireKYC bool, auditAction string) {
	au, _ := UserFromContext(r.Context())
	id, ok := parseUUIDParam(w, r, "id")
	if !ok {
		return
	}
	if requireKYC {
		if _, err := s.checkUserEligibility(r.Context(), au.ID, eligibility.ActionActivateRule, 0); err != nil {
			writeEligibilityError(w, r, err)
			return
		}
	}

	existing, err := s.Store.GetSplitRuleByIDForUser(r.Context(), s.Store.Pool, id, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "not_found", "split rule not found", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load split rule", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	updated, err := s.Store.UpdateSplitRuleStatus(r.Context(), tx, id, au.ID, targetStatus)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update split rule status", nil)
		return
	}
	updated.DestinationName = existing.DestinationName
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       auditAction,
		ResourceType: "split_rule",
		ResourceID:   id.String(),
		Metadata:     map[string]any{"status": targetStatus},
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapSplitRule(updated))
}

func (s *Server) handleActivateSplitRule(w http.ResponseWriter, r *http.Request) {
	s.transitionSplitRule(w, r, "active", true, "split_rule.activated")
}

func (s *Server) handlePauseSplitRule(w http.ResponseWriter, r *http.Request) {
	s.transitionSplitRule(w, r, "paused", false, "split_rule.paused")
}

func (s *Server) handleResumeSplitRule(w http.ResponseWriter, r *http.Request) {
	s.transitionSplitRule(w, r, "active", true, "split_rule.resumed")
}
