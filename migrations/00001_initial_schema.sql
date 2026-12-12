-- +goose Up

-- 1. Tiered limits configuration (FR-06, Brief §10)
CREATE TABLE limits_config (
    id BIGSERIAL PRIMARY KEY,
    kyc_tier TEXT UNIQUE NOT NULL CHECK (kyc_tier IN ('unverified', 'verified')),
    per_transaction_kobo BIGINT NOT NULL CHECK (per_transaction_kobo >= 0),
    daily_limit_kobo BIGINT NOT NULL CHECK (daily_limit_kobo >= 0),
    currency TEXT NOT NULL DEFAULT 'NGN',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO limits_config (kyc_tier, per_transaction_kobo, daily_limit_kobo, currency) VALUES
    ('unverified', 0, 0, 'NGN'),
    ('verified', 500000000, 2000000000, 'NGN');

-- 2. Users (linked 1:1 with Supabase Auth sub UUID)
CREATE TABLE users (
    id UUID PRIMARY KEY,
    email TEXT UNIQUE NOT NULL,
    email_verified BOOLEAN NOT NULL DEFAULT FALSE,
    first_name TEXT NOT NULL DEFAULT '',
    last_name TEXT NOT NULL DEFAULT '',
    country TEXT NOT NULL DEFAULT '',
    phone TEXT NOT NULL DEFAULT '',
    expected_salary_day SMALLINT NULL CHECK (expected_salary_day IS NULL OR (expected_salary_day BETWEEN 1 AND 31)),
    role TEXT NOT NULL DEFAULT 'customer' CHECK (role IN ('customer', 'admin')),
    kyc_status TEXT NOT NULL DEFAULT 'not_started' CHECK (kyc_status IN (
        'not_started', 'in_progress', 'pending_review', 'action_required',
        'approved', 'rejected', 'reverification_required'
    )),
    notification_prefs JSONB NOT NULL DEFAULT '{"email_upcoming_split":true,"email_monthly_summary":true}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_users_kyc_status ON users (kyc_status);
CREATE INDEX idx_users_role ON users (role);

-- 3. KYC verifications (never stores selfies; masks/hashes IDs)
CREATE TABLE kyc_verifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    country TEXT NOT NULL,
    provider TEXT NOT NULL,
    id_type TEXT NOT NULL CHECK (id_type IN ('bvn', 'nin')),
    id_number_hash TEXT NOT NULL,
    id_number_last4 TEXT NOT NULL,
    id_number_encrypted BYTEA NULL,
    identity_status TEXT NOT NULL DEFAULT 'pending' CHECK (identity_status IN ('pending', 'code_required', 'passed', 'failed')),
    liveness_status TEXT NOT NULL DEFAULT 'not_started' CHECK (liveness_status IN ('not_started', 'pending', 'passed', 'failed')),
    overall_status TEXT NOT NULL DEFAULT 'in_progress' CHECK (overall_status IN (
        'not_started', 'in_progress', 'pending_review', 'action_required',
        'approved', 'rejected', 'reverification_required'
    )),
    provider_ref TEXT NOT NULL DEFAULT '',
    next_step TEXT NOT NULL DEFAULT '',
    rejection_reason TEXT NOT NULL DEFAULT '',
    verified_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_kyc_verifications_user_id ON kyc_verifications (user_id, created_at DESC);

-- 4. Double-entry ledger accounts (NO balance column; balances derived via SUM(ledger_entries.amount_kobo))
CREATE TABLE accounts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NULL REFERENCES users(id),
    code TEXT UNIQUE NOT NULL,
    account_type TEXT NOT NULL CHECK (account_type IN ('clearing', 'collection', 'wallet', 'payout_hold')),
    currency TEXT NOT NULL DEFAULT 'NGN',
    allow_negative BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_accounts_user_id ON accounts (user_id);

INSERT INTO accounts (code, account_type, currency, allow_negative) VALUES
    ('sys:clearing:NGN', 'clearing', 'NGN', TRUE),
    ('sys:payout_hold:NGN', 'payout_hold', 'NGN', FALSE);

-- 5. Ledger transactions (immutable)
CREATE TABLE ledger_transactions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    reference TEXT UNIQUE NOT NULL,
    tx_type TEXT NOT NULL CHECK (tx_type IN (
        'salary_credit', 'wallet_allocation', 'transfer_reserve',
        'transfer_settlement', 'transfer_release', 'wallet_to_salary', 'reversal'
    )),
    description TEXT NOT NULL DEFAULT '',
    reversal_of UUID NULL REFERENCES ledger_transactions(id),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 6. Ledger entries (immutable, signed integer kobo, zero-sum per transaction)
CREATE TABLE ledger_entries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    transaction_id UUID NOT NULL REFERENCES ledger_transactions(id),
    account_id UUID NOT NULL REFERENCES accounts(id),
    amount_kobo BIGINT NOT NULL CHECK (amount_kobo <> 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_ledger_entries_account_id ON ledger_entries (account_id, created_at);
CREATE INDEX idx_ledger_entries_tx_id ON ledger_entries (transaction_id);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION prevent_immutable_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% rows are immutable; use a reversal or append a new record', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION check_ledger_transaction_balanced() RETURNS TRIGGER AS $$
DECLARE
    tx_sum BIGINT;
    entry_count INT;
BEGIN
    SELECT COALESCE(SUM(amount_kobo), 0), COUNT(*)
      INTO tx_sum, entry_count
      FROM ledger_entries
     WHERE transaction_id = NEW.transaction_id;

    IF entry_count < 2 OR tx_sum <> 0 THEN
        RAISE EXCEPTION 'ledger transaction % is unbalanced (sum=%, entries=%)',
            NEW.transaction_id, tx_sum, entry_count;
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER trg_ledger_transactions_immutable
    BEFORE UPDATE OR DELETE ON ledger_transactions
    FOR EACH ROW EXECUTE FUNCTION prevent_immutable_mutation();

CREATE TRIGGER trg_ledger_entries_immutable
    BEFORE UPDATE OR DELETE ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION prevent_immutable_mutation();

CREATE CONSTRAINT TRIGGER trg_ledger_entries_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION check_ledger_transaction_balanced();

-- 7. Dedicated salary collection accounts
CREATE TABLE collection_accounts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID UNIQUE NOT NULL REFERENCES users(id),
    ledger_account_id UUID UNIQUE NOT NULL REFERENCES accounts(id),
    provider TEXT NOT NULL DEFAULT 'paystack',
    provider_customer_code TEXT NOT NULL DEFAULT '',
    provider_account_ref TEXT NOT NULL DEFAULT '',
    provisioning_mode TEXT NOT NULL DEFAULT 'live' CHECK (provisioning_mode IN ('live', 'sandbox_simulated')),
    bank_name TEXT NOT NULL DEFAULT '',
    bank_code TEXT NOT NULL DEFAULT '',
    account_number TEXT NOT NULL DEFAULT '',
    account_name TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'failed')),
    failure_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX uq_collection_accounts_account_number
    ON collection_accounts (account_number)
    WHERE account_number <> '';

-- 8. Wallets (internal savings destinations, soft-deleted)
CREATE TABLE wallets (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    ledger_account_id UUID UNIQUE NOT NULL REFERENCES accounts(id),
    name TEXT NOT NULL,
    category TEXT NOT NULL CHECK (category IN (
        'Savings', 'Emergency', 'Rent', 'Bills', 'Education', 'Travel', 'Investment', 'Other'
    )),
    target_amount_kobo BIGINT NULL CHECK (target_amount_kobo IS NULL OR target_amount_kobo > 0),
    description TEXT NOT NULL DEFAULT '',
    deleted_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_wallets_user_active ON wallets (user_id) WHERE deleted_at IS NULL;

-- 9. Beneficiaries (external transfer recipients, soft-deleted, masked account numbers)
CREATE TABLE beneficiaries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    name TEXT NOT NULL,
    category TEXT NOT NULL CHECK (category IN (
        'Family', 'Personal', 'Rent', 'Utilities', 'Education', 'Bills', 'Other'
    )),
    bank_name TEXT NOT NULL,
    bank_code TEXT NOT NULL,
    account_number_hash TEXT NOT NULL,
    account_number_last4 TEXT NOT NULL,
    account_number_encrypted BYTEA NULL,
    account_name TEXT NOT NULL,
    narration TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL DEFAULT 'paystack',
    provider_recipient_code TEXT NOT NULL DEFAULT '',
    deleted_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_beneficiaries_user_active ON beneficiaries (user_id) WHERE deleted_at IS NULL;

-- 10. Split rules (max 1 non-deleted rule per destination; priority 1..10)
CREATE TABLE split_rules (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    name TEXT NOT NULL,
    destination_type TEXT NOT NULL CHECK (destination_type IN ('wallet', 'beneficiary')),
    wallet_id UUID NULL REFERENCES wallets(id),
    beneficiary_id UUID NULL REFERENCES beneficiaries(id),
    allocation_method TEXT NOT NULL CHECK (allocation_method IN ('fixed', 'percentage')),
    fixed_amount_kobo BIGINT NULL CHECK (fixed_amount_kobo IS NULL OR fixed_amount_kobo > 0),
    percentage_bps INT NULL CHECK (percentage_bps IS NULL OR (percentage_bps > 0 AND percentage_bps <= 10000)),
    priority SMALLINT NOT NULL CHECK (priority BETWEEN 1 AND 10),
    status TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'active', 'paused')),
    deleted_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_split_rule_destination CHECK (
        (destination_type = 'wallet' AND wallet_id IS NOT NULL AND beneficiary_id IS NULL) OR
        (destination_type = 'beneficiary' AND beneficiary_id IS NOT NULL AND wallet_id IS NULL)
    ),
    CONSTRAINT chk_split_rule_allocation CHECK (
        (allocation_method = 'fixed' AND fixed_amount_kobo IS NOT NULL AND percentage_bps IS NULL) OR
        (allocation_method = 'percentage' AND percentage_bps IS NOT NULL AND fixed_amount_kobo IS NULL)
    )
);

