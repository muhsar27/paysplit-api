package eligibility_test

import (
	"errors"
	"testing"

	"github.com/muhsar27/paysplit-api/internal/eligibility"
)

func TestEligibilityGate(t *testing.T) {
	verifiedLimits := eligibility.Limits{PerTransactionKobo: 500_000_000, DailyLimitKobo: 2_000_000_000}
	unverifiedLimits := eligibility.Limits{PerTransactionKobo: 0, DailyLimitKobo: 0}

	actions := []eligibility.Action{
		eligibility.ActionProvisionAccount,
		eligibility.ActionActivateRule,
		eligibility.ActionExecuteSplit,
		eligibility.ActionExternalTransfer,
		eligibility.ActionWalletToSalary,
	}

	// Unverified email is blocked for all actions.
	for _, a := range actions {
		err := eligibility.Check(eligibility.Subject{EmailVerified: false, KYCStatus: "approved"}, verifiedLimits, a, 1000)
		if !errors.Is(err, eligibility.ErrEmailNotVerified) {
			t.Fatalf("action %s: expected ErrEmailNotVerified, got %v", a, err)
		}
	}

	// Every non-approved KYC status is blocked for all restricted actions.
	for _, status := range []string{"not_started", "in_progress", "pending_review", "action_required", "rejected", "reverification_required"} {
		for _, a := range actions {
			err := eligibility.Check(eligibility.Subject{EmailVerified: true, KYCStatus: status}, unverifiedLimits, a, 1000)
			if !errors.Is(err, eligibility.ErrKYCRequired) {
				t.Fatalf("status=%s action=%s: expected ErrKYCRequired, got %v", status, a, err)
			}
		}
	}

	// Approved KYC + verified email allows all restricted actions within limits.
	for _, a := range actions {
		if err := eligibility.Check(eligibility.Subject{EmailVerified: true, KYCStatus: "approved"}, verifiedLimits, a, 100_000_000); err != nil {
			t.Fatalf("approved user action=%s: unexpected error: %v", a, err)
		}
	}

	// Per-transaction limit is enforced even after KYC approval.
	err := eligibility.Check(eligibility.Subject{EmailVerified: true, KYCStatus: "approved"}, verifiedLimits, eligibility.ActionExternalTransfer, 600_000_000)
	if !errors.Is(err, eligibility.ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded, got %v", err)
	}
}
