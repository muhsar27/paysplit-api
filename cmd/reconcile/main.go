package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/muhsar27/paysplit-api/internal/config"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/provider/paystack"
	"github.com/muhsar27/paysplit-api/internal/worker"
)

type reconcileReport struct {
	CheckedAt             string `json:"checked_at"`
	GlobalLedgerSumKobo   int64  `json:"global_ledger_sum_kobo"`
	UnbalancedTxCount     int64  `json:"unbalanced_tx_count"`
	NegativeAccountCount  int64  `json:"negative_non_clearing_account_count"`
	DuplicateSplitRuns    int64  `json:"duplicate_split_runs"`
	TransfersChecked      int    `json:"transfers_checked"`
	TransfersSettled      int    `json:"transfers_settled"`
	OpenIssuesCount       int64  `json:"open_reconciliation_issues"`
	ZeroDrift             bool   `json:"zero_drift"`
}

func main() {
	useTestDB := flag.Bool("test-db", false, "reconcile TEST_DATABASE_URL instead of DATABASE_URL")
	skipProvider := flag.Bool("skip-provider", false, "skip remote payment provider transfer checks")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("config load failed", "err", err)
		os.Exit(1)
	}

	dsn := cfg.DatabaseURL
	if *useTestDB && cfg.TestDatabaseURL != "" {
		dsn = cfg.TestDatabaseURL
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		logger.Error("db connect failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	store := db.NewStore(pool)
	var checked, settled int
	if cfg.PaystackSecretKey != "" && !*skipProvider {
		eng := worker.NewEngine(store, paystack.New(cfg.PaystackBaseURL, cfg.PaystackSecretKey), logger)
		checked, settled, _, err = eng.ReconcileTransfers(ctx, "cli:reconcile")
		if err != nil {
			logger.Error("provider transfer reconciliation failed", "err", err)
			os.Exit(1)
		}
	}

	var rep reconcileReport
	rep.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	rep.TransfersChecked = checked
	rep.TransfersSettled = settled

	rep.GlobalLedgerSumKobo, err = ledger.VerifyGlobalZeroSum(ctx, pool)
	if err != nil {
		logger.Error("global ledger sum failed", "err", err)
		os.Exit(1)
	}

	_ = pool.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM (
			SELECT transaction_id FROM ledger_entries GROUP BY transaction_id HAVING SUM(amount_kobo) <> 0
		) t
	`).Scan(&rep.UnbalancedTxCount)

	_ = pool.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM (
			SELECT a.id FROM accounts a
			JOIN ledger_entries le ON le.account_id = a.id
			WHERE a.allow_negative = false
			GROUP BY a.id
			HAVING SUM(le.amount_kobo) < 0
		) t
	`).Scan(&rep.NegativeAccountCount)

	_ = pool.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM (
			SELECT salary_receipt_id FROM split_runs GROUP BY salary_receipt_id HAVING COUNT(*) > 1
		) t
	`).Scan(&rep.DuplicateSplitRuns)

	_ = pool.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM reconciliation_issues WHERE resolved_at IS NULL
	`).Scan(&rep.OpenIssuesCount)

	rep.ZeroDrift = rep.GlobalLedgerSumKobo == 0 &&
		rep.UnbalancedTxCount == 0 &&
		rep.NegativeAccountCount == 0 &&
		rep.DuplicateSplitRuns == 0 &&
		rep.OpenIssuesCount == 0

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(rep)

	if !rep.ZeroDrift {
		fmt.Fprintln(os.Stderr, "DRIFT DETECTED")
		os.Exit(2)
	}
}
