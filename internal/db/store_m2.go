package db

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type SalaryReceipt struct {
	ID                  uuid.UUID
	UserID              uuid.UUID
	CollectionAccountID uuid.UUID
	Provider            string
	ProviderReference   string
	AmountKobo          int64
	FeeKobo             int64
	Currency            string
	Environment         string
	LedgerTransactionID uuid.UUID
	Status              string
	StatusReason        string
	ReceivedAt          time.Time
	CreatedAt           time.Time
}

type SplitRun struct {
	ID                   uuid.UUID
	UserID               uuid.UUID
	SalaryReceiptID      uuid.UUID
	TriggerType          string
	TotalReceiptKobo     int64
	TotalWalletKobo      int64
	TotalBeneficiaryKobo int64
	RemainderKobo        int64
	Status               string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type SplitLine struct {
	ID                  uuid.UUID
	SplitRunID          uuid.UUID
	SplitRuleID         uuid.UUID
	RuleName            string
	DestinationType     string
	DestinationID       uuid.UUID
	DestinationName     string
	Priority            int16
	AllocationMethod    string
	RequestedKobo       int64
	AvailableKobo       int64
	AllocatedKobo       int64
	Status              string
	SkipReason          string
	LedgerTransactionID *uuid.UUID
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type Transfer struct {
	ID                   uuid.UUID
	UserID               uuid.UUID
	SplitRunID           uuid.UUID
	SplitLineID          uuid.UUID
	BeneficiaryID        uuid.UUID
	Provider             string
	ProviderReference    string
	ProviderTransferCode string
	RecipientCode        string
	AmountKobo           int64
	FeeKobo              int64
	Currency             string
	Status               string
	Attempts             int
	LastError            string
	HoldLedgerTxID       uuid.UUID
	FinalLedgerTxID      *uuid.UUID
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type Transaction struct {
	ID                uuid.UUID
	UserID            uuid.UUID
	Reference         string
	TxType            string
	Status            string
	AmountKobo        int64
	FeeKobo           int64
	Currency          string
	SourceLabel       string
	DestinationLabel  string
	WalletID          *uuid.UUID
	BeneficiaryID     *uuid.UUID
	SplitRunID        *uuid.UUID
	SplitLineID       *uuid.UUID
	TransferID        *uuid.UUID
	SalaryReceiptID   *uuid.UUID
	ProviderReference string
	Description       string
	FailureReason     string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type TransactionFilter struct {
	TxType        string
	Status        string
	WalletID      *uuid.UUID
	BeneficiaryID *uuid.UUID
	From          *time.Time
	To            *time.Time
	Query         string
	Cursor        string
	Limit         int
}

type AdminPayIn struct {
	ID                  uuid.UUID
	AdminUserID         uuid.UUID
	TargetUserID        uuid.UUID
	CollectionAccountID uuid.UUID
	AmountKobo          int64
	ProviderReference   string
	Environment         string
	Status              string
	SalaryReceiptID     *uuid.UUID
	SplitRunID          *uuid.UUID
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type IdempotencyRecord struct {
	RequestHash  string
	StatusCode   int
	ResponseBody []byte
}

func (s *Store) GetCollectionAccountByNumber(ctx context.Context, q Querier, acctNum string) (CollectionAccount, error) {
	var ca CollectionAccount
	err := q.QueryRow(ctx, `
		SELECT id, user_id, ledger_account_id, provider, provider_customer_code,
		       provider_account_ref, provisioning_mode, bank_name, bank_code,
		       account_number, account_name, status, failure_reason, created_at, updated_at
		FROM collection_accounts
		WHERE account_number = $1
	`, acctNum).Scan(
		&ca.ID, &ca.UserID, &ca.LedgerAccountID, &ca.Provider, &ca.ProviderCustomerCode,
		&ca.ProviderAccountRef, &ca.ProvisioningMode, &ca.BankName, &ca.BankCode,
		&ca.AccountNumber, &ca.AccountName, &ca.Status, &ca.FailureReason, &ca.CreatedAt, &ca.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ca, ErrNotFound
	}
	return ca, err
}

func (s *Store) ListSalaryReceiptsByUser(ctx context.Context, q Querier, userID uuid.UUID) ([]SalaryReceipt, error) {
	rows, err := q.Query(ctx, `
		SELECT id, user_id, collection_account_id, provider, provider_reference,
		       amount_kobo, fee_kobo, currency, environment, ledger_transaction_id,
		       status, status_reason, received_at, created_at
		FROM salary_receipts
		WHERE user_id = $1
		ORDER BY received_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SalaryReceipt, 0)
	for rows.Next() {
		var r SalaryReceipt
		if err := rows.Scan(
			&r.ID, &r.UserID, &r.CollectionAccountID, &r.Provider, &r.ProviderReference,
			&r.AmountKobo, &r.FeeKobo, &r.Currency, &r.Environment, &r.LedgerTransactionID,
			&r.Status, &r.StatusReason, &r.ReceivedAt, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetOldestUnsplitReceiptForUser(ctx context.Context, q Querier, userID uuid.UUID) (SalaryReceipt, error) {
	var r SalaryReceipt
	err := q.QueryRow(ctx, `
		SELECT sr.id, sr.user_id, sr.collection_account_id, sr.provider, sr.provider_reference,
		       sr.amount_kobo, sr.fee_kobo, sr.currency, sr.environment, sr.ledger_transaction_id,
		       sr.status, sr.status_reason, sr.received_at, sr.created_at
		FROM salary_receipts sr
		LEFT JOIN split_runs run ON run.salary_receipt_id = sr.id
		WHERE sr.user_id = $1 AND run.id IS NULL
		ORDER BY sr.received_at ASC, sr.id ASC
		LIMIT 1
	`, userID).Scan(
		&r.ID, &r.UserID, &r.CollectionAccountID, &r.Provider, &r.ProviderReference,
		&r.AmountKobo, &r.FeeKobo, &r.Currency, &r.Environment, &r.LedgerTransactionID,
		&r.Status, &r.StatusReason, &r.ReceivedAt, &r.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) GetSalaryReceiptByIDForUser(ctx context.Context, q Querier, id, userID uuid.UUID) (SalaryReceipt, error) {
	var r SalaryReceipt
	err := q.QueryRow(ctx, `
		SELECT id, user_id, collection_account_id, provider, provider_reference,
		       amount_kobo, fee_kobo, currency, environment, ledger_transaction_id,
		       status, status_reason, received_at, created_at
		FROM salary_receipts
		WHERE id = $1 AND user_id = $2
	`, id, userID).Scan(
		&r.ID, &r.UserID, &r.CollectionAccountID, &r.Provider, &r.ProviderReference,
		&r.AmountKobo, &r.FeeKobo, &r.Currency, &r.Environment, &r.LedgerTransactionID,
		&r.Status, &r.StatusReason, &r.ReceivedAt, &r.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) ListSplitRunsByUser(ctx context.Context, q Querier, userID uuid.UUID) ([]SplitRun, error) {
	rows, err := q.Query(ctx, `
		SELECT id, user_id, salary_receipt_id, trigger_type, total_receipt_kobo,
		       total_wallet_kobo, total_beneficiary_kobo, remainder_kobo, status, created_at, updated_at
		FROM split_runs
		WHERE user_id = $1
		ORDER BY created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SplitRun, 0)
	for rows.Next() {
		var r SplitRun
		if err := rows.Scan(
			&r.ID, &r.UserID, &r.SalaryReceiptID, &r.TriggerType, &r.TotalReceiptKobo,
			&r.TotalWalletKobo, &r.TotalBeneficiaryKobo, &r.RemainderKobo, &r.Status, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetSplitRunByIDForUser(ctx context.Context, q Querier, id, userID uuid.UUID) (SplitRun, error) {
	var r SplitRun
	err := q.QueryRow(ctx, `
		SELECT id, user_id, salary_receipt_id, trigger_type, total_receipt_kobo,
		       total_wallet_kobo, total_beneficiary_kobo, remainder_kobo, status, created_at, updated_at
		FROM split_runs
		WHERE id = $1 AND user_id = $2
	`, id, userID).Scan(
		&r.ID, &r.UserID, &r.SalaryReceiptID, &r.TriggerType, &r.TotalReceiptKobo,
		&r.TotalWalletKobo, &r.TotalBeneficiaryKobo, &r.RemainderKobo, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) GetSplitRunByReceiptID(ctx context.Context, q Querier, receiptID uuid.UUID) (SplitRun, error) {
	var r SplitRun
	err := q.QueryRow(ctx, `
		SELECT id, user_id, salary_receipt_id, trigger_type, total_receipt_kobo,
		       total_wallet_kobo, total_beneficiary_kobo, remainder_kobo, status, created_at, updated_at
		FROM split_runs
		WHERE salary_receipt_id = $1
	`, receiptID).Scan(
		&r.ID, &r.UserID, &r.SalaryReceiptID, &r.TriggerType, &r.TotalReceiptKobo,
		&r.TotalWalletKobo, &r.TotalBeneficiaryKobo, &r.RemainderKobo, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) ListSplitLinesByRunID(ctx context.Context, q Querier, runID uuid.UUID) ([]SplitLine, error) {
	rows, err := q.Query(ctx, `
		SELECT id, split_run_id, split_rule_id, rule_name, destination_type, destination_id,
		       destination_name, priority, allocation_method, requested_kobo, available_kobo,
		       allocated_kobo, status, skip_reason, ledger_transaction_id, created_at, updated_at
		FROM split_lines
		WHERE split_run_id = $1
		ORDER BY priority ASC, created_at ASC, id ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SplitLine, 0)
	for rows.Next() {
		var l SplitLine
		if err := rows.Scan(
			&l.ID, &l.SplitRunID, &l.SplitRuleID, &l.RuleName, &l.DestinationType, &l.DestinationID,
			&l.DestinationName, &l.Priority, &l.AllocationMethod, &l.RequestedKobo, &l.AvailableKobo,
			&l.AllocatedKobo, &l.Status, &l.SkipReason, &l.LedgerTransactionID, &l.CreatedAt, &l.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func encodeCursor(ts time.Time, id uuid.UUID) string {
	raw := ts.UTC().Format(time.RFC3339Nano) + "|" + id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(cur string) (time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(cur)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	tsStr, idStr, ok := strings.Cut(string(b), "|")
	if !ok {
		return time.Time{}, uuid.Nil, fmt.Errorf("invalid cursor")
	}
	ts, err := time.Parse(time.RFC3339Nano, tsStr)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	id, err := uuid.Parse(idStr)
	return ts, id, err
}

func (s *Store) ListTransactionsByUser(ctx context.Context, q Querier, userID uuid.UUID, f TransactionFilter) ([]Transaction, string, error) {
	limit := f.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	args := []any{userID}
	where := []string{"user_id = $1"}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if f.TxType != "" {
		where = append(where, "tx_type = "+addArg(f.TxType))
	}
	if f.Status != "" {
		where = append(where, "status = "+addArg(f.Status))
	}
	if f.WalletID != nil {
		where = append(where, "wallet_id = "+addArg(*f.WalletID))
	}
	if f.BeneficiaryID != nil {
		where = append(where, "beneficiary_id = "+addArg(*f.BeneficiaryID))
	}
	if f.From != nil {
		where = append(where, "created_at >= "+addArg(*f.From))
	}
	if f.To != nil {
		where = append(where, "created_at <= "+addArg(*f.To))
	}
	if strings.TrimSpace(f.Query) != "" {
		p := addArg("%" + strings.TrimSpace(f.Query) + "%")
		where = append(where, fmt.Sprintf("(reference ILIKE %s OR description ILIKE %s OR destination_label ILIKE %s)", p, p, p))
	}
	if f.Cursor != "" {
		cTime, cID, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", fmt.Errorf("invalid cursor: %w", err)
		}
		pTime := addArg(cTime)
		pID := addArg(cID)
		where = append(where, fmt.Sprintf("(created_at, id) < (%s, %s)", pTime, pID))
	}

	pLim := addArg(limit + 1)
	query := fmt.Sprintf(`
		SELECT id, user_id, reference, tx_type, status, amount_kobo, fee_kobo, currency,
		       source_label, destination_label, wallet_id, beneficiary_id, split_run_id,
		       split_line_id, transfer_id, salary_receipt_id, provider_reference,
		       description, failure_reason, created_at, updated_at
		FROM transactions
		WHERE %s
		ORDER BY created_at DESC, id DESC
		LIMIT %s
	`, strings.Join(where, " AND "), pLim)

	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	out := make([]Transaction, 0, limit)
	for rows.Next() {
		var t Transaction
		if err := rows.Scan(
			&t.ID, &t.UserID, &t.Reference, &t.TxType, &t.Status, &t.AmountKobo, &t.FeeKobo, &t.Currency,
			&t.SourceLabel, &t.DestinationLabel, &t.WalletID, &t.BeneficiaryID, &t.SplitRunID,
			&t.SplitLineID, &t.TransferID, &t.SalaryReceiptID, &t.ProviderReference,
			&t.Description, &t.FailureReason, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, "", err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		nextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	return out, nextCursor, nil
}

func (s *Store) GetTransactionByIDForUser(ctx context.Context, q Querier, id, userID uuid.UUID) (Transaction, error) {
	var t Transaction
	err := q.QueryRow(ctx, `
		SELECT id, user_id, reference, tx_type, status, amount_kobo, fee_kobo, currency,
		       source_label, destination_label, wallet_id, beneficiary_id, split_run_id,
		       split_line_id, transfer_id, salary_receipt_id, provider_reference,
		       description, failure_reason, created_at, updated_at
		FROM transactions
		WHERE id = $1 AND user_id = $2
	`, id, userID).Scan(
		&t.ID, &t.UserID, &t.Reference, &t.TxType, &t.Status, &t.AmountKobo, &t.FeeKobo, &t.Currency,
		&t.SourceLabel, &t.DestinationLabel, &t.WalletID, &t.BeneficiaryID, &t.SplitRunID,
		&t.SplitLineID, &t.TransferID, &t.SalaryReceiptID, &t.ProviderReference,
		&t.Description, &t.FailureReason, &t.CreatedAt, &t.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

func (s *Store) CreateAdminPayIn(ctx context.Context, q Querier, p AdminPayIn) (AdminPayIn, error) {
	var out AdminPayIn
	err := q.QueryRow(ctx, `
		INSERT INTO admin_payins (admin_user_id, target_user_id, collection_account_id, amount_kobo, provider_reference, environment, status)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING id, admin_user_id, target_user_id, collection_account_id, amount_kobo,
		          provider_reference, environment, status, salary_receipt_id, split_run_id, created_at, updated_at
	`, p.AdminUserID, p.TargetUserID, p.CollectionAccountID, p.AmountKobo, p.ProviderReference, p.Environment, p.Status).Scan(
		&out.ID, &out.AdminUserID, &out.TargetUserID, &out.CollectionAccountID, &out.AmountKobo,
		&out.ProviderReference, &out.Environment, &out.Status, &out.SalaryReceiptID, &out.SplitRunID, &out.CreatedAt, &out.UpdatedAt,
	)
	return out, err
}

func (s *Store) GetAdminPayInByRef(ctx context.Context, q Querier, ref string) (AdminPayIn, error) {
	var out AdminPayIn
	err := q.QueryRow(ctx, `
		SELECT id, admin_user_id, target_user_id, collection_account_id, amount_kobo,
		       provider_reference, environment, status, salary_receipt_id, split_run_id, created_at, updated_at
		FROM admin_payins WHERE provider_reference = $1
	`, ref).Scan(
		&out.ID, &out.AdminUserID, &out.TargetUserID, &out.CollectionAccountID, &out.AmountKobo,
		&out.ProviderReference, &out.Environment, &out.Status, &out.SalaryReceiptID, &out.SplitRunID, &out.CreatedAt, &out.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	return out, err
}

func (s *Store) ListAdminPayIns(ctx context.Context, q Querier, limit int) ([]AdminPayIn, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := q.Query(ctx, `
		SELECT id, admin_user_id, target_user_id, collection_account_id, amount_kobo,
		       provider_reference, environment, status, salary_receipt_id, split_run_id, created_at, updated_at
		FROM admin_payins
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AdminPayIn, 0)
	for rows.Next() {
		var p AdminPayIn
		if err := rows.Scan(
			&p.ID, &p.AdminUserID, &p.TargetUserID, &p.CollectionAccountID, &p.AmountKobo,
			&p.ProviderReference, &p.Environment, &p.Status, &p.SalaryReceiptID, &p.SplitRunID, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetIdempotencyRecord(ctx context.Context, q Querier, userID uuid.UUID, scope, key string) (IdempotencyRecord, error) {
	var rec IdempotencyRecord
	err := q.QueryRow(ctx, `
		SELECT request_hash, status_code, response_body
		FROM idempotency_keys
		WHERE user_id = $1 AND scope = $2 AND key = $3
	`, userID, scope, key).Scan(&rec.RequestHash, &rec.StatusCode, &rec.ResponseBody)
	if errors.Is(err, pgx.ErrNoRows) {
		return rec, ErrNotFound
	}
	return rec, err
}

func (s *Store) SaveIdempotencyRecord(ctx context.Context, q Querier, userID uuid.UUID, scope, key, reqHash string, statusCode int, body []byte) error {
	_, err := q.Exec(ctx, `
		INSERT INTO idempotency_keys (user_id, scope, key, request_hash, status_code, response_body)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb)
		ON CONFLICT (user_id, scope, key) DO NOTHING
	`, userID, scope, key, reqHash, statusCode, string(body))
	return err
}
