package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	AccountTypeClearing   = "clearing"
	AccountTypeCollection = "collection"
	AccountTypeWallet     = "wallet"
	AccountTypePayoutHold = "payout_hold"

	SystemClearingCodeNGN   = "sys:clearing:NGN"
	SystemPayoutHoldCodeNGN = "sys:payout_hold:NGN"

	TxTypeSalaryCredit       = "salary_credit"
	TxTypeWalletAllocation   = "wallet_allocation"
	TxTypeTransferReserve    = "transfer_reserve"
	TxTypeTransferSettlement = "transfer_settlement"
	TxTypeTransferRelease    = "transfer_release"
	TxTypeWalletToSalary     = "wallet_to_salary"
	TxTypeReversal           = "reversal"
)

var (
	ErrUnbalanced        = errors.New("ledger transaction entries must sum to zero")
	ErrZeroAmount        = errors.New("ledger entry amount cannot be zero")
	ErrTooFewEntries     = errors.New("ledger transaction requires at least two entries")
	ErrInsufficientFunds = errors.New("insufficient available funds")
	ErrAccountNotFound   = errors.New("ledger account not found")
	ErrDuplicateRef      = errors.New("duplicate ledger transaction reference")
)

// Querier matches *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// EntryInput represents one leg of a double-entry ledger transaction.
// Positive AmountKobo credits the account; negative AmountKobo debits the account.
type EntryInput struct {
	AccountID  uuid.UUID
	AmountKobo int64
}

// PostInput describes a balanced ledger transaction to post atomically inside a DB transaction.
type PostInput struct {
	Reference   string
	TxType      string
	Description string
	ReversalOf  *uuid.UUID
	Metadata    map[string]any
	Entries     []EntryInput
}

// CreateAccount creates a new ledger account with no mutable balance column.
func CreateAccount(ctx context.Context, q Querier, userID *uuid.UUID, code, accountType, currency string, allowNegative bool) (uuid.UUID, error) {
	if currency == "" {
		currency = "NGN"
	}
	var id uuid.UUID
	err := q.QueryRow(ctx, `
		INSERT INTO accounts (user_id, code, account_type, currency, allow_negative)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id
	`, userID, code, accountType, currency, allowNegative).Scan(&id)
	return id, err
}

// GetAccountIDByCode resolves a ledger account ID by its unique code (e.g. sys:clearing:NGN).
func GetAccountIDByCode(ctx context.Context, q Querier, code string) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.QueryRow(ctx, `SELECT id FROM accounts WHERE code = $1`, code).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrAccountNotFound
	}
	return id, err
}

// GetBalance returns the authoritative balance computed as SUM(ledger_entries.amount_kobo).
func GetBalance(ctx context.Context, q Querier, accountID uuid.UUID) (int64, error) {
	var bal int64
	err := q.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_kobo), 0)::bigint
		FROM ledger_entries
		WHERE account_id = $1
	`, accountID).Scan(&bal)
	return bal, err
}

// PostTransaction locks all debited accounts in deterministic order, verifies balances,
// and inserts the immutable transaction + entries inside the caller's DB transaction.
func PostTransaction(ctx context.Context, tx pgx.Tx, in PostInput) (uuid.UUID, error) {
	if len(in.Entries) < 2 {
		return uuid.Nil, ErrTooFewEntries
	}
	var sum int64
	debitTotals := make(map[uuid.UUID]int64)
	for _, e := range in.Entries {
		if e.AmountKobo == 0 {
			return uuid.Nil, ErrZeroAmount
		}
		sum += e.AmountKobo
		if e.AmountKobo < 0 {
			debitTotals[e.AccountID] += e.AmountKobo
		}
	}
	if sum != 0 {
		return uuid.Nil, fmt.Errorf("%w (sum=%d)", ErrUnbalanced, sum)
	}

	// Lock every debited account in deterministic UUID order to prevent deadlocks under concurrency.
	if len(debitTotals) > 0 {
		debitIDs := make([]uuid.UUID, 0, len(debitTotals))
		for id := range debitTotals {
			debitIDs = append(debitIDs, id)
		}
		sort.Slice(debitIDs, func(i, j int) bool { return debitIDs[i].String() < debitIDs[j].String() })

		for _, accID := range debitIDs {
			var allowNeg bool
			err := tx.QueryRow(ctx, `
				SELECT allow_negative FROM accounts WHERE id = $1 FOR UPDATE
			`, accID).Scan(&allowNeg)
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, ErrAccountNotFound
			}
			if err != nil {
				return uuid.Nil, err
			}
			if !allowNeg {
				bal, err := GetBalance(ctx, tx, accID)
				if err != nil {
					return uuid.Nil, err
				}
				if bal+debitTotals[accID] < 0 {
					return uuid.Nil, fmt.Errorf("%w: account=%s available=%d required=%d",
						ErrInsufficientFunds, accID, bal, -debitTotals[accID])
				}
			}
		}
	}

	metaJSON := []byte("{}")
	if in.Metadata != nil {
		b, err := json.Marshal(in.Metadata)
		if err != nil {
			return uuid.Nil, err
		}
		metaJSON = b
	}

	var txID uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (reference, tx_type, description, reversal_of, metadata)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id
	`, in.Reference, in.TxType, in.Description, in.ReversalOf, metaJSON).Scan(&txID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return uuid.Nil, ErrDuplicateRef
		}
		return uuid.Nil, err
	}

	for _, e := range in.Entries {
		_, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (transaction_id, account_id, amount_kobo)
			VALUES ($1, $2, $3)
		`, txID, e.AccountID, e.AmountKobo)
		if err != nil {
			return uuid.Nil, err
		}
	}
	return txID, nil
}

// ReverseTransaction creates an exact offsetting reversal transaction without mutating history.
func ReverseTransaction(ctx context.Context, tx pgx.Tx, originalTxID uuid.UUID, newRef, description string) (uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		SELECT account_id, amount_kobo
		FROM ledger_entries
		WHERE transaction_id = $1
		ORDER BY id ASC
	`, originalTxID)
	if err != nil {
		return uuid.Nil, err
	}
	defer rows.Close()

	var entries []EntryInput
	for rows.Next() {
		var accID uuid.UUID
		var amt int64
		if err := rows.Scan(&accID, &amt); err != nil {
			return uuid.Nil, err
		}
		entries = append(entries, EntryInput{
			AccountID:  accID,
			AmountKobo: -amt,
		})
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	if len(entries) < 2 {
		return uuid.Nil, fmt.Errorf("original transaction %s has fewer than 2 entries", originalTxID)
	}
	return PostTransaction(ctx, tx, PostInput{
		Reference:   newRef,
		TxType:      TxTypeReversal,
		Description: description,
		ReversalOf:  &originalTxID,
		Entries:     entries,
	})
}

// VerifyGlobalZeroSum returns the sum of all ledger entries across the entire database (must be 0).
func VerifyGlobalZeroSum(ctx context.Context, q Querier) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(amount_kobo), 0)::bigint FROM ledger_entries`).Scan(&total)
	return total, err
}
