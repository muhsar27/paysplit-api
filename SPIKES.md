# M0 Sandbox Spikes Log

Executed on **2026-12-12** against real sandbox/test environments. All secrets were loaded from a local gitignored `.env` and are redacted here. Every finding below is backed by real HTTP/SQL responses.

---

## 1. Database Connectivity & Pooler Behavior (Supabase Postgres + Local Test Postgres)

### App Database (`DATABASE_URL` — Supabase Session Pooler)
- **Target:** `aws-0-eu-central-1.pooler.supabase.com:5432/postgres` (IPv4-compatible session pooler — works on Render free tier).
- **Engine:** `PostgreSQL 17.12 on aarch64-unknown-linux-gnu`
- **Verified:**
  - `pgxpool` default prepared-statement mode (`SELECT $1::int + 1` x3): **PASS**
  - `pgx.QueryExecModeSimpleProtocol`: **PASS**
  - Explicit DB transaction (`Begin` / `SELECT 1` / `Rollback`): **PASS**

### Test Database (`TEST_DATABASE_URL` — Local Windows PostgreSQL)
- **Target:** `localhost:5432/paysplit_test`
- **Engine:** `PostgreSQL 19.0 on x86_64-windows`
- **Verified:**
  - `pgxpool` default prepared-statement mode (3x parameterized queries): **PASS**
  - Explicit DB transaction: **PASS**
- **Impact:** Dedicated disposable local Postgres DB is ready for M1–M3 integration, concurrency (`FOR UPDATE SKIP LOCKED`), and deferred ledger-balance trigger tests without touching the app database.

---

## 2. Paystack (Test Mode, `sk_test_...`)

Base URL: `https://api.paystack.co`

### 2.1 Banks & Account Lookup (`ResolveAccount`)
- `GET /bank?country=nigeria` -> **HTTP 200** (returned full Nigerian bank catalog including Zenith `057`, GTBank `058`, Access `044`, Wema `035`).
- `GET /bank/resolve?account_number=0001234567&bank_code=001` -> **HTTP 200**
  ```json
  {"status":true,"message":"Account number resolved","data":{"account_number":"0001234567","account_name":"TEST ACCOUNT 0001234567","bank_id":24}}
  ```
- `GET /bank/resolve?account_number=0001234567&bank_code=058` -> **HTTP 422** (`code: "invalid_bank_code"`).
- **CRITICAL QUOTA FINDING:** After 3 live-bank resolve attempts (`057`, `058`, `044`), Paystack returned **HTTP 429**:
  ```json
  {"status":false,"message":"Test mode daily limit of 3 live bank resolves exceeded. Use test bank codes 001 or upgrade to live mode.","type":"api_error","code":"unknown"}
  ```
- **Design implication:** In test mode, `001` (`0001234567`) resolves without hitting the 3/day live-bank quota; surface `429` clearly as a retryable upstream rate-limit error (`provider_rate_limited`) and document test bank `001` in README / Postman / demo script.

### 2.2 Customer Creation
- `POST /customer` with `.test` email domain -> **HTTP 400** (Paystack rejects `.test` TLD).
- `POST /customer` with `paysplit.spike.<ts>@example.com` -> **HTTP 200** (`customer_code: "CUS_d1ah2h1rjl2l2e1"`, `domain: "test"`).

### 2.3 Dedicated Virtual Accounts (DVA) & Credit Simulation — **DEVIATION #1**
- `GET /dedicated_account/available_providers` -> **HTTP 403**
- `POST /dedicated_account` (`customer: CUS_...`, `preferred_bank: "test-bank"`) -> **HTTP 403**
- `POST /dedicated_account/assign` -> **HTTP 403**
  ```json
  {"status":false,"message":"Dedicated NUBAN is not available for your business","meta":{"nextStep":"You can send us an email at support@paystack.com to make a request for the service"},"type":"api_error","code":"feature_unavailable"}
  ```
