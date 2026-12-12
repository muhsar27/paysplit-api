package eligibility

import (
	"errors"
	"fmt"
)

// Action identifies a financial action gated by the backend eligibility function.
type Action string

const (
	ActionProvisionAccount Action = "provision_account"
	ActionActivateRule     Action = "activate_rule"
	ActionExecuteSplit     Action = "execute_split"
	ActionExternalTransfer Action = "external_transfer"
	ActionWalletToSalary   Action = "wallet_to_salary"
)

var (
	ErrEmailNotVerified = errors.New("verified email is required")
	ErrKYCRequired      = errors.New("KYC approval is required before performing this financial action")
	ErrLimitExceeded    = errors.New("amount exceeds configured transaction limit")
)

// Subject is the minimal user state evaluated by the eligibility gate.
type Subject struct {
	EmailVerified bool
	KYCStatus     string
}

// Limits mirrors limits_config rows for the user's KYC tier.
type Limits struct {
	PerTransactionKobo int64
	DailyLimitKobo     int64
}

// Summary is exposed to clients via GET /v1/me and GET /v1/dashboard.
type Summary struct {
	EmailVerified           bool   `json:"email_verified"`
	KYCApproved             bool   `json:"kyc_approved"`
	CanProvisionAccount     bool   `json:"can_provision_account"`
	CanActivateRules        bool   `json:"can_activate_rules"`
	CanExecuteSplits        bool   `json:"can_execute_splits"`
	CanTransferExternal     bool   `json:"can_transfer_external"`
	CanMoveWalletToSalary   bool   `json:"can_move_wallet_to_salary"`
	PerTransactionLimitKobo int64  `json:"per_transaction_limit_kobo"`
	DailyLimitKobo          int64  `json:"daily_limit_kobo"`
	BlockerReason           string `json:"blocker_reason,omitempty"`
	NextStep                string `json:"next_step,omitempty"`
}

// Evaluate computes the user's current financial capabilities from verified email + KYC status.
func Evaluate(subj Subject, limits Limits) Summary {
	kycOK := subj.KYCStatus == "approved"
	allowed := subj.EmailVerified && kycOK

	s := Summary{
		EmailVerified:           subj.EmailVerified,
		KYCApproved:             kycOK,
		CanProvisionAccount:     allowed,
		CanActivateRules:        allowed,
		CanExecuteSplits:        allowed,
		CanTransferExternal:     allowed,
		CanMoveWalletToSalary:   allowed,
		PerTransactionLimitKobo: limits.PerTransactionKobo,
		DailyLimitKobo:          limits.DailyLimitKobo,
	}

	if !subj.EmailVerified {
		s.BlockerReason = "email_not_verified"
		s.NextStep = "Verify your email address to unlock PaySplit."
	} else if !kycOK {
		s.BlockerReason = "kyc_required"
		switch subj.KYCStatus {
		case "not_started":
			s.NextStep = "Complete profile setup and submit identity verification (BVN or NIN) plus liveness check."
		case "in_progress", "action_required":
			s.NextStep = "Complete remaining identity and liveness verification steps."
		case "pending_review":
			s.NextStep = "Your verification is pending review."
		case "rejected", "reverification_required":
			s.NextStep = "Resubmit identity verification to unlock financial actions."
		default:
			s.NextStep = "Complete identity verification to unlock financial actions."
		}
	}
	return s
}

// Check is the single backend eligibility gate enforced before every restricted action.
// If amountKobo > 0, it also checks the per-transaction limit from limits_config.
func Check(subj Subject, limits Limits, action Action, amountKobo int64) error {
	if !subj.EmailVerified {
		return ErrEmailNotVerified
	}
	if subj.KYCStatus != "approved" {
		return fmt.Errorf("%w (action=%s, kyc_status=%s)", ErrKYCRequired, action, subj.KYCStatus)
	}
	if amountKobo > 0 && limits.PerTransactionKobo > 0 && amountKobo > limits.PerTransactionKobo {
		return fmt.Errorf("%w (amount=%d, limit=%d)", ErrLimitExceeded, amountKobo, limits.PerTransactionKobo)
	}
	return nil
}
