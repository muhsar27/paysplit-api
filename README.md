# PaySplit API

Automated salary-splitting backend API and double-entry ledger engine built in Go, backed by PostgreSQL (Supabase), Supabase Auth (ES256 JWKS), Dojah KYC sandbox, Paystack test mode, and Mailtrap SMTP.

- **Live Deployment:** https://paysplit-api-q6yl.onrender.com
- **Interactive API Docs (Swagger UI):** https://paysplit-api-q6yl.onrender.com/docs
- **OpenAPI 3.1 Contract:** https://paysplit-api-q6yl.onrender.com/openapi.yaml (source: [openapi.yaml](openapi.yaml))
- **Postman Collection:** [postman_collection.json](postman_collection.json)
- **3–5 Minute Demo Script:** [DEMO.md](DEMO.md)
- **Tool-Choice Writeup:** [TOOLS.md](TOOLS.md)
- **Architectural Decisions:** [DECISIONS.md](DECISIONS.md)
- **Sandbox Spike Findings:** [SPIKES.md](SPIKES.md)
- **Requirements Traceability:** [REQUIREMENTS.md](REQUIREMENTS.md)

---

## Architecture

Minimal, flat Go layout with strict provider isolation — core packages (`ledger`, `split`, `eligibility`, `worker`, `notify`, `reports`, `audit`, `httpx`) **never** import concrete provider adapters (`provider/paystack`, `provider/dojah`).

```text
cmd/
  api/main.go               HTTP API server + outbox worker + in-process scheduler
  reconcile/main.go         Standalone ledger & transfer reconciliation CLI
migrations/
  00001_initial_schema.sql  Goose-formatted schema + balance/immutability triggers
internal/
  config/                   Env loader, origin normalization, AES-GCM key setup
  db/                       pgx/v5 pool, goose-compatible runner, typed SQL store
  ledger/                   Double-entry ledger (int64 kobo, row locks, reversals)
  split/                    Pure overflow-safe integer Allocate() function
  eligibility/              Single backend KYC & limit enforcement gate
  audit/                    Append-only audit_log writer
  pii/                      SHA-256 hashing, last-4 masking, AES-256-GCM helpers
  notify/                   Mailer interface, Mailtrap SMTP (paced), in-app dedupe
  reports/                  fpdf PDF receipts/statements & RFC 4180 CSV statements
  worker/                   Transactional outbox (FOR UPDATE SKIP LOCKED), RunSplit, scheduler, reconciliation
  httpx/                    chi router, ES256 JWKS auth, RBAC, rate limits, handlers
  provider/
    ports.go                VerificationProvider, PaymentProvider, RegionRouter
    dojah/                  Nigeria BVN/NIN + ML liveness adapter
    paystack/               Paystack test-mode adapter + HMAC-SHA512 webhooks
    fake/                   Controllable fakes for failure/timeout-injection tests
```

### Core Financial Invariants
1. **Integer minor units only (`int64` / `BIGINT` kobo)** — zero floating-point money anywhere.
2. **No mutable balance column** — every balance is derived via `SUM(ledger_entries.amount_kobo)`.
3. **Database-enforced double-entry balance & immutability** — a `DEFERRABLE INITIALLY DEFERRED` Postgres trigger rejects any transaction whose entries do not sum to `0`; triggers block `UPDATE`/`DELETE` on `ledger_entries`, `ledger_transactions`, and `audit_log`.
4. **Concurrency-safe debits** — `ledger.PostTransaction` locks every debited account row (`FOR UPDATE`) in deterministic UUID order, checks `SUM`, and inserts entries atomically in one transaction.
5. **At-most-one split per receipt** — `UNIQUE(salary_receipt_id)` on `split_runs` + row lock on `salary_receipts` serialize auto vs. manual and concurrent `Run Now` requests.
6. **At-most-once beneficiary payout** — transfers pre-store their idempotent `provider_reference`, increment `attempts` before calling the provider, and always call `VerifyTransfer` before any retry after a timeout or worker crash. Uncertain outcomes remain `retrying` (never displayed as success or failure).

---

## How Sandbox Pay-in & Virtual Accounts Work

Paystack restricts Dedicated Virtual Account (DVA / Dedicated NUBAN) endpoints to registered live businesses (`HTTP 403 feature_unavailable` on starter test accounts — proven in [SPIKES.md](SPIKES.md)).

