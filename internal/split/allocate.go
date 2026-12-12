package split

import (
	"math/bits"
	"sort"
	"time"
)

const (
	MethodFixed      = "fixed"
	MethodPercentage = "percentage"

	DestWallet      = "wallet"
	DestBeneficiary = "beneficiary"

	LineStatusAllocated = "allocated"
	LineStatusSkipped   = "skipped"

	SkipInsufficientFunds = "insufficient_funds"

	RunStatusSuccessful         = "successful"
	RunStatusPartiallyCompleted = "partially_completed"
	RunStatusFailed             = "failed"
	RunStatusPending            = "pending"
)

// Rule is a pure input snapshot of an active split rule.
type Rule struct {
	ID               string
	Name             string
	DestinationType  string // "wallet" or "beneficiary"
	DestinationID    string
	DestinationName  string
	AllocationMethod string // "fixed" or "percentage"
	FixedAmountKobo  int64
	PercentageBps    int32 // 1..10000 (1000 = 10%)
	Priority         int16 // 1 (highest) .. 10 (lowest)
	CreatedAt        time.Time
}

// LineResult is the pure allocation result for one rule.
type LineResult struct {
	Rule             Rule
	RequestedKobo    int64
	AvailableKobo    int64
	AllocatedKobo    int64
	Status           string // "allocated" or "skipped"
	SkipReason       string
}

// Result is the complete deterministic allocation plan for a salary receipt.
type Result struct {
	ReceiptKobo          int64
	TotalAllocatedKobo   int64
	TotalWalletKobo      int64
	TotalBeneficiaryKobo int64
	RemainderKobo        int64
	OverallStatus        string
	Lines                []LineResult
}

// PercentFloor computes floor(receipt * bps / 10000) using 128-bit overflow-safe integer math.
func PercentFloor(receiptKobo int64, bps int32) int64 {
	if receiptKobo <= 0 || bps <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(receiptKobo), uint64(bps))
	q, _ := bits.Div64(hi, lo, 10000)
	return int64(q)
}

// Allocate is a pure deterministic function over integer kobo (Brief §7).
// Rules are sorted by (priority ASC, created_at ASC, id ASC) without mutating the caller's slice.
// Percentage rules compute floor(receipt * bps / 10000) against the original receipt.
// When funds are short, the rule is skipped (recording requested & available) and evaluation continues.
func Allocate(receiptKobo int64, activeRules []Rule) Result {
	if receiptKobo < 0 {
		receiptKobo = 0
	}

	sorted := make([]Rule, len(activeRules))
	copy(sorted, activeRules)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority < sorted[j].Priority
		}
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})

	avail := receiptKobo
	lines := make([]LineResult, 0, len(sorted))
	var totalAlloc, totalWallet, totalBenef int64
	var statuses []string

	for _, rule := range sorted {
		var requested int64
		if rule.AllocationMethod == MethodFixed {
			requested = rule.FixedAmountKobo
		} else {
			requested = PercentFloor(receiptKobo, rule.PercentageBps)
		}
		if requested < 0 {
			requested = 0
		}

		if requested > avail {
			lines = append(lines, LineResult{
				Rule:          rule,
				RequestedKobo: requested,
				AvailableKobo: avail,
				AllocatedKobo: 0,
				Status:        LineStatusSkipped,
				SkipReason:    SkipInsufficientFunds,
			})
			statuses = append(statuses, "skipped")
			continue
		}

		avail -= requested
		totalAlloc += requested
		if rule.DestinationType == DestWallet {
			totalWallet += requested
		} else {
			totalBenef += requested
		}

		lines = append(lines, LineResult{
			Rule:          rule,
			RequestedKobo: requested,
			AvailableKobo: avail + requested,
			AllocatedKobo: requested,
			Status:        LineStatusAllocated,
		})
		statuses = append(statuses, "successful")
	}

	return Result{
		ReceiptKobo:          receiptKobo,
		TotalAllocatedKobo:   totalAlloc,
		TotalWalletKobo:      totalWallet,
		TotalBeneficiaryKobo: totalBenef,
		RemainderKobo:        avail,
		OverallStatus:        ComputeOverallStatus(statuses),
		Lines:                lines,
	}
}

// ComputeOverallStatus aggregates per-line execution statuses ("pending", "retrying", "successful", "failed", "skipped").
func ComputeOverallStatus(lineStatuses []string) string {
	if len(lineStatuses) == 0 {
		return RunStatusFailed
	}
	var succeeded, pending, failedOrSkipped int
	for _, st := range lineStatuses {
		switch st {
		case "successful":
			succeeded++
		case "pending", "retrying":
			pending++
		case "failed", "skipped":
			failedOrSkipped++
		}
	}
	if pending > 0 {
		return RunStatusPending
	}
	if succeeded == len(lineStatuses) {
		return RunStatusSuccessful
	}
	if succeeded > 0 && failedOrSkipped > 0 {
		return RunStatusPartiallyCompleted
	}
	return RunStatusFailed
}