CREATE UNIQUE INDEX uq_split_rules_destination
    ON split_rules (user_id, destination_type, COALESCE(wallet_id, beneficiary_id))
    WHERE deleted_at IS NULL;

CREATE INDEX idx_split_rules_user_exec
    ON split_rules (user_id, priority ASC, created_at ASC, id ASC)
    WHERE deleted_at IS NULL;

-- 11. Salary receipts
CREATE TABLE salary_receipts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    collection_account_id UUID NOT NULL REFERENCES collection_accounts(id),
    provider TEXT NOT NULL DEFAULT 'paystack',
    provider_reference TEXT UNIQUE NOT NULL,
    amount_kobo BIGINT NOT NULL CHECK (amount_kobo > 0),
    fee_kobo BIGINT NOT NULL DEFAULT 0 CHECK (fee_kobo >= 0),
    currency TEXT NOT NULL DEFAULT 'NGN',
    environment TEXT NOT NULL DEFAULT 'test',
    ledger_transaction_id UUID NOT NULL REFERENCES ledger_transactions(id),
    status TEXT NOT NULL DEFAULT 'confirmed' CHECK (status IN ('confirmed', 'split', 'unsplit_ineligible', 'unsplit_no_rules')),
    status_reason TEXT NOT NULL DEFAULT '',
    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_salary_receipts_user_received ON salary_receipts (user_id, received_at ASC);