1. **Collection Account Provisioning:** On KYC approval, `Paystack.ProvisionCollectionAccount` creates a real Paystack customer (`POST /customer` → `CUS_...`) and calls `POST /dedicated_account`. When Paystack test mode returns `403 feature_unavailable`, the adapter falls back to a deterministic PaySplit sandbox NUBAN (`99XXXXXXXX`) linked to the real Paystack `customer_code` and explicitly tagged `provisioning_mode: "sandbox_simulated"`.
2. **Admin Sandbox Pay-in (`POST /v1/admin/payins`):** Exercises the **real webhook ingestion pipeline** over HTTP. The server validates that the target user has `kyc_status = approved` and an `active` collection account, records the pay-in in `admin_payins`, constructs a Paystack-format `charge.success` (`channel: "dedicated_nuban"`) payload, signs the raw body with `HMAC-SHA512(PAYSTACK_SECRET_KEY)`, and HTTP POSTs it to `PUBLIC_BASE_URL/webhooks/paystack`.
3. **Outbound Transfers:** Beneficiary lookup (`POST /v1/beneficiaries/lookup`), recipient creation (`POST /transferrecipient`), payout execution (`POST /transfer`), and verification (`GET /transfer/verify/:reference`) run directly against Paystack's live test API.

### Known Sandbox Limitations
- **Paystack live bank resolve quota:** Test mode enforces 3 live-bank resolves/day (`HTTP 429`); use test bank code `001` (`0001234567`) for `/v1/beneficiaries/lookup` and Zenith `057` (`1000000001`) for `/v1/beneficiaries` recipient creation.
- **Paystack Transfer OTP:** Disable **"Confirm transfers before sending"** in Paystack Dashboard (`Settings -> Preferences` in Test Mode) so automated sandbox transfers settle without manual OTP prompts.
- **Dojah sandbox `/kyc/nin/verify` truncation:** Avoided by using Dojah's clean 2-step endpoints (`GET /api/v1/kyc/{bvn|nin}` + `POST /api/v1/ml/liveness/`).
- **Mailtrap free tier rate limit:** Enforces 1 email/second (`HTTP 429`); `MailtrapSMTPMailer` paces outbound sends at `1.1s` intervals behind the async outbox worker.

---

## Local Setup & Commands

### Prerequisites
- Go 1.25+
- Local PostgreSQL 16+ (or a dedicated disposable cloud Postgres database) for tests — **never point `TEST_DATABASE_URL` at your app database**

### Configure Environment
```powershell
Copy-Item .env.example .env
# Populate local .env with TEST/SANDBOX credentials only (never commit .env)
```

### Run API Server Locally
```powershell
go run ./cmd/api
# Server applies migrations automatically and listens on :8080
```

### Run Full Real-Postgres Test Suite
```powershell
go test -p 1 -count=1 -v ./...
```

### Run Reconciliation CLI (Zero-Drift Verification)
```powershell
# Reconcile app database against Paystack + verify all ledger invariants
go run ./cmd/reconcile

# Reconcile local test database (ledger invariants only)
go run ./cmd/reconcile --test-db --skip-provider
```

---

## Quick `curl` Examples

```bash
BASE="https://paysplit-api-q6yl.onrender.com"

# 1. Health check
curl -s "$BASE/healthz"

# 2. Current user profile & eligibility (requires Supabase Auth ES256 JWT)
curl -s "$BASE/v1/me" -H "Authorization: Bearer $USER_JWT"

# 3. Profile setup & Nigeria KYC (Dojah sandbox BVN 22222222222 + liveness)
curl -s -X PATCH "$BASE/v1/me/profile" \
  -H "Authorization: Bearer $USER_JWT" -H "Content-Type: application/json" \
  -d '{"first_name":"Ada","last_name":"Okafor","country":"NG","phone":"+2348012345678"}'

curl -s -X POST "$BASE/v1/kyc/identity" \
  -H "Authorization: Bearer $USER_JWT" -H "Content-Type: application/json" \
  -d '{"id_type":"bvn","id_number":"22222222222"}'

curl -s -X POST "$BASE/v1/kyc/liveness" \
  -H "Authorization: Bearer $USER_JWT" -H "Content-Type: application/json" \
  -d '{"selfie_image_base64":"<base64-jpeg>"}'

# 4. Check provisioned salary collection account
curl -s "$BASE/v1/collection-account" -H "Authorization: Bearer $USER_JWT"

# 5. Admin sandbox salary pay-in (600,000 NGN = 60,000,000 kobo)
curl -s -X POST "$BASE/v1/admin/payins" \
  -H "Authorization: Bearer $ADMIN_JWT" \
  -H "Idempotency-Key: demo-payin-600k" \
  -H "Content-Type: application/json" \
  -d '{"user_id":"<USER_UUID>","amount_kobo":60000000}'

# 6. Preview & manual Run Now
curl -s -X POST "$BASE/v1/split-runs/preview" -H "Authorization: Bearer $USER_JWT"
curl -s -X POST "$BASE/v1/split-runs" \
  -H "Authorization: Bearer $USER_JWT" -H "Idempotency-Key: demo-run-now-1"

# 7. Dashboard, PDF receipt & CSV/PDF statement
curl -s "$BASE/v1/dashboard" -H "Authorization: Bearer $USER_JWT"
curl -s "$BASE/v1/transactions/<TX_ID>/receipt?format=pdf" -H "Authorization: Bearer $USER_JWT" -o receipt.pdf
curl -s "$BASE/v1/statements?format=csv" -H "Authorization: Bearer $USER_JWT" -o statement.csv
```
