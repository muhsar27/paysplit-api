# PaySplit Backend — 3–5 Minute Demo Script

Live URL: `https://paysplit-api-q6yl.onrender.com`
Interactive Docs: `https://paysplit-api-q6yl.onrender.com/docs`

Set shell variables before starting:
```bash
export BASE="https://paysplit-api-q6yl.onrender.com"
export USER_JWT="<supabase-customer-jwt>"
export ADMIN_JWT="<supabase-admin-jwt>"
export PAYSTACK_SECRET_KEY="<sk_test_...>"
```

---

## Beat 1 — Health, Docs & Sign-up / Auth Gate (0:00 – 0:45)
1. Open `https://paysplit-api-q6yl.onrender.com/` in a browser — redirects to Swagger UI (`/docs`) powered by hand-written `openapi.yaml`.
2. Show unauthenticated call returns `401 unauthorized`, and customer call to `/v1/admin/stats` returns `403 forbidden`:
   ```bash
   curl -i "$BASE/v1/me"
   curl -i "$BASE/v1/admin/stats" -H "Authorization: Bearer $USER_JWT"
   ```
3. Show authenticated `GET /v1/me` — returns `kyc_status: "not_started"` and `eligibility.blocker_reason: "kyc_required"`.
4. Show pre-KYC gating: creating a Wallet (`POST /v1/wallets`) and Draft Split Rule (`POST /v1/split-rules`) **succeeds**, while activating the rule (`POST /v1/split-rules/{id}/activate`) or provisioning a collection account (`POST /v1/collection-account`) returns **`403 kyc_required`**.

---

## Beat 2 — Nigeria KYC (Dojah Sandbox) → Collection Account Provisioning (0:45 – 1:30)
1. Set country `NG` + phone (`PATCH /v1/me/profile`), set expected salary day 31 (`PUT /v1/me/salary-date` — show month-end clamping in `Africa/Lagos`).
2. Submit BVN `22222222222` (`POST /v1/kyc/identity`) → Dojah sandbox passes identity (`id_number_masked: "******2222"`, raw BVN never stored in plaintext or logged).
3. Submit selfie (`POST /v1/kyc/liveness`) → Dojah ML liveness passes → `overall_status: "approved"` (selfie never stored).
4. Call `GET /v1/collection-account` → shows `status: "active"`, `account_number: "99..."`, `balance_kobo: 0`.

---

## Beat 3 — Full Salary Split (600,000 NGN) via Admin Pay-in (1:30 – 2:30)
1. Create destinations & activate the 4 worked-example rules:
   - Priority 1: `Savings` Wallet — fixed `200,000` NGN (`20,000,000` kobo)
   - Priority 2: `Mother` Beneficiary (Paystack Zenith `057` / `1000000001`) — fixed `100,000` NGN (`10,000,000` kobo)
   - Priority 3: `Brother` Beneficiary — fixed `50,000` NGN (`5,000,000` kobo)
   - Priority 4: `Tithe` — `10%` (`percentage_bps: 1000`)
2. Admin triggers `POST /v1/admin/payins` for `60,000,000` kobo (`Idempotency-Key: demo-600k`):
   - Exercises real HMAC-SHA512-signed `charge.success` webhook over HTTPS to `/webhooks/paystack`.
   - Show response: all 4 rules `successful` (Tithe = `60,000` NGN), remainder `190,000` NGN in collection account, overall status `successful`, real Paystack sandbox transfers settled.

---

## Beat 4 — Skipped Rule Handling (250,000 NGN) (2:30 – 3:10)
1. Admin triggers `POST /v1/admin/payins` for `25,000,000` kobo (`Idempotency-Key: demo-250k`).
2. Inspect `GET /v1/split-runs/{id}`:
   - Priority 1 `Savings` (`200k`): `successful` (`50k` left)
   - Priority 2 `Mother` (`100k`): **`skipped`** (`skip_reason: "insufficient_funds"`, `requested_kobo: 10000000`, `available_kobo: 5000000`)
   - Priority 3 `Brother` (`50k`): `successful` (`0` left)
   - Priority 4 `Tithe 10%` (`25k`): **`skipped`** (`skip_reason: "insufficient_funds"`, `requested_kobo: 2500000`, `available_kobo: 0`)
   - Overall status: **`partially_completed`**, remainder `0`.

---

## Beat 5 — Forced Failure + Hold Release, Webhook Replay & Crash Recovery (3:10 – 4:10)
1. **Webhook replay (live):** Re-POST the exact signed `charge.success` webhook from Beat 3 to `/webhooks/paystack` → returns `200 {"status":"duplicate_ignored"}` and collection account balance is unchanged.
2. **Forced failure with hold release & worker crash/verify-before-retry:** Run the real-Postgres automated proof:
   ```powershell
   go test -p 1 -count=1 -v ./internal/httpx -run TestM2_EngineWebhooksCrashRecoveryConcurrentRunNow
   ```
   Highlight:
   - `forced_transfer_failure_releases_hold`: permanent rejection releases `payout_hold -> collection` so funds are restored.
   - `worker_crash_mid_transfer_gives_one_payout_via_verify_before_retry`: timeout after provider acceptance leaves status `retrying`; recovered worker calls `VerifyTransfer` first → strictly 1 payout (`TransferCallCount == 1`).
   - `concurrent_run_now_and_auto_race_gives_one_run`: 10 concurrent callers → strictly 1 split run.

---

## Beat 6 — Dashboard, Receipt (JSON & PDF), Statement (CSV & PDF) & Zero-Drift Reconcile (4:10 – 4:50)
1. `GET /v1/dashboard` — shows ledger-derived balances, period salary, allocated total, wallets, next expected date.
2. `GET /v1/transactions/{id}/receipt` (JSON) and `?format=pdf` (downloadable PDF receipt).
3. `GET /v1/statements?format=csv` and `?format=pdf` — totals reconciled against transactions.
4. Run final reconciliation CLI showing **zero drift**:
   ```powershell
   go run ./cmd/reconcile
   ```
   Confirm `"global_ledger_sum_kobo": 0`, `"unbalanced_tx_count": 0`, `"open_reconciliation_issues": 0`, `"zero_drift": true`.