-- 12. Split runs (at most one run per salary receipt)
CREATE TABLE split_runs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    salary_receipt_id UUID UNIQUE NOT NULL REFERENCES salary_receipts(id),
    trigger_type TEXT NOT NULL CHECK (trigger_type IN ('auto', 'manual')),
    total_receipt_kobo BIGINT NOT NULL CHECK (total_receipt_kobo > 0),
    total_wallet_kobo BIGINT NOT NULL DEFAULT 0 CHECK (total_wallet_kobo >= 0),
    total_beneficiary_kobo BIGINT NOT NULL DEFAULT 0 CHECK (total_beneficiary_kobo >= 0),
    remainder_kobo BIGINT NOT NULL DEFAULT 0 CHECK (remainder_kobo >= 0),
    status TEXT NOT NULL CHECK (status IN ('pending', 'successful', 'partially_completed', 'failed')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_split_runs_user_created ON split_runs (user_id, created_at DESC);

-- 13. Split lines (immutable snapshots of rule & destination at run time)
CREATE TABLE split_lines (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    split_run_id UUID NOT NULL REFERENCES split_runs(id),
    split_rule_id UUID NOT NULL REFERENCES split_rules(id),
    rule_name TEXT NOT NULL,
    destination_type TEXT NOT NULL CHECK (destination_type IN ('wallet', 'beneficiary')),
    destination_id UUID NOT NULL,
    destination_name TEXT NOT NULL,
    priority SMALLINT NOT NULL,
    allocation_method TEXT NOT NULL CHECK (allocation_method IN ('fixed', 'percentage')),
    requested_kobo BIGINT NOT NULL CHECK (requested_kobo >= 0),
    available_kobo BIGINT NOT NULL CHECK (available_kobo >= 0),
    allocated_kobo BIGINT NOT NULL DEFAULT 0 CHECK (allocated_kobo >= 0),
    status TEXT NOT NULL CHECK (status IN ('pending', 'retrying', 'successful', 'failed', 'skipped')),
    skip_reason TEXT NOT NULL DEFAULT '',
    ledger_transaction_id UUID NULL REFERENCES ledger_transactions(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (split_run_id, split_rule_id)
);

CREATE INDEX idx_split_lines_run_id ON split_lines (split_run_id, priority ASC);

-- 14. External beneficiary transfers (pre-stored idempotent provider_reference)
CREATE TABLE transfers (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    split_run_id UUID NOT NULL REFERENCES split_runs(id),
    split_line_id UUID UNIQUE NOT NULL REFERENCES split_lines(id),
    beneficiary_id UUID NOT NULL REFERENCES beneficiaries(id),
    provider TEXT NOT NULL DEFAULT 'paystack',
    provider_reference TEXT UNIQUE NOT NULL,
    provider_transfer_code TEXT NOT NULL DEFAULT '',
    recipient_code TEXT NOT NULL,
    amount_kobo BIGINT NOT NULL CHECK (amount_kobo > 0),
    fee_kobo BIGINT NOT NULL DEFAULT 0 CHECK (fee_kobo >= 0),
    currency TEXT NOT NULL DEFAULT 'NGN',
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'retrying', 'success', 'failed', 'reversed')),
    attempts INT NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    hold_ledger_tx_id UUID NOT NULL REFERENCES ledger_transactions(id),
    final_ledger_tx_id UUID NULL REFERENCES ledger_transactions(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_transfers_status ON transfers (status, updated_at);
CREATE INDEX idx_transfers_user_created ON transfers (user_id, created_at DESC);

-- 15. User-facing transactions projection
CREATE TABLE transactions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    reference TEXT UNIQUE NOT NULL,
    tx_type TEXT NOT NULL CHECK (tx_type IN (
        'salary_received', 'wallet_allocation', 'beneficiary_transfer',
        'wallet_to_salary', 'fee', 'reversal'
    )),
    status TEXT NOT NULL CHECK (status IN ('pending', 'retrying', 'successful', 'failed', 'reversed')),
    amount_kobo BIGINT NOT NULL CHECK (amount_kobo > 0),
    fee_kobo BIGINT NOT NULL DEFAULT 0 CHECK (fee_kobo >= 0),
    currency TEXT NOT NULL DEFAULT 'NGN',
    source_label TEXT NOT NULL DEFAULT '',
    destination_label TEXT NOT NULL DEFAULT '',
    wallet_id UUID NULL REFERENCES wallets(id),
    beneficiary_id UUID NULL REFERENCES beneficiaries(id),
    split_run_id UUID NULL REFERENCES split_runs(id),
    split_line_id UUID NULL REFERENCES split_lines(id),
    transfer_id UUID NULL REFERENCES transfers(id),
    salary_receipt_id UUID NULL REFERENCES salary_receipts(id),
    provider_reference TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    failure_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_transactions_user_cursor ON transactions (user_id, created_at DESC, id DESC);
CREATE INDEX idx_transactions_wallet_id ON transactions (wallet_id, created_at DESC) WHERE wallet_id IS NOT NULL;
CREATE INDEX idx_transactions_beneficiary_id ON transactions (beneficiary_id, created_at DESC) WHERE beneficiary_id IS NOT NULL;

-- 16. Inbound webhook deduplication
CREATE TABLE webhook_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider TEXT NOT NULL,
    event_key TEXT NOT NULL,
    event_type TEXT NOT NULL,
    payload JSONB NOT NULL,
    processed_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (provider, event_key)
);

-- 17. Transactional outbox (claimed with FOR UPDATE SKIP LOCKED)
CREATE TABLE outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    job_type TEXT NOT NULL,
    dedupe_key TEXT UNIQUE NULL,
    payload JSONB NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'done', 'failed')),
    attempts INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 10,
    next_run_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    locked_at TIMESTAMPTZ NULL,
    locked_by TEXT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_outbox_claimable ON outbox (status, next_run_at ASC) WHERE status IN ('pending', 'processing');

