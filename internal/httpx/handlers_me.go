package httpx

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/audit"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/eligibility"
	"github.com/muhsar27/paysplit-api/internal/ledger"
)

var (
	reCountryCode = regexp.MustCompile(`^[A-Z]{2}$`)
	reNGPhone     = regexp.MustCompile(`^(\+234|234|0)[789][01]\d{8}$`)
	reIntlPhone   = regexp.MustCompile(`^\+[1-9]\d{6,14}$`)
)

type userMeResponse struct {
	ID                     uuid.UUID                  `json:"id"`
	Email                  string                     `json:"email"`
	EmailVerified          bool                       `json:"email_verified"`
	FirstName              string                     `json:"first_name"`
	LastName               string                     `json:"last_name"`
	Country                string                     `json:"country"`
	Phone                  string                     `json:"phone"`
	ExpectedSalaryDay      *int16                     `json:"expected_salary_day"`
	NextExpectedSalaryDate *string                    `json:"next_expected_salary_date"`
	Role                   string                     `json:"role"`
	KYCStatus              string                     `json:"kyc_status"`
	Eligibility            eligibility.Summary        `json:"eligibility"`
	CollectionAccount      *collectionAccountResponse `json:"collection_account,omitempty"`
	CreatedAt              time.Time                  `json:"created_at"`
}

func (s *Server) buildUserMeResponse(ctx context.Context, u db.User) (userMeResponse, error) {
	tier := "unverified"
	if u.KYCStatus == "approved" {
		tier = "verified"
	}
	limCfg, err := s.Store.GetLimitsByTier(ctx, s.Store.Pool, tier)
	if err != nil {
		return userMeResponse{}, err
	}
	elig := eligibility.Evaluate(
		eligibility.Subject{EmailVerified: u.EmailVerified, KYCStatus: u.KYCStatus},
		eligibility.Limits{PerTransactionKobo: limCfg.PerTransactionKobo, DailyLimitKobo: limCfg.DailyLimitKobo},
	)

	var nextDate *string
	if u.ExpectedSalaryDay != nil {
		d := NextExpectedSalaryDate(s.NowFn(), int(*u.ExpectedSalaryDay))
		nextDate = &d
	}

	var caResp *collectionAccountResponse
	if ca, err := s.Store.GetCollectionAccountByUser(ctx, s.Store.Pool, u.ID); err == nil {
		bal, _ := ledger.GetBalance(ctx, s.Store.Pool, ca.LedgerAccountID)
		c := mapCollectionAccount(ca, bal)
		caResp = &c
	}

	return userMeResponse{
		ID:                     u.ID,
		Email:                  u.Email,
		EmailVerified:          u.EmailVerified,
		FirstName:              u.FirstName,
		LastName:               u.LastName,
		Country:                u.Country,
		Phone:                  u.Phone,
		ExpectedSalaryDay:      u.ExpectedSalaryDay,
		NextExpectedSalaryDate: nextDate,
		Role:                   u.Role,
		KYCStatus:              u.KYCStatus,
		Eligibility:            elig,
		CollectionAccount:      caResp,
		CreatedAt:              u.CreatedAt,
	}, nil
}

func (s *Server) checkUserEligibility(ctx context.Context, userID uuid.UUID, action eligibility.Action, amountKobo int64) (db.User, error) {
	u, err := s.Store.GetUserByID(ctx, s.Store.Pool, userID)
	if err != nil {
		return u, err
	}
	tier := "unverified"
	if u.KYCStatus == "approved" {
		tier = "verified"
	}
	lim, err := s.Store.GetLimitsByTier(ctx, s.Store.Pool, tier)
	if err != nil {
		return u, err
	}
	err = eligibility.Check(
		eligibility.Subject{EmailVerified: u.EmailVerified, KYCStatus: u.KYCStatus},
		eligibility.Limits{PerTransactionKobo: lim.PerTransactionKobo, DailyLimitKobo: lim.DailyLimitKobo},
		action,
		amountKobo,
	)
	return u, err
}

