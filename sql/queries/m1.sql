-- name: UpsertUserFromAuth :one
INSERT INTO users (id, email, email_verified, first_name, last_name, role)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (id) DO UPDATE SET
    email = EXCLUDED.email,
    email_verified = EXCLUDED.email_verified,
    role = EXCLUDED.role,
    updated_at = now()
RETURNING *;

-- name: GetUserByID :one
SELECT * FROM users WHERE id = $1;

-- name: UpdateUserProfile :one
UPDATE users
SET first_name = COALESCE(NULLIF($2::text, ''), first_name),
    last_name  = COALESCE(NULLIF($3::text, ''), last_name),
    country    = $4,
    phone      = $5,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: UpdateUserSalaryDay :one
UPDATE users
SET expected_salary_day = $2,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: UpdateUserKYCStatus :one
UPDATE users
SET kyc_status = $2,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: GetLimitsByTier :one
SELECT * FROM limits_config WHERE kyc_tier = $1;

-- name: GetLatestKYCByUser :one
SELECT * FROM kyc_verifications
WHERE user_id = $1
ORDER BY created_at DESC
LIMIT 1;

-- name: CreateKYCVerification :one
INSERT INTO kyc_verifications (
    user_id, country, provider, id_type, id_number_hash, id_number_last4,
    id_number_encrypted, identity_status, liveness_status, overall_status,
    provider_ref, next_step, rejection_reason
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10,
    $11, $12, $13
)
RETURNING *;

-- name: UpdateKYCVerification :one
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
RETURNING *;

-- name: GetCollectionAccountByUser :one
SELECT * FROM collection_accounts WHERE user_id = $1;

-- name: CreateCollectionAccount :one
INSERT INTO collection_accounts (
    user_id, ledger_account_id, provider, status
) VALUES ($1, $2, $3, 'pending')
ON CONFLICT (user_id) DO UPDATE SET updated_at = now()
RETURNING *;

-- name: UpdateCollectionAccountProvisioned :one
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
RETURNING *;

-- name: UpdateCollectionAccountFailed :one
UPDATE collection_accounts
SET status        = 'failed',
    failure_reason = $2,
    updated_at    = now()
WHERE user_id = $1
RETURNING *;