- **Root cause:** Paystack restricts Dedicated NUBAN provisioning to registered businesses approved by Paystack Support; free/starter test accounts cannot call DVA endpoints.
- **Confirmed fallback (per Brief §8):**
  1. `ProvisionCollectionAccount` still creates a real Paystack customer (`POST /customer` -> `CUS_...`), then calls `POST /dedicated_account`.
  2. When Paystack returns `403 feature_unavailable` in test mode (`sk_test_...`), the adapter falls back to generating a deterministic PaySplit sandbox virtual NUBAN (`99XXXXXXXX`, bank `"PaySplit Test Bank"`, provider ref `dva_sim_<customer_code>`) linked to the real Paystack `customer_code`, tagged `environment = 'test'` / `provisioning_mode = 'sandbox_simulated'`.
  3. Because Paystack test mode cannot credit a DVA directly, `POST /v1/admin/payins` will construct a Paystack-format `charge.success` (`channel: "dedicated_nuban"`) webhook event, sign the raw body with `HMAC-SHA512(PAYSTACK_SECRET_KEY)`, and HTTP POST it to our own public `/webhooks/paystack` endpoint (documented transparently in `README.md` per Brief §8).

### 2.4 Transfer Recipient, Test Balance Top-up, Transfer, Idempotency & Verify — **ACTION REQUIRED #1**
- **Recipient creation:**
  - `POST /transferrecipient` with `bank_code: "001"` -> **HTTP 400** (`Cannot resolve account`, `invalid_bank_code`) — note: `001` works for `/bank/resolve` ONLY, NOT `/transferrecipient`!
  - `POST /transferrecipient` with `account_number: "1000000001"`, `bank_code: "057"` (Zenith Bank) -> **HTTP 201**:
    `recipient_code: "RCP_7z3fqo021h050we"`, `account_name: "QA TEST"`, `bank_name: "Zenith Bank"`.
- **Test balance funding:**
  - Initial `GET /balance` -> `NGN 0`. `POST /transfer` returned **HTTP 400** (`code: "insufficient_balance"`).
  - Funded test balance via `POST /charge` (`amount: 50000000` kobo = NGN 500,000, `bank: {code: "057", account_number: "0000000000"}`, `birthday: "1995-12-23"`) + 2x `POST /charge/submit_otp` (`otp: "123456"`) -> **HTTP 200** `status: "success"`.
  - Subsequent `GET /balance` -> **HTTP 200** `[{"currency":"NGN","balance":50000000}]`.
- **Transfer initiation & OTP blocker:**
  - `POST /transfer` (`reference: "c6e66874-d4b2-455b-b7c1-56fb7ace3bc8"`, `amount: 500000`, `recipient: "RCP_7z3fqo021h050we"`) -> **HTTP 200**:
    ```json
    {"status":true,"message":"Transfer requires OTP to continue","data":{"status":"otp","transfer_code":"TRF_ovqe3ljlexflwxy2","reference":"c6e66874-d4b2-455b-b7c1-56fb7ace3bc8","amount":500000}}
    ```
  - `POST /transfer/finalize_transfer` with `otp: "123456"` -> **HTTP 400** (`"OTP could not be verified"`).
  - **ACTION REQUIRED before M2:** Disable **"Confirm transfers before sending"** in Paystack Dashboard (`Settings -> Preferences` in Test Mode) so server-initiated sandbox transfers transition directly out of `otp` into `pending`/`success`.
- **Idempotency proof (Duplicate Transfer with same `reference`):**
  - Second `POST /transfer` with identical `reference` (`c6e66874-d4b2-455b-b7c1-56fb7ace3bc8`) -> **HTTP 400**:
    ```json
    {"status":false,"message":"Please provide a unique reference. Reference already exists on a transfer","type":"validation_error","code":"duplicate_transfer_reference"}
    ```
  - **Design implication:** Our Paystack adapter MUST treat `code == "duplicate_transfer_reference"` as "already accepted by provider" and immediately invoke `VerifyTransfer(reference)` rather than marking the transfer failed!
