package split_test

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/muhsar27/paysplit-api/internal/split"
)

func workedExampleRules() []split.Rule {
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	return []split.Rule{
		{ID: "r1", Name: "Savings", DestinationType: split.DestWallet, DestinationID: "w1", DestinationName: "Savings", AllocationMethod: split.MethodFixed, FixedAmountKobo: 20_000_000, Priority: 1, CreatedAt: t0},
		{ID: "r2", Name: "Mother", DestinationType: split.DestBeneficiary, DestinationID: "b1", DestinationName: "Mother", AllocationMethod: split.MethodFixed, FixedAmountKobo: 10_000_000, Priority: 2, CreatedAt: t0.Add(time.Minute)},
		{ID: "r3", Name: "Brother", DestinationType: split.DestBeneficiary, DestinationID: "b2", DestinationName: "Brother", AllocationMethod: split.MethodFixed, FixedAmountKobo: 5_000_000, Priority: 3, CreatedAt: t0.Add(2 * time.Minute)},
		{ID: "r4", Name: "Tithe", DestinationType: split.DestBeneficiary, DestinationID: "b3", DestinationName: "Church", AllocationMethod: split.MethodPercentage, PercentageBps: 1000, Priority: 4, CreatedAt: t0.Add(3 * time.Minute)},
	}
}

func TestWorkedExample1_600k(t *testing.T) {
	// Salary 600,000 NGN (60,000,000 kobo): all allocated (tithe 60,000), remainder 190,000, Successful.
	res := split.Allocate(60_000_000, workedExampleRules())

	if res.OverallStatus != split.RunStatusSuccessful {
		t.Fatalf("expected successful, got %s", res.OverallStatus)
	}
	if res.RemainderKobo != 19_000_000 {
		t.Fatalf("expected remainder 19,000,000 kobo, got %d", res.RemainderKobo)
	}
	if res.TotalAllocatedKobo+res.RemainderKobo != 60_000_000 {
		t.Fatalf("invariant violated: allocated(%d)+remainder(%d) != receipt", res.TotalAllocatedKobo, res.RemainderKobo)
	}
	if res.TotalWalletKobo != 20_000_000 || res.TotalBeneficiaryKobo != 21_000_000 {
		t.Fatalf("unexpected totals wallet=%d benef=%d", res.TotalWalletKobo, res.TotalBeneficiaryKobo)
	}
	if res.Lines[3].AllocatedKobo != 6_000_000 || res.Lines[3].Status != split.LineStatusAllocated {
		t.Fatalf("expected tithe 6,000,000 kobo allocated, got %+v", res.Lines[3])
	}
}

func TestWorkedExample2_250k(t *testing.T) {
	// Salary 250,000 NGN (25,000,000 kobo):
	// 1 Savings ok (200k, 50k left); 2 Mother skipped (needs 100k, avail 50k);
	// 3 Brother ok (50k, 0 left); 4 Tithe 10% skipped (needs 25k per D-003, avail 0);
	// remainder 0; Partially Completed.
	res := split.Allocate(25_000_000, workedExampleRules())

	if res.OverallStatus != split.RunStatusPartiallyCompleted {
		t.Fatalf("expected partially_completed, got %s", res.OverallStatus)
	}
	if res.RemainderKobo != 0 {
		t.Fatalf("expected remainder 0, got %d", res.RemainderKobo)
	}
	if res.TotalAllocatedKobo != 25_000_000 {
		t.Fatalf("expected total allocated 25,000,000, got %d", res.TotalAllocatedKobo)
	}

	// Line 1: Savings allocated 200k
	if res.Lines[0].Status != split.LineStatusAllocated || res.Lines[0].AllocatedKobo != 20_000_000 {
		t.Fatalf("line 1 mismatch: %+v", res.Lines[0])
	}
	// Line 2: Mother skipped (requested 100k, available 50k)
	if res.Lines[1].Status != split.LineStatusSkipped || res.Lines[1].SkipReason != split.SkipInsufficientFunds ||
		res.Lines[1].RequestedKobo != 10_000_000 || res.Lines[1].AvailableKobo != 5_000_000 || res.Lines[1].AllocatedKobo != 0 {
		t.Fatalf("line 2 mismatch: %+v", res.Lines[1])
	}
	// Line 3: Brother allocated 50k
	if res.Lines[2].Status != split.LineStatusAllocated || res.Lines[2].AllocatedKobo != 5_000_000 {
		t.Fatalf("line 3 mismatch: %+v", res.Lines[2])
	}
	// Line 4: Tithe skipped (requested 25k = floor(250k * 10%), available 0)
	if res.Lines[3].Status != split.LineStatusSkipped || res.Lines[3].SkipReason != split.SkipInsufficientFunds ||
		res.Lines[3].RequestedKobo != 2_500_000 || res.Lines[3].AvailableKobo != 0 || res.Lines[3].AllocatedKobo != 0 {
		t.Fatalf("line 4 mismatch: %+v", res.Lines[3])
	}
}

