package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/audit"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/eligibility"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/notify"
	"github.com/muhsar27/paysplit-api/internal/pii"
	"github.com/muhsar27/paysplit-api/internal/provider"
)

var reElevenDigits = regexp.MustCompile(`^\d{11}$`)

type kycStatusResponse struct {
	VerificationID  *uuid.UUID `json:"verification_id"`
	Country         string     `json:"country,omitempty"`
	Provider        string     `json:"provider,omitempty"`
	IDType          string     `json:"id_type,omitempty"`
	IDNumberMasked  string     `json:"id_number_masked,omitempty"`
	IdentityStatus  string     `json:"identity_status"`
	LivenessStatus  string     `json:"liveness_status"`
	OverallStatus   string     `json:"overall_status"`
	NextStep        string     `json:"next_step,omitempty"`
	RejectionReason string     `json:"rejection_reason,omitempty"`
	VerifiedAt      *time.Time `json:"verified_at"`
}

func mapKYCResponse(k db.KYCVerification) kycStatusResponse {
	id := k.ID
	return kycStatusResponse{
		VerificationID:  &id,
		Country:         k.Country,
		Provider:        k.Provider,
		IDType:          k.IDType,
		IDNumberMasked:  pii.Mask(k.IDNumberLast4),
		IdentityStatus:  k.IdentityStatus,
		LivenessStatus:  k.LivenessStatus,
		OverallStatus:   k.OverallStatus,
		NextStep:        k.NextStep,
		RejectionReason: k.RejectionReason,
		VerifiedAt:      k.VerifiedAt,
	}
}

type collectionAccountResponse struct {
	ID               *uuid.UUID `json:"id"`
	Status           string     `json:"status"`
	ProvisioningMode string     `json:"provisioning_mode,omitempty"`
	Provider         string     `json:"provider,omitempty"`
	BankName         string     `json:"bank_name,omitempty"`
	BankCode         string     `json:"bank_code,omitempty"`
	AccountNumber    string     `json:"account_number,omitempty"`
	AccountName      string     `json:"account_name,omitempty"`
	BalanceKobo      int64      `json:"balance_kobo"`
	Currency         string     `json:"currency"`
	FailureReason    string     `json:"failure_reason,omitempty"`
}

func mapCollectionAccount(ca db.CollectionAccount, bal int64) collectionAccountResponse {
	id := ca.ID
	return collectionAccountResponse{
		ID:               &id,
		Status:           ca.Status,
		ProvisioningMode: ca.ProvisioningMode,
		Provider:         ca.Provider,
		BankName:         ca.BankName,
		BankCode:         ca.BankCode,
		AccountNumber:    ca.AccountNumber,
		AccountName:      ca.AccountName,
		BalanceKobo:      bal,
		Currency:         "NGN",
		FailureReason:    ca.FailureReason,
	}
}