- **Transfer verification:**
  - `GET /transfer/verify/c6e66874-d4b2-455b-b7c1-56fb7ace3bc8` -> **HTTP 200** (returns `status`, `transfer_code`, `amount`, `fee_charged: 0`, `recipient` details).
  - Unknown reference -> **HTTP 404** (`code: "not_found"`).
- **Webhook signature:**
  - Paystack signs raw JSON bodies with `HMAC-SHA512(PAYSTACK_SECRET_KEY)` into the `X-Paystack-Signature` hex header (128 hex chars). Verified via constant-time `hmac.Equal`.

---

## 3. Dojah KYC Sandbox (`https://sandbox.dojah.io`)

Auth headers: `AppId: <DOJAH_APP_ID>`, `Authorization: <DOJAH_SECRET_KEY>`.

- `GET /api/v1/balance` -> **HTTP 200** (`{"entity":{"wallet_balance":"0.00"}}`).
- **BVN Lookup:**
  - `GET /api/v1/kyc/bvn?bvn=22222222222` -> **HTTP 200** (returns `first_name`/`last_name`/`date_of_birth`/`phone_number` verification statuses).
  - `GET /api/v1/kyc/bvn/full?bvn=22222222222` -> **HTTP 200** (`first_name: "John"`, `date_of_birth: "2000-05-01"`).
  - Negative test `GET /api/v1/kyc/bvn/full?bvn=000` -> **HTTP 404** (`{"error":"Invalid BVN"}`).
- **NIN Lookup:**
  - `GET /api/v1/kyc/nin?nin=70123456789` -> **HTTP 200** (`first_name: "John"`, `last_name: "Musa"`).
  - `GET /api/v1/kyc/nin/advance?nin=70123456789` -> **HTTP 200** (`first_name: "JOHN"`, `last_name: "ANON"`, `phone_number: "08012345678"`).
- **Liveness Check:**
  - `POST /api/v1/ml/liveness/` (with base64 JPEG `image`) -> **HTTP 200** (clean, small JSON):
    - `entity.face.face_detected: true`
    - `entity.face.multiface_detected: false`
    - `entity.face.confidence: 99.9999`
    - `entity.liveness.liveness_check: true`
    - `entity.liveness.liveness_probability: 98`
- **Combined Selfie Verify Endpoints (Sandbox Bug Found):**
  - `POST /api/v1/kyc/bvn/verify` -> **HTTP 200** (`entity.selfie_verification.match: true`, `confidence_value: 99.81`).
  - `POST /api/v1/kyc/nin/verify` -> **HTTP 200**, **HOWEVER** Dojah sandbox truncates the 284 KB response body mid-base64 `image`, producing malformed JSON!
- **Design implication:** Use the clean 2-step flow matching Brief §10 & §12:
  1. `POST /v1/kyc/identity`: calls Dojah `GET /api/v1/kyc/bvn?bvn=...` (or `/bvn/full`) or `GET /api/v1/kyc/nin?nin=...` (never log raw BVN/NIN; store hash + last 4 only).
  2. `POST /v1/kyc/liveness`: calls Dojah `POST /api/v1/ml/liveness/` (never store selfie image; approve KYC only when both identity and liveness pass).
  3. `POST /webhooks/dojah`: supported for async status updates with signature verification + deduplication.

---

## 4. Supabase Auth (JWKS, Claims, Email Verification & Password Reset)

