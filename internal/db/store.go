package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("record not found")
	ErrConflict = errors.New("unique constraint conflict")
)

// Querier abstracts *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

type User struct {
	ID                uuid.UUID
	Email             string
	EmailVerified     bool
	FirstName         string
	LastName          string
	Country           string
	Phone             string
	ExpectedSalaryDay *int16
	Role              string
	KYCStatus         string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type LimitsConfig struct {
	KYCTier            string
	PerTransactionKobo int64
	DailyLimitKobo     int64
	Currency           string
}

type KYCVerification struct {
	ID              uuid.UUID
	UserID          uuid.UUID
	Country         string
	Provider        string
	IDType          string
	IDNumberHash    string
	IDNumberLast4   string
	IdentityStatus  string
	LivenessStatus  string
	OverallStatus   string
	ProviderRef     string
	NextStep        string
	RejectionReason string
	VerifiedAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type CollectionAccount struct {
	ID                   uuid.UUID
	UserID               uuid.UUID
	LedgerAccountID      uuid.UUID
	Provider             string
	ProviderCustomerCode string
	ProviderAccountRef   string
	ProvisioningMode     string
	BankName             string
	BankCode             string
	AccountNumber        string
	AccountName          string
	Status               string
	FailureReason        string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type Wallet struct {
	ID                    uuid.UUID
	UserID                uuid.UUID
	LedgerAccountID       uuid.UUID
	Name                  string
	Category              string
	TargetAmountKobo      *int64
	Description           string
	BalanceKobo           int64
	TotalAllocatedKobo    int64
	TotalMovedToSalaryKobo int64
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

type Beneficiary struct {
	ID                    uuid.UUID
	UserID                uuid.UUID
	Name                  string
	Category              string
	BankName              string
	BankCode              string
	AccountNumberLast4    string
	AccountName           string
	Narration             string
	Provider              string
	ProviderRecipientCode string
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

type SplitRule struct {
	ID               uuid.UUID
	UserID           uuid.UUID
	Name             string
	DestinationType  string
	WalletID         *uuid.UUID
	BeneficiaryID    *uuid.UUID
	DestinationName  string
	AllocationMethod string
	FixedAmountKobo  *int64
	PercentageBps    *int32
	Priority         int16
	Status           string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

type AdminStats struct {
	TotalUsers               int64
	VerifiedUsers            int64
	UnverifiedUsers          int64
	TotalConfirmedSalaryKobo int64
}

type Store struct {
	Pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{Pool: pool}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (s *Store) UpsertUserFromAuth(ctx context.Context, id uuid.UUID, email string, emailVerified bool, firstName, lastName, role string) (User, error) {
	var u User
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO users (id, email, email_verified, first_name, last_name, role)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO UPDATE SET
			email = EXCLUDED.email,
			email_verified = EXCLUDED.email_verified,
			role = EXCLUDED.role,
			updated_at = now()
		RETURNING id, email, email_verified, first_name, last_name, country, phone,
		          expected_salary_day, role, kyc_status, created_at, updated_at
	`, id, email, emailVerified, firstName, lastName, role).Scan(
		&u.ID, &u.Email, &u.EmailVerified, &u.FirstName, &u.LastName, &u.Country, &u.Phone,
		&u.ExpectedSalaryDay, &u.Role, &u.KYCStatus, &u.CreatedAt, &u.UpdatedAt,
	)
	return u, err
}

func (s *Store) GetUserByID(ctx context.Context, q Querier, id uuid.UUID) (User, error) {
	var u User
	err := q.QueryRow(ctx, `
		SELECT id, email, email_verified, first_name, last_name, country, phone,
		       expected_salary_day, role, kyc_status, created_at, updated_at
		FROM users WHERE id = $1
	`, id).Scan(
		&u.ID, &u.Email, &u.EmailVerified, &u.FirstName, &u.LastName, &u.Country, &u.Phone,
		&u.ExpectedSalaryDay, &u.Role, &u.KYCStatus, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

func (s *Store) UpdateUserProfile(ctx context.Context, q Querier, id uuid.UUID, firstName, lastName, country, phone string) (User, error) {
	var u User
	err := q.QueryRow(ctx, `
		UPDATE users
		SET first_name = COALESCE(NULLIF($2::text, ''), first_name),
		    last_name  = COALESCE(NULLIF($3::text, ''), last_name),
		    country    = $4,
		    phone      = $5,
		    updated_at = now()
		WHERE id = $1
		RETURNING id, email, email_verified, first_name, last_name, country, phone,
		          expected_salary_day, role, kyc_status, created_at, updated_at
	`, id, firstName, lastName, country, phone).Scan(
		&u.ID, &u.Email, &u.EmailVerified, &u.FirstName, &u.LastName, &u.Country, &u.Phone,
		&u.ExpectedSalaryDay, &u.Role, &u.KYCStatus, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

func (s *Store) UpdateUserSalaryDay(ctx context.Context, q Querier, id uuid.UUID, day int16) (User, error) {
	var u User
	err := q.QueryRow(ctx, `
		UPDATE users
		SET expected_salary_day = $2, updated_at = now()
		WHERE id = $1
		RETURNING id, email, email_verified, first_name, last_name, country, phone,
		          expected_salary_day, role, kyc_status, created_at, updated_at
	`, id, day).Scan(
		&u.ID, &u.Email, &u.EmailVerified, &u.FirstName, &u.LastName, &u.Country, &u.Phone,
		&u.ExpectedSalaryDay, &u.Role, &u.KYCStatus, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

func (s *Store) UpdateUserKYCStatus(ctx context.Context, q Querier, id uuid.UUID, status string) error {
	_, err := q.Exec(ctx, `UPDATE users SET kyc_status = $2, updated_at = now() WHERE id = $1`, id, status)
	return err
}

func (s *Store) GetLimitsByTier(ctx context.Context, q Querier, tier string) (LimitsConfig, error) {
	var l LimitsConfig
	err := q.QueryRow(ctx, `
		SELECT kyc_tier, per_transaction_kobo, daily_limit_kobo, currency
		FROM limits_config WHERE kyc_tier = $1
	`, tier).Scan(&l.KYCTier, &l.PerTransactionKobo, &l.DailyLimitKobo, &l.Currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return LimitsConfig{KYCTier: tier, Currency: "NGN"}, nil
	}
	return l, err
}

func (s *Store) GetLatestKYCByUser(ctx context.Context, q Querier, userID uuid.UUID) (KYCVerification, error) {
	var k KYCVerification
	err := q.QueryRow(ctx, `
		SELECT id, user_id, country, provider, id_type, id_number_hash, id_number_last4,
		       identity_status, liveness_status, overall_status, provider_ref,
		       next_step, rejection_reason, verified_at, created_at, updated_at
		FROM kyc_verifications
		WHERE user_id = $1
		ORDER BY created_at DESC
		LIMIT 1
	`, userID).Scan(
		&k.ID, &k.UserID, &k.Country, &k.Provider, &k.IDType, &k.IDNumberHash, &k.IDNumberLast4,
		&k.IdentityStatus, &k.LivenessStatus, &k.OverallStatus, &k.ProviderRef,
		&k.NextStep, &k.RejectionReason, &k.VerifiedAt, &k.CreatedAt, &k.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, ErrNotFound
	}
	return k, err
}

func (s *Store) GetKYCByProviderRef(ctx context.Context, q Querier, ref string) (KYCVerification, error) {
	var k KYCVerification
	err := q.QueryRow(ctx, `
		SELECT id, user_id, country, provider, id_type, id_number_hash, id_number_last4,
		       identity_status, liveness_status, overall_status, provider_ref,
		       next_step, rejection_reason, verified_at, created_at, updated_at
		FROM kyc_verifications
		WHERE provider_ref = $1
		ORDER BY created_at DESC
		LIMIT 1
	`, ref).Scan(
		&k.ID, &k.UserID, &k.Country, &k.Provider, &k.IDType, &k.IDNumberHash, &k.IDNumberLast4,
		&k.IdentityStatus, &k.LivenessStatus, &k.OverallStatus, &k.ProviderRef,
		&k.NextStep, &k.RejectionReason, &k.VerifiedAt, &k.CreatedAt, &k.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, ErrNotFound
	}
	return k, err
}

func (s *Store) CreateKYCVerification(ctx context.Context, q Querier, k KYCVerification, encrypted []byte) (KYCVerification, error) {
	var out KYCVerification
	err := q.QueryRow(ctx, `
		INSERT INTO kyc_verifications (
			user_id, country, provider, id_type, id_number_hash, id_number_last4,
			id_number_encrypted, identity_status, liveness_status, overall_status,
			provider_ref, next_step, rejection_reason
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		RETURNING id, user_id, country, provider, id_type, id_number_hash, id_number_last4,
		          identity_status, liveness_status, overall_status, provider_ref,
		          next_step, rejection_reason, verified_at, created_at, updated_at
	`, k.UserID, k.Country, k.Provider, k.IDType, k.IDNumberHash, k.IDNumberLast4,
		encrypted, k.IdentityStatus, k.LivenessStatus, k.OverallStatus,
		k.ProviderRef, k.NextStep, k.RejectionReason).Scan(
		&out.ID, &out.UserID, &out.Country, &out.Provider, &out.IDType, &out.IDNumberHash, &out.IDNumberLast4,
		&out.IdentityStatus, &out.LivenessStatus, &out.OverallStatus, &out.ProviderRef,
		&out.NextStep, &out.RejectionReason, &out.VerifiedAt, &out.CreatedAt, &out.UpdatedAt,
	)
	return out, err
}

func (s *Store) UpdateKYCVerification(ctx context.Context, q Querier, k KYCVerification) (KYCVerification, error) {
	var out KYCVerification
	err := q.QueryRow(ctx, `
		UPDATE kyc_verifications
		SET identity_status  = $2,
		    liveness_status  = $3,
		    overall_status   = $4,
		    provider_ref     = COALESCE(NULLIF($5::text, ''), provider_ref),
		    next_step        = $6,
		    rejection_reason = $7,
		    verified_at      = $8,
		    updated_at       = now()
		WHERE id = $1 AND user_id = $9
		RETURNING id, user_id, country, provider, id_type, id_number_hash, id_number_last4,
		          identity_status, liveness_status, overall_status, provider_ref,
		          next_step, rejection_reason, verified_at, created_at, updated_at
	`, k.ID, k.IdentityStatus, k.LivenessStatus, k.OverallStatus, k.ProviderRef,
		k.NextStep, k.RejectionReason, k.VerifiedAt, k.UserID).Scan(
		&out.ID, &out.UserID, &out.Country, &out.Provider, &out.IDType, &out.IDNumberHash, &out.IDNumberLast4,
		&out.IdentityStatus, &out.LivenessStatus, &out.OverallStatus, &out.ProviderRef,
		&out.NextStep, &out.RejectionReason, &out.VerifiedAt, &out.CreatedAt, &out.UpdatedAt,
	)
	return out, err
}

func (s *Store) GetCollectionAccountByUser(ctx context.Context, q Querier, userID uuid.UUID) (CollectionAccount, error) {
	var ca CollectionAccount
	err := q.QueryRow(ctx, `
		SELECT id, user_id, ledger_account_id, provider, provider_customer_code,
		       provider_account_ref, provisioning_mode, bank_name, bank_code,
		       account_number, account_name, status, failure_reason, created_at, updated_at
		FROM collection_accounts
		WHERE user_id = $1
	`, userID).Scan(
		&ca.ID, &ca.UserID, &ca.LedgerAccountID, &ca.Provider, &ca.ProviderCustomerCode,
		&ca.ProviderAccountRef, &ca.ProvisioningMode, &ca.BankName, &ca.BankCode,
		&ca.AccountNumber, &ca.AccountName, &ca.Status, &ca.FailureReason, &ca.CreatedAt, &ca.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ca, ErrNotFound
	}
	return ca, err
}

func (s *Store) EnsureCollectionAccountPending(ctx context.Context, q Querier, userID, ledgerAccountID uuid.UUID, providerName string) (CollectionAccount, error) {
	var ca CollectionAccount
	err := q.QueryRow(ctx, `
		INSERT INTO collection_accounts (user_id, ledger_account_id, provider, status)
		VALUES ($1, $2, $3, 'pending')
		ON CONFLICT (user_id) DO UPDATE SET updated_at = now()
		RETURNING id, user_id, ledger_account_id, provider, provider_customer_code,
		          provider_account_ref, provisioning_mode, bank_name, bank_code,
		          account_number, account_name, status, failure_reason, created_at, updated_at
	`, userID, ledgerAccountID, providerName).Scan(
		&ca.ID, &ca.UserID, &ca.LedgerAccountID, &ca.Provider, &ca.ProviderCustomerCode,
		&ca.ProviderAccountRef, &ca.ProvisioningMode, &ca.BankName, &ca.BankCode,
		&ca.AccountNumber, &ca.AccountName, &ca.Status, &ca.FailureReason, &ca.CreatedAt, &ca.UpdatedAt,
	)
	return ca, err
}

func (s *Store) MarkCollectionAccountActive(ctx context.Context, q Querier, userID uuid.UUID, custCode, acctRef, mode, bankName, bankCode, acctNum, acctName string) (CollectionAccount, error) {
	var ca CollectionAccount
	err := q.QueryRow(ctx, `
		UPDATE collection_accounts
		SET provider_customer_code = $2,
		    provider_account_ref   = $3,
		    provisioning_mode      = $4,
		    bank_name              = $5,
		    bank_code              = $6,
		    account_number         = $7,
		    account_name           = $8,
		    status                 = 'active',
		    failure_reason         = '',
		    updated_at             = now()
		WHERE user_id = $1
		RETURNING id, user_id, ledger_account_id, provider, provider_customer_code,
		          provider_account_ref, provisioning_mode, bank_name, bank_code,
		          account_number, account_name, status, failure_reason, created_at, updated_at
	`, userID, custCode, acctRef, mode, bankName, bankCode, acctNum, acctName).Scan(
		&ca.ID, &ca.UserID, &ca.LedgerAccountID, &ca.Provider, &ca.ProviderCustomerCode,
		&ca.ProviderAccountRef, &ca.ProvisioningMode, &ca.BankName, &ca.BankCode,
		&ca.AccountNumber, &ca.AccountName, &ca.Status, &ca.FailureReason, &ca.CreatedAt, &ca.UpdatedAt,
	)
	return ca, err
}

func (s *Store) MarkCollectionAccountFailed(ctx context.Context, q Querier, userID uuid.UUID, reason string) (CollectionAccount, error) {
	var ca CollectionAccount
	err := q.QueryRow(ctx, `
		UPDATE collection_accounts
		SET status = 'failed', failure_reason = $2, updated_at = now()
		WHERE user_id = $1
		RETURNING id, user_id, ledger_account_id, provider, provider_customer_code,
		          provider_account_ref, provisioning_mode, bank_name, bank_code,
		          account_number, account_name, status, failure_reason, created_at, updated_at
	`, userID, reason).Scan(
		&ca.ID, &ca.UserID, &ca.LedgerAccountID, &ca.Provider, &ca.ProviderCustomerCode,
		&ca.ProviderAccountRef, &ca.ProvisioningMode, &ca.BankName, &ca.BankCode,
		&ca.AccountNumber, &ca.AccountName, &ca.Status, &ca.FailureReason, &ca.CreatedAt, &ca.UpdatedAt,
	)
	return ca, err
}

func (s *Store) CreateWallet(ctx context.Context, q Querier, userID, ledgerAccountID uuid.UUID, name, category string, target *int64, desc string) (Wallet, error) {
	var w Wallet
	err := q.QueryRow(ctx, `
		INSERT INTO wallets (user_id, ledger_account_id, name, category, target_amount_kobo, description)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, user_id, ledger_account_id, name, category, target_amount_kobo, description, created_at, updated_at
	`, userID, ledgerAccountID, name, category, target, desc).Scan(
		&w.ID, &w.UserID, &w.LedgerAccountID, &w.Name, &w.Category, &w.TargetAmountKobo, &w.Description, &w.CreatedAt, &w.UpdatedAt,
	)
	return w, err
}

func (s *Store) ListWalletsByUser(ctx context.Context, q Querier, userID uuid.UUID) ([]Wallet, error) {
	rows, err := q.Query(ctx, `
		SELECT w.id, w.user_id, w.ledger_account_id, w.name, w.category, w.target_amount_kobo, w.description,
		       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id), 0)::bigint,
		       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo > 0), 0)::bigint,
		       COALESCE((SELECT SUM(-le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo < 0), 0)::bigint,
		       w.created_at, w.updated_at
		FROM wallets w
		WHERE w.user_id = $1 AND w.deleted_at IS NULL
		ORDER BY w.created_at ASC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]Wallet, 0)
	for rows.Next() {
		var w Wallet
		if err := rows.Scan(
			&w.ID, &w.UserID, &w.LedgerAccountID, &w.Name, &w.Category, &w.TargetAmountKobo, &w.Description,
			&w.BalanceKobo, &w.TotalAllocatedKobo, &w.TotalMovedToSalaryKobo, &w.CreatedAt, &w.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) GetWalletByIDForUser(ctx context.Context, q Querier, id, userID uuid.UUID) (Wallet, error) {
	var w Wallet
	err := q.QueryRow(ctx, `
		SELECT w.id, w.user_id, w.ledger_account_id, w.name, w.category, w.target_amount_kobo, w.description,
		       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id), 0)::bigint,
		       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo > 0), 0)::bigint,
		       COALESCE((SELECT SUM(-le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo < 0), 0)::bigint,
		       w.created_at, w.updated_at
		FROM wallets w
		WHERE w.id = $1 AND w.user_id = $2 AND w.deleted_at IS NULL
	`, id, userID).Scan(
		&w.ID, &w.UserID, &w.LedgerAccountID, &w.Name, &w.Category, &w.TargetAmountKobo, &w.Description,
		&w.BalanceKobo, &w.TotalAllocatedKobo, &w.TotalMovedToSalaryKobo, &w.CreatedAt, &w.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, ErrNotFound
	}
	return w, err
}

func (s *Store) UpdateWallet(ctx context.Context, q Querier, id, userID uuid.UUID, name, category string, clearTarget bool, target *int64, desc *string) (Wallet, error) {
	var w Wallet
	err := q.QueryRow(ctx, `
		UPDATE wallets
		SET name               = COALESCE(NULLIF($3::text, ''), name),
		    category           = COALESCE(NULLIF($4::text, ''), category),
		    target_amount_kobo = CASE WHEN $5::boolean THEN NULL ELSE COALESCE($6, target_amount_kobo) END,
		    description        = COALESCE($7, description),
		    updated_at         = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
		RETURNING id, user_id, ledger_account_id, name, category, target_amount_kobo, description, created_at, updated_at
	`, id, userID, name, category, clearTarget, target, desc).Scan(
		&w.ID, &w.UserID, &w.LedgerAccountID, &w.Name, &w.Category, &w.TargetAmountKobo, &w.Description, &w.CreatedAt, &w.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, ErrNotFound
	}
	return w, err
}

func (s *Store) CountPendingItemsForWallet(ctx context.Context, q Querier, walletID, userID uuid.UUID) (int64, error) {
	var c int64
	err := q.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM transactions
		WHERE wallet_id = $1 AND user_id = $2 AND status IN ('pending', 'retrying')
	`, walletID, userID).Scan(&c)
	return c, err
}

func (s *Store) SoftDeleteWallet(ctx context.Context, q Querier, id, userID uuid.UUID) error {
	tag, err := q.Exec(ctx, `
		UPDATE wallets SET deleted_at = now(), updated_at = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
	`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CreateBeneficiary(ctx context.Context, q Querier, b Beneficiary, acctHash string, acctEnc []byte) (Beneficiary, error) {
	var out Beneficiary
	err := q.QueryRow(ctx, `
		INSERT INTO beneficiaries (
			user_id, name, category, bank_name, bank_code,
			account_number_hash, account_number_last4, account_number_encrypted,
			account_name, narration, provider, provider_recipient_code
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		RETURNING id, user_id, name, category, bank_name, bank_code, account_number_last4,
		          account_name, narration, provider, provider_recipient_code, created_at, updated_at
	`, b.UserID, b.Name, b.Category, b.BankName, b.BankCode,
		acctHash, b.AccountNumberLast4, acctEnc,
		b.AccountName, b.Narration, b.Provider, b.ProviderRecipientCode).Scan(
		&out.ID, &out.UserID, &out.Name, &out.Category, &out.BankName, &out.BankCode, &out.AccountNumberLast4,
		&out.AccountName, &out.Narration, &out.Provider, &out.ProviderRecipientCode, &out.CreatedAt, &out.UpdatedAt,
	)
	return out, err
}

func (s *Store) ListBeneficiariesByUser(ctx context.Context, q Querier, userID uuid.UUID) ([]Beneficiary, error) {
	rows, err := q.Query(ctx, `
		SELECT id, user_id, name, category, bank_name, bank_code, account_number_last4,
		       account_name, narration, provider, provider_recipient_code, created_at, updated_at
		FROM beneficiaries
		WHERE user_id = $1 AND deleted_at IS NULL
		ORDER BY created_at ASC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Beneficiary, 0)
	for rows.Next() {
		var b Beneficiary
		if err := rows.Scan(
			&b.ID, &b.UserID, &b.Name, &b.Category, &b.BankName, &b.BankCode, &b.AccountNumberLast4,
			&b.AccountName, &b.Narration, &b.Provider, &b.ProviderRecipientCode, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) GetBeneficiaryByIDForUser(ctx context.Context, q Querier, id, userID uuid.UUID) (Beneficiary, error) {
	var b Beneficiary
	err := q.QueryRow(ctx, `
		SELECT id, user_id, name, category, bank_name, bank_code, account_number_last4,
		       account_name, narration, provider, provider_recipient_code, created_at, updated_at
		FROM beneficiaries
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
	`, id, userID).Scan(
		&b.ID, &b.UserID, &b.Name, &b.Category, &b.BankName, &b.BankCode, &b.AccountNumberLast4,
		&b.AccountName, &b.Narration, &b.Provider, &b.ProviderRecipientCode, &b.CreatedAt, &b.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

func (s *Store) UpdateBeneficiary(ctx context.Context, q Querier, id, userID uuid.UUID, name, category, bankName, bankCode, acctHash, last4 string, acctEnc []byte, acctName string, narration *string, recipCode string) (Beneficiary, error) {
	var b Beneficiary
	err := q.QueryRow(ctx, `
		UPDATE beneficiaries
		SET name                     = COALESCE(NULLIF($3::text, ''), name),
		    category                 = COALESCE(NULLIF($4::text, ''), category),
		    bank_name                = COALESCE(NULLIF($5::text, ''), bank_name),
		    bank_code                = COALESCE(NULLIF($6::text, ''), bank_code),
		    account_number_hash      = COALESCE(NULLIF($7::text, ''), account_number_hash),
		    account_number_last4     = COALESCE(NULLIF($8::text, ''), account_number_last4),
		    account_number_encrypted = COALESCE($9, account_number_encrypted),
		    account_name             = COALESCE(NULLIF($10::text, ''), account_name),
		    narration                = COALESCE($11, narration),
		    provider_recipient_code  = COALESCE(NULLIF($12::text, ''), provider_recipient_code),
		    updated_at               = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
		RETURNING id, user_id, name, category, bank_name, bank_code, account_number_last4,
		          account_name, narration, provider, provider_recipient_code, created_at, updated_at
	`, id, userID, name, category, bankName, bankCode, acctHash, last4, acctEnc, acctName, narration, recipCode).Scan(
		&b.ID, &b.UserID, &b.Name, &b.Category, &b.BankName, &b.BankCode, &b.AccountNumberLast4,
		&b.AccountName, &b.Narration, &b.Provider, &b.ProviderRecipientCode, &b.CreatedAt, &b.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

func (s *Store) SoftDeleteBeneficiary(ctx context.Context, q Querier, id, userID uuid.UUID) error {
	tag, err := q.Exec(ctx, `
		UPDATE beneficiaries SET deleted_at = now(), updated_at = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
	`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CreateSplitRule(ctx context.Context, q Querier, r SplitRule) (SplitRule, error) {
	var out SplitRule
	err := q.QueryRow(ctx, `
		INSERT INTO split_rules (
			user_id, name, destination_type, wallet_id, beneficiary_id,
			allocation_method, fixed_amount_kobo, percentage_bps, priority, status
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING id, user_id, name, destination_type, wallet_id, beneficiary_id,
		          allocation_method, fixed_amount_kobo, percentage_bps, priority, status, created_at, updated_at
	`, r.UserID, r.Name, r.DestinationType, r.WalletID, r.BeneficiaryID,
		r.AllocationMethod, r.FixedAmountKobo, r.PercentageBps, r.Priority, r.Status).Scan(
		&out.ID, &out.UserID, &out.Name, &out.DestinationType, &out.WalletID, &out.BeneficiaryID,
		&out.AllocationMethod, &out.FixedAmountKobo, &out.PercentageBps, &out.Priority, &out.Status, &out.CreatedAt, &out.UpdatedAt,
	)
	if isUniqueViolation(err) {
		return out, ErrConflict
	}
	return out, err
}

func (s *Store) ListSplitRulesByUser(ctx context.Context, q Querier, userID uuid.UUID, statusFilter string) ([]SplitRule, error) {
	rows, err := q.Query(ctx, `
		SELECT sr.id, sr.user_id, sr.name, sr.destination_type, sr.wallet_id, sr.beneficiary_id,
		       COALESCE(w.name, b.name, '')::text,
		       sr.allocation_method, sr.fixed_amount_kobo, sr.percentage_bps, sr.priority, sr.status, sr.created_at, sr.updated_at
		FROM split_rules sr
		LEFT JOIN wallets w ON sr.wallet_id = w.id
		LEFT JOIN beneficiaries b ON sr.beneficiary_id = b.id
		WHERE sr.user_id = $1
		  AND sr.deleted_at IS NULL
		  AND ($2::text = '' OR sr.status = $2::text)
		ORDER BY sr.priority ASC, sr.created_at ASC, sr.id ASC
	`, userID, statusFilter)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SplitRule, 0)
	for rows.Next() {
		var r SplitRule
		if err := rows.Scan(
			&r.ID, &r.UserID, &r.Name, &r.DestinationType, &r.WalletID, &r.BeneficiaryID,
			&r.DestinationName, &r.AllocationMethod, &r.FixedAmountKobo, &r.PercentageBps,
			&r.Priority, &r.Status, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetSplitRuleByIDForUser(ctx context.Context, q Querier, id, userID uuid.UUID) (SplitRule, error) {
	var r SplitRule
	err := q.QueryRow(ctx, `
		SELECT sr.id, sr.user_id, sr.name, sr.destination_type, sr.wallet_id, sr.beneficiary_id,
		       COALESCE(w.name, b.name, '')::text,
		       sr.allocation_method, sr.fixed_amount_kobo, sr.percentage_bps, sr.priority, sr.status, sr.created_at, sr.updated_at
		FROM split_rules sr
		LEFT JOIN wallets w ON sr.wallet_id = w.id
		LEFT JOIN beneficiaries b ON sr.beneficiary_id = b.id
		WHERE sr.id = $1 AND sr.user_id = $2 AND sr.deleted_at IS NULL
	`, id, userID).Scan(
		&r.ID, &r.UserID, &r.Name, &r.DestinationType, &r.WalletID, &r.BeneficiaryID,
		&r.DestinationName, &r.AllocationMethod, &r.FixedAmountKobo, &r.PercentageBps,
		&r.Priority, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) GetSplitRuleByWalletForUser(ctx context.Context, q Querier, walletID, userID uuid.UUID) (*SplitRule, error) {
	var r SplitRule
	err := q.QueryRow(ctx, `
		SELECT sr.id, sr.user_id, sr.name, sr.destination_type, sr.wallet_id, sr.beneficiary_id,
		       COALESCE(w.name, '')::text,
		       sr.allocation_method, sr.fixed_amount_kobo, sr.percentage_bps, sr.priority, sr.status, sr.created_at, sr.updated_at
		FROM split_rules sr
		LEFT JOIN wallets w ON sr.wallet_id = w.id
		WHERE sr.wallet_id = $1 AND sr.user_id = $2 AND sr.deleted_at IS NULL
	`, walletID, userID).Scan(
		&r.ID, &r.UserID, &r.Name, &r.DestinationType, &r.WalletID, &r.BeneficiaryID,
		&r.DestinationName, &r.AllocationMethod, &r.FixedAmountKobo, &r.PercentageBps,
		&r.Priority, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

func (s *Store) GetSplitRuleByBeneficiaryForUser(ctx context.Context, q Querier, beneficiaryID, userID uuid.UUID) (*SplitRule, error) {
	var r SplitRule
	err := q.QueryRow(ctx, `
		SELECT sr.id, sr.user_id, sr.name, sr.destination_type, sr.wallet_id, sr.beneficiary_id,
		       COALESCE(b.name, '')::text,
		       sr.allocation_method, sr.fixed_amount_kobo, sr.percentage_bps, sr.priority, sr.status, sr.created_at, sr.updated_at
		FROM split_rules sr
		LEFT JOIN beneficiaries b ON sr.beneficiary_id = b.id
		WHERE sr.beneficiary_id = $1 AND sr.user_id = $2 AND sr.deleted_at IS NULL
	`, beneficiaryID, userID).Scan(
		&r.ID, &r.UserID, &r.Name, &r.DestinationType, &r.WalletID, &r.BeneficiaryID,
		&r.DestinationName, &r.AllocationMethod, &r.FixedAmountKobo, &r.PercentageBps,
		&r.Priority, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

func (s *Store) UpdateSplitRule(ctx context.Context, q Querier, id, userID uuid.UUID, name, method string, fixed *int64, pctBps *int32, priority int16) (SplitRule, error) {
	var r SplitRule
	err := q.QueryRow(ctx, `
		UPDATE split_rules
		SET name = $3, allocation_method = $4, fixed_amount_kobo = $5, percentage_bps = $6, priority = $7, updated_at = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
		RETURNING id, user_id, name, destination_type, wallet_id, beneficiary_id,
		          allocation_method, fixed_amount_kobo, percentage_bps, priority, status, created_at, updated_at
	`, id, userID, name, method, fixed, pctBps, priority).Scan(
		&r.ID, &r.UserID, &r.Name, &r.DestinationType, &r.WalletID, &r.BeneficiaryID,
		&r.AllocationMethod, &r.FixedAmountKobo, &r.PercentageBps, &r.Priority, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) UpdateSplitRuleStatus(ctx context.Context, q Querier, id, userID uuid.UUID, status string) (SplitRule, error) {
	var r SplitRule
	err := q.QueryRow(ctx, `
		UPDATE split_rules
		SET status = $3, updated_at = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
		RETURNING id, user_id, name, destination_type, wallet_id, beneficiary_id,
		          allocation_method, fixed_amount_kobo, percentage_bps, priority, status, created_at, updated_at
	`, id, userID, status).Scan(
		&r.ID, &r.UserID, &r.Name, &r.DestinationType, &r.WalletID, &r.BeneficiaryID,
		&r.AllocationMethod, &r.FixedAmountKobo, &r.PercentageBps, &r.Priority, &r.Status, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) SoftDeleteSplitRule(ctx context.Context, q Querier, id, userID uuid.UUID) error {
	tag, err := q.Exec(ctx, `
		UPDATE split_rules SET deleted_at = now(), updated_at = now()
		WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
	`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) EnqueueOutboxJob(ctx context.Context, q Querier, jobType, dedupeKey string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `
		INSERT INTO outbox (job_type, dedupe_key, payload)
		VALUES ($1, NULLIF($2::text, ''), $3)
		ON CONFLICT (dedupe_key) DO NOTHING
	`, jobType, dedupeKey, b)
	return err
}

func (s *Store) RecordWebhookEvent(ctx context.Context, q Querier, prov, eventKey, eventType string, rawPayload []byte) (bool, error) {
	tag, err := q.Exec(ctx, `
		INSERT INTO webhook_events (provider, event_key, event_type, payload, processed_at)
		VALUES ($1, $2, $3, $4::jsonb, now())
		ON CONFLICT (provider, event_key) DO NOTHING
	`, prov, eventKey, eventType, string(rawPayload))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (s *Store) GetAdminStats(ctx context.Context, q Querier) (AdminStats, error) {
	var st AdminStats
	err := q.QueryRow(ctx, `
		SELECT
			COUNT(*)::bigint,
			COUNT(*) FILTER (WHERE kyc_status = 'approved')::bigint,
			COUNT(*) FILTER (WHERE kyc_status <> 'approved')::bigint,
			COALESCE((SELECT SUM(amount_kobo) FROM salary_receipts), 0)::bigint
		FROM users
	`).Scan(&st.TotalUsers, &st.VerifiedUsers, &st.UnverifiedUsers, &st.TotalConfirmedSalaryKobo)
	return st, err
}