-- name: CreateWallet :one
INSERT INTO wallets (user_id, ledger_account_id, name, category, target_amount_kobo, description)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: ListWalletsByUser :many
SELECT w.*,
       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id), 0)::bigint AS balance_kobo,
       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo > 0), 0)::bigint AS total_allocated_kobo,
       COALESCE((SELECT SUM(-le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo < 0), 0)::bigint AS total_moved_to_salary_kobo
FROM wallets w
WHERE w.user_id = $1 AND w.deleted_at IS NULL
ORDER BY w.created_at ASC;

-- name: GetWalletByIDForUser :one
SELECT w.*,
       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id), 0)::bigint AS balance_kobo,
       COALESCE((SELECT SUM(le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo > 0), 0)::bigint AS total_allocated_kobo,
       COALESCE((SELECT SUM(-le.amount_kobo) FROM ledger_entries le WHERE le.account_id = w.ledger_account_id AND le.amount_kobo < 0), 0)::bigint AS total_moved_to_salary_kobo
FROM wallets w
WHERE w.id = $1 AND w.user_id = $2 AND w.deleted_at IS NULL;

-- name: UpdateWallet :one
UPDATE wallets
SET name               = COALESCE(NULLIF($3::text, ''), name),
    category           = COALESCE(NULLIF($4::text, ''), category),
    target_amount_kobo = CASE WHEN $5::boolean THEN NULL ELSE COALESCE($6, target_amount_kobo) END,
    description        = COALESCE($7, description),
    updated_at         = now()
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteWallet :execrows
UPDATE wallets
SET deleted_at = now(), updated_at = now()
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL;

-- name: CountPendingItemsForWallet :one
SELECT COUNT(*)::bigint
FROM transactions
WHERE wallet_id = $1 AND user_id = $2 AND status IN ('pending', 'retrying');

-- name: CreateBeneficiary :one
INSERT INTO beneficiaries (
    user_id, name, category, bank_name, bank_code,
    account_number_hash, account_number_last4, account_number_encrypted,
    account_name, narration, provider, provider_recipient_code
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8,
    $9, $10, $11, $12
)
RETURNING *;

-- name: ListBeneficiariesByUser :many
SELECT * FROM beneficiaries
WHERE user_id = $1 AND deleted_at IS NULL
ORDER BY created_at ASC;

-- name: GetBeneficiaryByIDForUser :one
SELECT * FROM beneficiaries
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL;

-- name: UpdateBeneficiary :one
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
RETURNING *;

-- name: SoftDeleteBeneficiary :execrows
UPDATE beneficiaries
SET deleted_at = now(), updated_at = now()
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL;

-- name: CreateSplitRule :one
INSERT INTO split_rules (
    user_id, name, destination_type, wallet_id, beneficiary_id,
    allocation_method, fixed_amount_kobo, percentage_bps, priority, status
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10
)
RETURNING *;

-- name: ListSplitRulesByUser :many
SELECT sr.*,
       COALESCE(w.name, b.name, '')::text AS destination_name
FROM split_rules sr
LEFT JOIN wallets w ON sr.wallet_id = w.id
LEFT JOIN beneficiaries b ON sr.beneficiary_id = b.id
WHERE sr.user_id = $1
  AND sr.deleted_at IS NULL
  AND ($2::text = '' OR sr.status = $2::text)
ORDER BY sr.priority ASC, sr.created_at ASC, sr.id ASC;

-- name: GetSplitRuleByIDForUser :one
SELECT sr.*,
       COALESCE(w.name, b.name, '')::text AS destination_name
FROM split_rules sr
LEFT JOIN wallets w ON sr.wallet_id = w.id
LEFT JOIN beneficiaries b ON sr.beneficiary_id = b.id
WHERE sr.id = $1 AND sr.user_id = $2 AND sr.deleted_at IS NULL;

-- name: GetSplitRuleByWalletForUser :one
SELECT sr.*,
       COALESCE(w.name, '')::text AS destination_name
FROM split_rules sr
LEFT JOIN wallets w ON sr.wallet_id = w.id
WHERE sr.wallet_id = $1 AND sr.user_id = $2 AND sr.deleted_at IS NULL;

-- name: GetSplitRuleByBeneficiaryForUser :one
SELECT sr.*,
       COALESCE(b.name, '')::text AS destination_name
FROM split_rules sr
LEFT JOIN beneficiaries b ON sr.beneficiary_id = b.id
WHERE sr.beneficiary_id = $1 AND sr.user_id = $2 AND sr.deleted_at IS NULL;

-- name: UpdateSplitRule :one
UPDATE split_rules
SET name              = $3,
    allocation_method = $4,
    fixed_amount_kobo = $5,
    percentage_bps    = $6,
    priority          = $7,
    updated_at        = now()
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: UpdateSplitRuleStatus :one
UPDATE split_rules
SET status     = $3,
    updated_at = now()
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteSplitRule :execrows
UPDATE split_rules
SET deleted_at = now(), updated_at = now()
WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL;

-- name: InsertAuditLog :exec
INSERT INTO audit_log (actor_id, actor_role, action, resource_type, resource_id, metadata, request_id)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: EnqueueOutboxJob :one
INSERT INTO outbox (job_type, dedupe_key, payload)
VALUES ($1, $2, $3)
ON CONFLICT (dedupe_key) DO UPDATE SET updated_at = now()
RETURNING *;

-- name: GetAdminStats :one
SELECT
    COUNT(*)::bigint AS total_users,
    COUNT(*) FILTER (WHERE kyc_status = 'approved')::bigint AS verified_users,
    COUNT(*) FILTER (WHERE kyc_status <> 'approved')::bigint AS unverified_users,
    COALESCE((SELECT SUM(amount_kobo) FROM salary_receipts), 0)::bigint AS total_confirmed_salary_kobo
FROM users;