- **URL normalization finding:** `.env` had `SUPABASE_URL=https://tjxjrlgzojrzcqaybpxs.supabase.co/rest/v1/`. Appending `/auth/v1/...` directly hit PostgREST (`404 PGRST125`). Backend config MUST strip any path and normalize `SUPABASE_URL` to origin (`https://<ref>.supabase.co`).
- **JWKS endpoint:**
  - `GET https://tjxjrlgzojrzcqaybpxs.supabase.co/auth/v1/.well-known/jwks.json` -> **HTTP 200** (no API key required).
  - Key published: **`alg: "ES256"`, `kty: "EC"`, `crv: "P-256"`, `kid: "b0f33b8a-036c-4034-bbc7-64e72a498162"`**.
- **Token issuance & cryptographic verification:**
  - Created verified test user via `POST /auth/v1/admin/users` (using `sb_secret_...` key) with server-controlled `app_metadata: {"app_role": "admin"}`.
  - Signed in via `POST /auth/v1/token?grant_type=password` -> **HTTP 200**.
  - Verified ES256 signature against fetched JWKS public key: **PASS**.
  - Verified JWT claims:
    - `iss`: `"https://tjxjrlgzojrzcqaybpxs.supabase.co/auth/v1"`
    - `aud`: `"authenticated"`
    - `sub`: user UUID
    - `exp`: `iat + 3600`
    - `app_metadata.app_role`: `"admin"` (server-controlled; users cannot self-edit `app_metadata`)
    - `user_metadata.email_verified`: `true`
- **Unverified email enforcement:**
  - Created unverified user (`email_confirm: false`) and attempted sign-in -> blocked by Supabase with **HTTP 400** `{"error_code":"email_not_confirmed","msg":"Email not confirmed"}`.
  - Backend JWT middleware will additionally assert `email_verified == true` as defense in depth.
- **Password reset:**
  - `POST /auth/v1/recover` with `@example.com` -> **HTTP 400** (`email_address_invalid`; Supabase blocks reserved example domains).
  - `POST /auth/v1/recover` with valid domain (`paysplit.spike.<ts>@gmail.com`) -> **HTTP 200** `{}`.
  - `POST /auth/v1/admin/generate_link` (`type: "recovery"`) -> **HTTP 200** (returned full recovery link).
  - Spike test users were deleted via `DELETE /auth/v1/admin/users/{id}` (**HTTP 200**).

---

## 5. Email (Mailtrap Sandbox)

- **SMTP (`sandbox.smtp.mailtrap.io:2525` with `smtp.PlainAuth`):**
  - Sent real test email (`no-reply@paysplit.test` -> `developer@paysplit.test`): **PASS (`SMTP Send OK`)**.
- **HTTP Testing API (`https://sandbox.api.mailtrap.io/api/send/<inbox_id>`):**
  - Fired immediately (<1s) after SMTP send -> **HTTP 429**: `{"success":false,"errors":["Too many emails per second. Please upgrade your plan"]}`.
- **Design implication:** Implement `Mailer` interface backed by Mailtrap SMTP (primary) or HTTP API, and ensure the `notify` outbox worker throttles/retries on rate-limit errors with exponential backoff so bursts (e.g., split completed + multiple disbursement receipts) never drop emails.

---

## 6. Hello-World Deploy with DB (Local + Render)

- Built minimal M0 server ([cmd/api/main.go](file:///c:/Users/USER/Desktop/paysplit-api/cmd/api/main.go)) + [Dockerfile](file:///c:/Users/USER/Desktop/paysplit-api/Dockerfile) exposing only `GET /healthz` running `SELECT 1` against `DATABASE_URL` (zero feature code).
- **Local verification against Supabase Postgres (`DATABASE_URL`):**
  ```
  LOCAL /healthz HTTP 200: {"db":"ok","service":"paysplit-api","stage":"m0-hello-world","status":"ok"}
  ```
- **Render live deploy:** Pending Render dashboard connection to `muhsar27/paysplit-api` (Docker runtime, `DATABASE_URL` env var set in Render dashboard, health check path `/healthz`). Once connected, we will verify `GET https://<service>.onrender.com/healthz` -> HTTP 200 before starting M1.