func (s *Server) handleGetKYC(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	k, err := s.Store.GetLatestKYCByUser(r.Context(), s.Store.Pool, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSON(w, http.StatusOK, kycStatusResponse{
			IdentityStatus: "not_started",
			LivenessStatus: "not_started",
			OverallStatus:  "not_started",
			NextStep:       "Set up your profile country and submit BVN or NIN verification.",
		})
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to fetch KYC status", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapKYCResponse(k))
}

func (s *Server) handleKYCIdentity(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		IDType   string `json:"id_type"`
		IDNumber string `json:"id_number"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}

	u, err := s.Store.GetUserByID(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load user", nil)
		return
	}
	if strings.TrimSpace(u.Country) == "" {
		writeError(w, r, http.StatusUnprocessableEntity, "profile_incomplete", "set your country and phone number via PATCH /v1/me/profile first", nil)
		return
	}

	adapter, err := s.KYCRouter.ForCountry(u.Country)
	if errors.Is(err, provider.ErrUnsupportedCountry) {
		writeError(w, r, http.StatusUnprocessableEntity, "unsupported_country", "identity verification is currently supported for Nigeria (NG) only", map[string]any{"country": u.Country})
		return
	}

	idType := strings.ToLower(strings.TrimSpace(req.IDType))
	idNum := strings.TrimSpace(req.IDNumber)
	if idType != "bvn" && idType != "nin" {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "id_type must be bvn or nin", nil)
		return
	}
	if !reElevenDigits.MatchString(idNum) {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "id_number must be an 11-digit BVN or NIN", nil)
		return
	}

	// Never log req.IDNumber.
	res, err := adapter.StartKYC(r.Context(), provider.KYCStartInput{
		UserID:    u.ID.String(),
		Country:   u.Country,
		IDType:    idType,
		IDNumber:  idNum,
		FirstName: u.FirstName,
		LastName:  u.LastName,
	})
	if err != nil {
		s.Logger.Error("kyc identity provider call failed", "provider", adapter.Name(), "err", err, "request_id", RequestIDFromContext(r.Context()))
		if errors.Is(err, provider.ErrProviderRateLimited) {
			writeError(w, r, http.StatusTooManyRequests, "provider_rate_limited", "verification provider rate limited; retry shortly", nil)
			return
		}
		writeError(w, r, http.StatusBadGateway, "provider_error", "identity verification provider unavailable", nil)
		return
	}

	encID, err := pii.Encrypt(s.Cfg.PIIEncryptionKey, idNum)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to protect identity data", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	rec, err := s.Store.CreateKYCVerification(r.Context(), tx, db.KYCVerification{
		UserID:          u.ID,
		Country:         u.Country,
		Provider:        res.Provider,
		IDType:          idType,
		IDNumberHash:    pii.Hash(idNum),
		IDNumberLast4:   pii.Last4(idNum),
		IdentityStatus:  res.IdentityStatus,
		LivenessStatus:  res.LivenessStatus,
		OverallStatus:   res.OverallStatus,
		ProviderRef:     res.ProviderRef,
		NextStep:        res.NextStep,
		RejectionReason: res.RejectionReason,
	}, encID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to persist verification record", nil)
		return
	}

	if err := s.Store.UpdateUserKYCStatus(r.Context(), tx, u.ID, res.OverallStatus); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update user KYC status", nil)
		return
	}

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "kyc.identity_submitted",
		ResourceType: "kyc_verification",
		ResourceID:   rec.ID.String(),
		Metadata: map[string]any{
			"id_type":         idType,
			"id_number_last4": rec.IDNumberLast4,
			"identity_status": rec.IdentityStatus,
			"overall_status":  rec.OverallStatus,
		},
		RequestID: RequestIDFromContext(r.Context()),
	})

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit verification", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapKYCResponse(rec))
}

func (s *Server) handleKYCIdentityCode(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	code := strings.TrimSpace(req.Code)
	if len(code) < 4 || len(code) > 12 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "verification code must be 4-12 characters", nil)
		return
	}

	rec, err := s.Store.GetLatestKYCByUser(r.Context(), s.Store.Pool, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, r, http.StatusUnprocessableEntity, "kyc_step_required", "submit identity verification before submitting a code", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to fetch verification", nil)
		return
	}

	adapter, err := s.KYCRouter.ForCountry(rec.Country)
	if err != nil {
		writeError(w, r, http.StatusUnprocessableEntity, "unsupported_country", "unsupported country", nil)
		return
	}

	res, err := adapter.VerifyCode(r.Context(), rec.ProviderRef, code)
	if err != nil {
		writeError(w, r, http.StatusBadGateway, "provider_error", "code verification failed", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	rec.IdentityStatus = res.IdentityStatus
	rec.OverallStatus = res.OverallStatus
	rec.NextStep = res.NextStep
	rec.RejectionReason = res.RejectionReason

	updated, err := s.Store.UpdateKYCVerification(r.Context(), tx, rec)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update verification", nil)
		return
	}
	if err := s.Store.UpdateUserKYCStatus(r.Context(), tx, au.ID, updated.OverallStatus); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update user status", nil)
		return
	}
	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "kyc.code_submitted",
		ResourceType: "kyc_verification",
		ResourceID:   updated.ID.String(),
		Metadata:     map[string]any{"identity_status": updated.IdentityStatus, "overall_status": updated.OverallStatus},
		RequestID:    RequestIDFromContext(r.Context()),
	})
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapKYCResponse(updated))
}

func (s *Server) handleKYCLiveness(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		SelfieImageBase64 string `json:"selfie_image_base64"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	if strings.TrimSpace(req.SelfieImageBase64) == "" {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "selfie_image_base64 is required", nil)
		return
	}

	rec, err := s.Store.GetLatestKYCByUser(r.Context(), s.Store.Pool, au.ID)
	if errors.Is(err, db.ErrNotFound) || rec.IdentityStatus != "passed" {
		writeError(w, r, http.StatusUnprocessableEntity, "kyc_step_required", "identity verification must pass before liveness verification", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to fetch verification", nil)
		return
	}

	adapter, err := s.KYCRouter.ForCountry(rec.Country)
	if err != nil {
		writeError(w, r, http.StatusUnprocessableEntity, "unsupported_country", "unsupported country", nil)
		return
	}

	// Selfie image is forwarded in-memory only and NEVER stored or logged.
	res, err := adapter.VerifyLiveness(r.Context(), provider.KYCLivenessInput{
		UserID:      au.ID.String(),
		ProviderRef: rec.ProviderRef,
		ImageBase64: req.SelfieImageBase64,
	})
	if err != nil {
		if errors.Is(err, provider.ErrProviderRateLimited) {
			writeError(w, r, http.StatusTooManyRequests, "provider_rate_limited", "verification provider rate limited", nil)
			return
		}
		writeError(w, r, http.StatusBadGateway, "provider_error", "liveness provider unavailable", nil)
		return
	}

	// Approved ONLY when BOTH identity and liveness have passed (Brief §10).
	approved := rec.IdentityStatus == "passed" && res.LivenessStatus == "passed" && res.OverallStatus == "approved"
	var verifiedAt *time.Time
	if approved {
		now := s.NowFn().UTC()
		verifiedAt = &now
		rec.OverallStatus = "approved"
	} else {
		rec.OverallStatus = res.OverallStatus
		if rec.OverallStatus == "approved" {
			rec.OverallStatus = "action_required"
		}
	}
	rec.LivenessStatus = res.LivenessStatus
	rec.NextStep = res.NextStep
	rec.RejectionReason = res.RejectionReason
	rec.VerifiedAt = verifiedAt

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	updated, err := s.Store.UpdateKYCVerification(r.Context(), tx, rec)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update verification", nil)
		return
	}
	if err := s.Store.UpdateUserKYCStatus(r.Context(), tx, au.ID, updated.OverallStatus); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update user status", nil)
		return
	}

	if approved {
		if err := s.enqueueProvisioningTx(r.Context(), tx, au.ID); err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to enqueue collection account provisioning", nil)
			return
		}
	}

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "kyc.liveness_completed",
		ResourceType: "kyc_verification",
		ResourceID:   updated.ID.String(),
		Metadata: map[string]any{
			"liveness_status": updated.LivenessStatus,
			"overall_status":  updated.OverallStatus,
			"approved":        approved,
		},
		RequestID: RequestIDFromContext(r.Context()),
	})

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit KYC approval", nil)
		return
	}

	// Execute provisioning immediately after approval commit so Gate 1 reaches active collection account.
	if approved {
		if _, err := s.ProvisionCollectionAccountForUser(r.Context(), au.ID, RequestIDFromContext(r.Context())); err != nil {
			s.Logger.Warn("immediate collection account provisioning failed; outbox will retry", "user_id", au.ID, "err", err)
		}
	}
	if s.Notifier != nil {
		_ = s.Notifier.Emit(r.Context(), s.Store.Pool, notify.Event{
			UserID:      au.ID,
			Email:       au.Email,
			EventKey:    "kyc_result:" + updated.ID.String() + ":" + updated.OverallStatus,
			Category:    notify.CategoryVerificationResult,
			IsMandatory: true,
			Title:       "Identity verification update: " + updated.OverallStatus,
			Body:        "Your PaySplit KYC verification status is now: " + updated.OverallStatus,
		})
	}

	writeJSON(w, http.StatusOK, mapKYCResponse(updated))
}