-- 18. HTTP Idempotency-Key store
CREATE TABLE idempotency_keys (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    scope TEXT NOT NULL,
    key TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    status_code INT NOT NULL,
    response_body JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, scope, key)
);

-- 19. Notifications (in-app & email, deduped by event_key)
CREATE TABLE notifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id),
    event_key TEXT NOT NULL,
    channel TEXT NOT NULL CHECK (channel IN ('in_app', 'email')),
    category TEXT NOT NULL,
    is_mandatory BOOLEAN NOT NULL DEFAULT TRUE,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    read_at TIMESTAMPTZ NULL,
    sent_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, event_key, channel)
);

CREATE INDEX idx_notifications_user_created ON notifications (user_id, created_at DESC);

-- 20. Append-only audit log
CREATE TABLE audit_log (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    actor_id UUID NULL,
    actor_role TEXT NOT NULL DEFAULT 'system',
    action TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id TEXT NOT NULL DEFAULT '',
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    request_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_audit_log_actor ON audit_log (actor_id, created_at DESC);
CREATE INDEX idx_audit_log_resource ON audit_log (resource_type, resource_id, created_at DESC);

CREATE TRIGGER trg_audit_log_append_only
    BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION prevent_immutable_mutation();

-- 21. Reconciliation issues
CREATE TABLE reconciliation_issues (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    transfer_id UUID NULL REFERENCES transfers(id),
    provider TEXT NOT NULL,
    provider_reference TEXT NOT NULL,
    local_status TEXT NOT NULL,
    provider_status TEXT NOT NULL,
    issue_type TEXT NOT NULL,
    details JSONB NOT NULL DEFAULT '{}'::jsonb,
    resolved_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_reconciliation_issues_open ON reconciliation_issues (created_at DESC) WHERE resolved_at IS NULL;

-- 22. Admin pay-ins
CREATE TABLE admin_payins (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    admin_user_id UUID NOT NULL REFERENCES users(id),
    target_user_id UUID NOT NULL REFERENCES users(id),
    collection_account_id UUID NOT NULL REFERENCES collection_accounts(id),
    amount_kobo BIGINT NOT NULL CHECK (amount_kobo > 0),
    provider_reference TEXT UNIQUE NOT NULL,
    environment TEXT NOT NULL DEFAULT 'test',
    status TEXT NOT NULL DEFAULT 'submitted' CHECK (status IN ('submitted', 'confirmed', 'failed')),
    salary_receipt_id UUID NULL REFERENCES salary_receipts(id),
    split_run_id UUID NULL REFERENCES split_runs(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_admin_payins_created ON admin_payins (created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS admin_payins;
DROP TABLE IF EXISTS reconciliation_issues;
DROP TABLE IF EXISTS audit_log;
DROP TABLE IF EXISTS notifications;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS outbox;
DROP TABLE IF EXISTS webhook_events;
DROP TABLE IF EXISTS transactions;
DROP TABLE IF EXISTS transfers;
DROP TABLE IF EXISTS split_lines;
DROP TABLE IF EXISTS split_runs;
DROP TABLE IF EXISTS salary_receipts;
DROP TABLE IF EXISTS split_rules;
DROP TABLE IF EXISTS beneficiaries;
DROP TABLE IF EXISTS wallets;
DROP TABLE IF EXISTS collection_accounts;
DROP TABLE IF EXISTS ledger_entries;
DROP TABLE IF EXISTS ledger_transactions;
DROP TABLE IF EXISTS accounts;
DROP TABLE IF EXISTS kyc_verifications;
DROP TABLE IF EXISTS users;
DROP TABLE IF EXISTS limits_config;
DROP FUNCTION IF EXISTS check_ledger_transaction_balanced();
DROP FUNCTION IF EXISTS prevent_immutable_mutation();
