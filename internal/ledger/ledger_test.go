package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/config"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/ledger"
)

func setupTestDB(t *testing.T) (context.Context, func()) {
	t.Helper()
	config.LoadDotEnv("../../.env")
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres ledger tests")
	}
	ctx := context.Background()
	if err := db.RunMigrations(ctx, dsn); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	return ctx, func() {}
}

func TestLedgerInvariants_BalanceImmutabilityReversalAndConcurrency(t *testing.T) {
	ctx, cleanup := setupTestDB(t)
	defer cleanup()

	pool, err := db.NewPool(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	defer pool.Close()

	// Create isolated user + accounts for this test run.
	userID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, email, email_verified, first_name, last_name, kyc_status)
		VALUES ($1, $2, true, 'Ledger', 'Tester', 'approved')
	`, userID, fmt.Sprintf("ledger.%s@example.com", userID.String()[:8]))
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}

	clearingID, err := ledger.GetAccountIDByCode(ctx, pool, ledger.SystemClearingCodeNGN)
	if err != nil {
		t.Fatalf("get clearing account: %v", err)
	}
	collID, err := ledger.CreateAccount(ctx, pool, &userID, "test:coll:"+userID.String(), ledger.AccountTypeCollection, "NGN", false)
	if err != nil {
		t.Fatalf("create collection account: %v", err)
	}
	walletID, err := ledger.CreateAccount(ctx, pool, &userID, "test:wallet:"+userID.String(), ledger.AccountTypeWallet, "NGN", false)
	if err != nil {
		t.Fatalf("create wallet account: %v", err)
	}

	// 1. Deferred Postgres trigger rejects unbalanced transaction even if posted directly in SQL.
	t.Run("deferred_trigger_rejects_unbalanced_tx", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var badTxID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO ledger_transactions (reference, tx_type, description)
			VALUES ($1, 'salary_credit', 'unbalanced test') RETURNING id
		`, "unbal_"+uuid.NewString()).Scan(&badTxID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO ledger_entries (transaction_id, account_id, amount_kobo) VALUES ($1, $2, 10000), ($1, $3, -9000)
		`, badTxID, collID, clearingID)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err == nil {
			t.Fatalf("expected deferred trigger error on unbalanced commit, got nil")
		}
	})

	// 2. Credit salary 100,000 kobo from clearing -> collection.
	var creditTxID uuid.UUID
	t.Run("salary_credit_and_immutability", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		creditTxID, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
			Reference:   "sal_" + uuid.NewString(),
			TxType:      ledger.TxTypeSalaryCredit,
			Description: "Test salary credit",
			Entries: []ledger.EntryInput{
				{AccountID: clearingID, AmountKobo: -100000},
				{AccountID: collID, AmountKobo: 100000},
			},
		})
		if err != nil {
			t.Fatalf("post salary credit: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit salary credit: %v", err)
		}

		bal, err := ledger.GetBalance(ctx, pool, collID)
		if err != nil || bal != 100000 {
			t.Fatalf("expected collection balance 100000, got %d (err=%v)", bal, err)
		}

		// Verify immutability trigger blocks UPDATE and DELETE on ledger_entries and ledger_transactions.
		if _, err := pool.Exec(ctx, `UPDATE ledger_entries SET amount_kobo = 1 WHERE transaction_id = $1`, creditTxID); err == nil {
			t.Fatalf("expected immutability trigger to block UPDATE on ledger_entries")
		}
		if _, err := pool.Exec(ctx, `DELETE FROM ledger_entries WHERE transaction_id = $1`, creditTxID); err == nil {
			t.Fatalf("expected immutability trigger to block DELETE on ledger_entries")
		}
		if _, err := pool.Exec(ctx, `DELETE FROM ledger_transactions WHERE id = $1`, creditTxID); err == nil {
			t.Fatalf("expected immutability trigger to block DELETE on ledger_transactions")
		}
	})

	// 3. Concurrent debits: 10 goroutines race to debit 40,000 kobo each from 100,000 kobo balance.
	// Strictly 2 must succeed, 8 must fail with ErrInsufficientFunds, leaving 20,000 kobo.
	t.Run("concurrent_debits_never_overdraw", func(t *testing.T) {
		const workers = 10
		const debitAmount = int64(40000)

		var succeeded atomic.Int32
		var insufficient atomic.Int32
		var otherErr atomic.Int32

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				tx, err := pool.Begin(ctx)
				if err != nil {
					otherErr.Add(1)
					return
				}
				defer tx.Rollback(ctx)
				_, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
					Reference:   fmt.Sprintf("conc_%s_%d", userID.String()[:8], idx),
					TxType:      ledger.TxTypeWalletAllocation,
					Description: "concurrent debit",
					Entries: []ledger.EntryInput{
						{AccountID: collID, AmountKobo: -debitAmount},
						{AccountID: walletID, AmountKobo: debitAmount},
					},
				})
				if errors.Is(err, ledger.ErrInsufficientFunds) {
					insufficient.Add(1)
					return
				}
				if err != nil {
					otherErr.Add(1)
					return
				}
				if err := tx.Commit(ctx); err != nil {
					otherErr.Add(1)
					return
				}
				succeeded.Add(1)
			}(i)
		}
		close(start)
		wg.Wait()

		if otherErr.Load() != 0 {
			t.Fatalf("unexpected errors during concurrent debits: %d", otherErr.Load())
		}
		if succeeded.Load() != 2 || insufficient.Load() != 8 {
			t.Fatalf("expected 2 succeeded / 8 insufficient, got %d / %d", succeeded.Load(), insufficient.Load())
		}

		collBal, _ := ledger.GetBalance(ctx, pool, collID)
		walletBal, _ := ledger.GetBalance(ctx, pool, walletID)
		if collBal != 20000 || walletBal != 80000 {
			t.Fatalf("expected coll=20000 wallet=80000, got coll=%d wallet=%d", collBal, walletBal)
		}
	})

	// 4. Reversal creates offsetting entries without mutating history.
	t.Run("reversal_restores_balance_and_preserves_zero_sum", func(t *testing.T) {
		// Post one 10,000 move from wallet -> collection, then reverse it.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		origTxID, err := ledger.PostTransaction(ctx, tx, ledger.PostInput{
			Reference:   "rev_orig_" + uuid.NewString(),
			TxType:      ledger.TxTypeWalletToSalary,
			Description: "move to reverse",
			Entries: []ledger.EntryInput{
				{AccountID: walletID, AmountKobo: -10000},
				{AccountID: collID, AmountKobo: 10000},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		tx2, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.ReverseTransaction(ctx, tx2, origTxID, "rev_off_"+uuid.NewString(), "reverse move"); err != nil {
			t.Fatal(err)
		}
		if err := tx2.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		collBal, _ := ledger.GetBalance(ctx, pool, collID)
		walletBal, _ := ledger.GetBalance(ctx, pool, walletID)
		if collBal != 20000 || walletBal != 80000 {
			t.Fatalf("after reversal expected coll=20000 wallet=80000, got coll=%d wallet=%d", collBal, walletBal)
		}

		globalSum, err := ledger.VerifyGlobalZeroSum(ctx, pool)
		if err != nil || globalSum != 0 {
			t.Fatalf("global ledger sum must be 0, got %d (err=%v)", globalSum, err)
		}
	})

	// 5. Audit log is strictly append-only.
	t.Run("audit_log_append_only_trigger", func(t *testing.T) {
		var auditID uuid.UUID
		err := pool.QueryRow(ctx, `
			INSERT INTO audit_log (actor_id, actor_role, action, resource_type, resource_id)
			VALUES ($1, 'customer', 'test.action', 'test', '1') RETURNING id
		`, userID).Scan(&auditID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE audit_log SET action = 'tampered' WHERE id = $1`, auditID); err == nil {
			t.Fatalf("expected append-only trigger to block UPDATE on audit_log")
		}
		if _, err := pool.Exec(ctx, `DELETE FROM audit_log WHERE id = $1`, auditID); err == nil {
			t.Fatalf("expected append-only trigger to block DELETE on audit_log")
		}
	})
}