func (s *Server) enqueueProvisioningTx(ctx context.Context, q db.Querier, userID uuid.UUID) error {
	_, err := s.Store.GetCollectionAccountByUser(ctx, q, userID)
	if errors.Is(err, db.ErrNotFound) {
		ledgerAccID, err := ledger.CreateAccount(ctx, q, &userID, "user:"+userID.String()+":collection:NGN", ledger.AccountTypeCollection, "NGN", false)
		if err != nil {
			return err
		}
		if _, err := s.Store.EnsureCollectionAccountPending(ctx, q, userID, ledgerAccID, s.Payments.Name()); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return s.Store.EnqueueOutboxJob(ctx, q, "provision_collection_account", "provision:"+userID.String(), map[string]string{
		"user_id": userID.String(),
	})
}

// ProvisionCollectionAccountForUser is idempotent and invoked both on KYC approval and retries.
func (s *Server) ProvisionCollectionAccountForUser(ctx context.Context, userID uuid.UUID, requestID string) (db.CollectionAccount, error) {
	u, err := s.checkUserEligibility(ctx, userID, eligibility.ActionProvisionAccount, 0)
	if err != nil {
		return db.CollectionAccount{}, err
	}

	ca, err := s.Store.GetCollectionAccountByUser(ctx, s.Store.Pool, userID)
	if errors.Is(err, db.ErrNotFound) {
		tx, err := s.Store.Pool.Begin(ctx)
		if err != nil {
			return db.CollectionAccount{}, err
		}
		defer tx.Rollback(ctx)
		if err := s.enqueueProvisioningTx(ctx, tx, userID); err != nil {
			return db.CollectionAccount{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return db.CollectionAccount{}, err
		}
		ca, err = s.Store.GetCollectionAccountByUser(ctx, s.Store.Pool, userID)
		if err != nil {
			return db.CollectionAccount{}, err
		}
	} else if err != nil {
		return db.CollectionAccount{}, err
	}

	if ca.Status == "active" {
		return ca, nil
	}

	res, err := s.Payments.ProvisionCollectionAccount(ctx, provider.ProvisionAccountInput{
		UserID:    u.ID.String(),
		Email:     u.Email,
		FirstName: u.FirstName,
		LastName:  u.LastName,
		Phone:     u.Phone,
		Country:   u.Country,
	})
	if err != nil {
		failed, _ := s.Store.MarkCollectionAccountFailed(ctx, s.Store.Pool, userID, err.Error())
		_ = audit.Log(ctx, s.Store.Pool, audit.Entry{
			ActorID:      &userID,
			ActorRole:    "system",
			Action:       "collection_account.provision_failed",
			ResourceType: "collection_account",
			ResourceID:   ca.ID.String(),
			Metadata:     map[string]any{"reason": err.Error()},
			RequestID:    requestID,
		})
		return failed, err
	}

	active, err := s.Store.MarkCollectionAccountActive(
		ctx, s.Store.Pool, userID,
		res.ProviderCustomerCode, res.ProviderAccountRef, res.ProvisioningMode,
		res.BankName, res.BankCode, res.AccountNumber, res.AccountName,
	)
	if err != nil {
		return db.CollectionAccount{}, err
	}
	_, _ = s.Store.Pool.Exec(ctx, `
		UPDATE outbox SET status = 'done', locked_at = NULL, locked_by = NULL, updated_at = now()
		WHERE dedupe_key = $1
	`, "provision:"+userID.String())
	_ = audit.Log(ctx, s.Store.Pool, audit.Entry{
		ActorID:      &userID,
		ActorRole:    "system",
		Action:       "collection_account.provisioned",
		ResourceType: "collection_account",
		ResourceID:   active.ID.String(),
		Metadata: map[string]any{
			"provider":          res.Provider,
			"provisioning_mode": res.ProvisioningMode,
			"bank_name":         res.BankName,
		},
		RequestID: requestID,
	})
	return active, nil
}

func (s *Server) handleGetCollectionAccount(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	ca, err := s.Store.GetCollectionAccountByUser(r.Context(), s.Store.Pool, au.ID)
	if errors.Is(err, db.ErrNotFound) {
		writeJSON(w, http.StatusOK, collectionAccountResponse{
			Status:      "not_provisioned",
			BalanceKobo: 0,
			Currency:    "NGN",
		})
		return
	}
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to load collection account", nil)
		return
	}
	bal, err := ledger.GetBalance(r.Context(), s.Store.Pool, ca.LedgerAccountID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to compute collection balance", nil)
		return
	}
	writeJSON(w, http.StatusOK, mapCollectionAccount(ca, bal))
}

func (s *Server) handleProvisionCollectionAccount(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	ca, err := s.ProvisionCollectionAccountForUser(r.Context(), au.ID, RequestIDFromContext(r.Context()))
	if err != nil {
		if errors.Is(err, eligibility.ErrKYCRequired) || errors.Is(err, eligibility.ErrEmailNotVerified) || errors.Is(err, eligibility.ErrLimitExceeded) {
			writeEligibilityError(w, r, err)
			return
		}
		writeError(w, r, http.StatusBadGateway, "provider_error", "collection account provisioning failed; you may retry", nil)
		return
	}
	bal, _ := ledger.GetBalance(r.Context(), s.Store.Pool, ca.LedgerAccountID)
	writeJSON(w, http.StatusOK, mapCollectionAccount(ca, bal))
}

func (s *Server) handleDojahWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "failed to read webhook body", nil)
		return
	}
	adapter, err := s.KYCRouter.ForCountry("NG")
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "kyc adapter unavailable", nil)
		return
	}
	evt, err := adapter.HandleWebhook(r.Context(), rawBody, r.Header)
	if errors.Is(err, provider.ErrInvalidWebhookSig) {
		writeError(w, r, http.StatusUnauthorized, "invalid_signature", "invalid webhook signature", nil)
		return
	}
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid webhook payload", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	inserted, err := s.Store.RecordWebhookEvent(r.Context(), tx, adapter.Name(), evt.EventKey, evt.EventType, rawBody)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to record webhook event", nil)
		return
	}
	if !inserted {
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate_ignored"})
		return
	}

	var newlyApprovedUser *uuid.UUID
	rec, err := s.Store.GetKYCByProviderRef(r.Context(), tx, evt.ProviderRef)
	if err == nil && rec.OverallStatus != "approved" {
		rec.IdentityStatus = evt.IdentityStatus
		rec.LivenessStatus = evt.LivenessStatus
		rec.OverallStatus = evt.OverallStatus
		rec.RejectionReason = evt.RejectionReason
		if evt.OverallStatus == "approved" {
			now := s.NowFn().UTC()
			rec.VerifiedAt = &now
			uid := rec.UserID
			newlyApprovedUser = &uid
			if err := s.enqueueProvisioningTx(r.Context(), tx, rec.UserID); err != nil {
				writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to enqueue provisioning", nil)
				return
			}
		}
		if _, err := s.Store.UpdateKYCVerification(r.Context(), tx, rec); err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update KYC verification", nil)
			return
		}
		if err := s.Store.UpdateUserKYCStatus(r.Context(), tx, rec.UserID, rec.OverallStatus); err != nil {
			writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update user KYC status", nil)
			return
		}
	}

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit webhook", nil)
		return
	}

	if newlyApprovedUser != nil {
		_, _ = s.ProvisionCollectionAccountForUser(r.Context(), *newlyApprovedUser, RequestIDFromContext(r.Context()))
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "processed"})
}