func (s *Server) handleGetMe(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	u, err := s.Store.GetUserByID(r.Context(), s.Store.Pool, au.ID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to fetch user", nil)
		return
	}
	resp, err := s.buildUserMeResponse(r.Context(), u)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to build user response", nil)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Country   string `json:"country"`
		Phone     string `json:"phone"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}

	country := strings.ToUpper(strings.TrimSpace(req.Country))
	phone := strings.ReplaceAll(strings.TrimSpace(req.Phone), " ", "")
	if !reCountryCode.MatchString(country) {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "country must be a 2-letter ISO code (e.g. NG)", nil)
		return
	}
	if country == "NG" {
		if !reNGPhone.MatchString(phone) {
			writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "phone must be a valid Nigerian phone number (+234... or 080...)", nil)
			return
		}
		if strings.HasPrefix(phone, "0") {
			phone = "+234" + phone[1:]
		} else if strings.HasPrefix(phone, "234") {
			phone = "+" + phone
		}
	} else if !reIntlPhone.MatchString(phone) {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "phone must be in E.164 format (+countrycode...)", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	u, err := s.Store.UpdateUserProfile(r.Context(), tx, au.ID, strings.TrimSpace(req.FirstName), strings.TrimSpace(req.LastName), country, phone)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update profile", nil)
		return
	}

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "profile.updated",
		ResourceType: "user",
		ResourceID:   au.ID.String(),
		Metadata:     map[string]any{"country": country},
		RequestID:    RequestIDFromContext(r.Context()),
	})

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit profile update", nil)
		return
	}

	resp, err := s.buildUserMeResponse(r.Context(), u)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to build response", nil)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateSalaryDate(w http.ResponseWriter, r *http.Request) {
	au, _ := UserFromContext(r.Context())
	var req struct {
		ExpectedSalaryDay int `json:"expected_salary_day"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, "validation_error", "invalid JSON payload", nil)
		return
	}
	if req.ExpectedSalaryDay < 1 || req.ExpectedSalaryDay > 31 {
		writeError(w, r, http.StatusUnprocessableEntity, "validation_error", "expected_salary_day must be between 1 and 31", nil)
		return
	}

	tx, err := s.Store.Pool.Begin(r.Context())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "database error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	u, err := s.Store.UpdateUserSalaryDay(r.Context(), tx, au.ID, int16(req.ExpectedSalaryDay))
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to update salary date", nil)
		return
	}

	_ = audit.Log(r.Context(), tx, audit.Entry{
		ActorID:      &au.ID,
		ActorRole:    au.Role,
		Action:       "salary_date.updated",
		ResourceType: "user",
		ResourceID:   au.ID.String(),
		Metadata:     map[string]any{"expected_salary_day": req.ExpectedSalaryDay},
		RequestID:    RequestIDFromContext(r.Context()),
	})

	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to commit salary date update", nil)
		return
	}

	resp, err := s.buildUserMeResponse(r.Context(), u)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to build response", nil)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.Store.GetAdminStats(r.Context(), s.Store.Pool)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to query admin stats", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{
		"total_users":                 st.TotalUsers,
		"verified_users":              st.VerifiedUsers,
		"unverified_users":            st.UnverifiedUsers,
		"total_confirmed_salary_kobo": st.TotalConfirmedSalaryKobo,
	})
}

func writeEligibilityError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, eligibility.ErrEmailNotVerified):
		writeError(w, r, http.StatusForbidden, "email_not_verified", err.Error(), nil)
	case errors.Is(err, eligibility.ErrKYCRequired):
		writeError(w, r, http.StatusForbidden, "kyc_required", err.Error(), map[string]any{
			"next_step": "Complete identity verification and liveness check to unlock this action.",
		})
	case errors.Is(err, eligibility.ErrLimitExceeded):
		writeError(w, r, http.StatusUnprocessableEntity, "limit_exceeded", err.Error(), nil)
	default:
		writeError(w, r, http.StatusInternalServerError, "internal_error", "failed to verify eligibility", nil)
	}
}