func TestShuffledInputDeterminism(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	baseRules := []split.Rule{
		{ID: "b-id", Name: "SamePrio-LaterID", DestinationType: split.DestWallet, AllocationMethod: split.MethodFixed, FixedAmountKobo: 100_000, Priority: 1, CreatedAt: t0},
		{ID: "a-id", Name: "SamePrio-EarlierID", DestinationType: split.DestWallet, AllocationMethod: split.MethodFixed, FixedAmountKobo: 150_000, Priority: 1, CreatedAt: t0},
		{ID: "c-id", Name: "SamePrio-LaterTime", DestinationType: split.DestBeneficiary, AllocationMethod: split.MethodFixed, FixedAmountKobo: 120_000, Priority: 1, CreatedAt: t0.Add(time.Second)},
		{ID: "d-id", Name: "Pct10", DestinationType: split.DestBeneficiary, AllocationMethod: split.MethodPercentage, PercentageBps: 1000, Priority: 2, CreatedAt: t0},
	}

	baseline := split.Allocate(300_000, baseRules)
	rng := rand.New(rand.NewSource(42))
	for iter := 0; iter < 50; iter++ {
		shuffled := append([]split.Rule(nil), baseRules...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		got := split.Allocate(300_000, shuffled)
		if got.RemainderKobo != baseline.RemainderKobo || got.OverallStatus != baseline.OverallStatus || len(got.Lines) != len(baseline.Lines) {
			t.Fatalf("shuffle iter %d diverged: got=%+v want=%+v", iter, got, baseline)
		}
		for i := range baseline.Lines {
			if got.Lines[i].Rule.ID != baseline.Lines[i].Rule.ID ||
				got.Lines[i].AllocatedKobo != baseline.Lines[i].AllocatedKobo ||
				got.Lines[i].Status != baseline.Lines[i].Status {
				t.Fatalf("shuffle iter %d line %d diverged: got=%+v want=%+v", iter, i, got.Lines[i], baseline.Lines[i])
			}
		}
	}
}

func TestProperty_AllocatedPlusRemainderAlwaysEqualsReceipt(t *testing.T) {
	rng := rand.New(rand.NewSource(20261212))
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for trial := 0; trial < 1000; trial++ {
		receipt := rng.Int63n(100_000_000_000) + 1 // up to 1 billion NGN in kobo
		nRules := rng.Intn(10) + 1
		rules := make([]split.Rule, nRules)
		for i := 0; i < nRules; i++ {
			method := split.MethodFixed
			var fixed int64
			var bps int32
			if rng.Intn(2) == 0 {
				fixed = rng.Int63n(receipt/2+1) + 1
			} else {
				method = split.MethodPercentage
				bps = int32(rng.Intn(10000) + 1)
			}
			destType := split.DestWallet
			if rng.Intn(2) == 0 {
				destType = split.DestBeneficiary
			}
			rules[i] = split.Rule{
				ID:               fmt.Sprintf("rule-%d-%d", trial, i),
				Name:             fmt.Sprintf("Rule %d", i),
				DestinationType:  destType,
				AllocationMethod: method,
				FixedAmountKobo:  fixed,
				PercentageBps:    bps,
				Priority:         int16(rng.Intn(10) + 1),
				CreatedAt:        t0.Add(time.Duration(rng.Intn(1000)) * time.Second),
			}
		}

		res := split.Allocate(receipt, rules)
		var sumAlloc int64
		for _, l := range res.Lines {
			if l.AllocatedKobo < 0 || l.AvailableKobo < 0 || l.RequestedKobo < 0 {
				t.Fatalf("trial %d negative values: %+v", trial, l)
			}
			if l.Status == split.LineStatusSkipped && l.AllocatedKobo != 0 {
				t.Fatalf("trial %d skipped line allocated non-zero: %+v", trial, l)
			}
			if l.Status == split.LineStatusAllocated && l.AllocatedKobo != l.RequestedKobo {
				t.Fatalf("trial %d partial fill forbidden: %+v", trial, l)
			}
			sumAlloc += l.AllocatedKobo
		}
		if res.RemainderKobo < 0 {
			t.Fatalf("trial %d negative remainder: %d", trial, res.RemainderKobo)
		}
		if sumAlloc != res.TotalAllocatedKobo {
			t.Fatalf("trial %d total mismatch: sum=%d total=%d", trial, sumAlloc, res.TotalAllocatedKobo)
		}
		if res.TotalAllocatedKobo+res.RemainderKobo != receipt {
			t.Fatalf("trial %d invariant violated: %d + %d != %d", trial, res.TotalAllocatedKobo, res.RemainderKobo, receipt)
		}
		if res.TotalWalletKobo+res.TotalBeneficiaryKobo != res.TotalAllocatedKobo {
			t.Fatalf("trial %d dest sum mismatch", trial)
		}
	}

	// Overflow-safe check near MaxInt64
	huge := int64(math.MaxInt64 / 2)
	if got := split.PercentFloor(huge, 1000); got != huge/10 {
		t.Fatalf("overflow-safe PercentFloor failed: got=%d want=%d", got, huge/10)
	}
}
