# PaySplit Backend — Requirements Traceability Matrix

Mapped from **PRD v1.2**, **Project Scope v0.1**, and **Backend Engineer Role Brief v0.1**, prioritized using the implementation tiers in the **Agent Implementation Brief v2**:

- **Tier A (Must — M1/M2):** Core MVP; never cut (auth, profile, KYC gating, provisioning, pay-in webhook, CRUD, split engine, payouts, Run Now, history, receipt JSON, admin pay-in, OpenAPI, deploy, ledger invariants, idempotency, webhook verification, authorization).
- **Tier B (Should — M3):** Dashboard, PDFs & CSV statements, notifications (in-app + email), wallet-to-salary, scheduler tasks, reconciliation, admin reads, rate limits, Sentry.
- **Tier C (Could — Cut first if timeboxed):** Monthly summary, data export (`/v1/me/export`), notification preferences (`/v1/me/notification-prefs`), PDF visual polish.
- **Out of Scope / Client-only:** Web/Mobile UI, WCAG 2.2 AA, camera UX, international KYC provider integrations (stubbed via region router returning `unsupported_country`), and PRD §6.2 exclusions.

**Authority order:** Role Brief (minimum deliverables) < Scope (architecture & cross-cutting) < PRD (business rules) < Resolved Decisions in Brief v2 & `DECISIONS.md`.

---

## 1. PRD v1.2 Functional Requirements (FR-01 to FR-33)

| ID | Requirement | Tier | Milestone | Backend Implementation Mapping & Notes | Status |
|---|---|---|---|---|---|
| FR-01 | Register an account and verify email | **A** | M1 | Handled by Supabase Auth (signup, email verification, password reset); backend verifies JWT via JWKS and requires verified email claim. | [x] |
| FR-02 | Access dashboard & continue onboarding | **A / B** | M1 / M3 | `GET /v1/me` & `GET /v1/kyc` expose onboarding state & blockers (M1); `GET /v1/dashboard` aggregates onboarding prompts + balances (M3). | [x] |
| FR-03 | Set up profile and country | **A** | M1 | `PATCH /v1/me/profile` saves first/last name, country (`NG` supported; others routed to `unsupported_country` on KYC), and country-validated phone. | [x] |
| FR-04 | Complete regional identity verification and liveness | **A** | M1 | `POST /v1/kyc/identity`, `POST /v1/kyc/identity/code`, `POST /v1/kyc/liveness`, `POST /webhooks/dojah`. Nigeria adapter via Dojah (BVN or NIN + liveness); region router returns `unsupported_country` for non-NG. Approved only when identity AND liveness pass. | [x] |
| FR-05 | Display and maintain verification status | **A** | M1 | `GET /v1/kyc` returns normalized status (`not_started`, `in_progress`, `pending_review`, `action_required`, `approved`, `rejected`, `reverification_required`), next step, masked ID (last 4 only). | [x] |
| FR-06 | Enforce verification and financial eligibility | **A** | M1 | Single `eligibility` package checked on every restricted route (account provisioning, rule activation, split execution, external transfers, wallet-to-salary). Direct API bypass blocked & tested. | [x] |
| FR-07 | Provision a dedicated salary collection account | **A** | M1/M2 | KYC approval enqueues provisioning job via `PaymentProvider.ProvisionCollectionAccount` (Paystack DVA). `GET /v1/collection-account` returns status (`pending`, `active`, `failed`) & account details. | [x] |
| FR-08 | Set and manage expected salary date | **A** | M1 | `PUT /v1/me/salary-date` (day 1–31, clamped to month end in `Africa/Lagos`). Display & upcoming-split reminders only; never triggers split execution. | [x] |
| FR-09 | Create and manage Wallets | **A** | M1 | `POST/GET/PATCH/DELETE /v1/wallets`. Categories (`Savings`, `Emergency`, `Rent`, `Bills`, `Education`, `Travel`, `Investment`, `Other`), optional positive target amount (informational only), soft delete rejected if balance > 0 or pending items exist. | [x] |
| FR-10 | View Wallet details and activity | **A** | M1 | `GET /v1/wallets/{id}` returns ledger-derived balance, total allocated, total moved to salary, target progress, linked split rule, recent activity. | [x] |
| FR-11 | Move money from a Wallet back to salary account | **B** | M3 | `POST /v1/wallets/{id}/move-to-salary` with `Idempotency-Key`. KYC-gated internal ledger move (`wallet -> collection`), `fee_kobo` default 0, rejects amount > available balance. | [x] |
| FR-12 | Add and manage Beneficiaries | **A** | M1 | `POST /v1/beneficiaries/lookup` (Paystack ResolveAccount), `POST/GET/PATCH/DELETE /v1/beneficiaries` (Paystack CreateRecipient on create/bank-change). Categories (`Family`, `Personal`, `Rent`, `Utilities`, `Education`, `Bills`, `Other`), account number masked, soft delete preserves history. | [x] |
| FR-13 | View Beneficiary details | **A** | M1 | `GET /v1/beneficiaries/{id}` returns masked account details, account name, narration, linked split rule, recent transfer history. | [x] |
| FR-14 | Create a split rule | **A** | M1 | `POST /v1/split-rules`. Exactly one destination (Wallet or Beneficiary), unique active/non-deleted rule per destination, fixed kobo or basis-point percentage, priority 1–10. Created as `draft` (or activated if eligible). | [x] |
| FR-15 | Configure allocation and priority | **A** | M1/M2 | Priority 1 (highest) to 10 (lowest); deterministic sort `(priority, created_at, id)`. Percentage uses basis points of original confirmed salary receipt with floor rounding (`floor(receipt * bps / 10000)`). | [x] |
| FR-16 | Review and activate a split rule | **A** | M1 | `POST /v1/split-rules/{id}/activate` enforces KYC eligibility; invalid/incomplete rules blocked; drafts never execute. | [x] |
| FR-17 | View and manage split rules | **A** | M1 | `GET/PATCH/DELETE /v1/split-rules`, `POST /v1/split-rules/{id}/pause`, `POST /v1/split-rules/{id}/resume`. Soft delete preserves historical `split_lines` snapshots. | [x] |
| FR-18 | Execute automatic and manual splits | **A** | M2 | Confirmed salary credit enqueues `auto_split(receipt)` in same DB tx. `POST /v1/split-runs/preview` (read-only) & `POST /v1/split-runs` (Run Now with `Idempotency-Key`, oldest unsplit receipt first). `UNIQUE(salary_receipt_id)` prevents double split. | [x] |
| FR-19 | Handle insufficient funds and remaining salary | **A** | M2 | Pure `split.Allocate` function: per-rule skip (`insufficient_funds`, recording `requested` & `available`), no partial fills, continues evaluating subsequent rules, remainder stays in collection account. Overall status: `successful`, `partially_completed`, `failed`, `pending`. Worked examples (600k & 250k with 25k tithe) & property tests (`allocated + remainder == receipt`). | [x] |
| FR-20 | View split execution history and details | **A** | M2 | `GET /v1/split-runs`, `GET /v1/split-runs/{id}` with snapshotted rule/destination names, priority, requested, available, allocated amounts, status, skip reason. | [x] |
| FR-21 | View the dashboard | **B** | M3 | `GET /v1/dashboard`: collection account details & balance, period salary received, total allocated, total wallet balance, remainder, next expected salary/split date (marked expected), wallets, recent splits & transactions, onboarding prompts, Run Now availability. | [x] |
| FR-22 | View transaction history | **A** | M2 | `GET /v1/transactions` (user-facing projection): cursor pagination, filters (type, status, wallet/beneficiary, date range), search (reference/description). | [x] |
| FR-23 | View transaction details, receipts & statements | **A / B / C** | M2 / M3 | `GET /v1/transactions/{id}` & `GET /v1/transactions/{id}/receipt` JSON (**A**, M2); receipt PDF & `GET /v1/statements` CSV/PDF with totals tested against transactions (**B**, M3); PDF visual polish (**C**). | [x] |
| FR-24 | Manage notifications & preferences | **B / C** | M3 | In-app (`GET /v1/notifications`) & Mailtrap email deduped by event key for verification result, salary received, split result, skipped rule, transfer failed/retrying, receipt, upcoming split (**B**). Preferences endpoint `/v1/me/notification-prefs` separating optional vs mandatory & monthly summary (**C**). | [x] |
| FR-25 | Manage profile, salary account & settings | **A / C** | M1 / M3 | `GET /v1/me`, `PATCH /v1/me/profile`, `PUT /v1/me/salary-date`, `GET /v1/collection-account` (**A**); `GET /v1/me/export` user data export (**C**). | [x] |
| FR-26 | Protect user data and enforce access controls | **A / B** | M1 / M3 | JWT JWKS verification (sig, iss, aud, exp), server-controlled role claim, `WHERE user_id = $1` on every query (404 on cross-user), encrypted/hashed+last4 PII, masked account numbers, no secrets/IDs in logs, append-only `audit_log`, CORS allowlist, request IDs (**A**); rate limits on KYC & auth-adjacent routes (**B**). | [x] |
| FR-27 | Maintain an accurate double-entry ledger | **A** | M1 | Integer kobo only (`int64`/`BIGINT`), no balance column, balances computed via `SUM` of immutable `ledger_entries`, row-locked debit account in single DB tx, deferred Postgres balance trigger (`SUM == 0`), reversals instead of edits. | [x] |
| FR-28 | Prevent duplicate execution & handle transfer failures safely | **A / B** | M2 / M3 | Transactional `outbox` (`FOR UPDATE SKIP LOCKED`), pre-stored idempotent transfer reference reused across retries, backoff + `retrying` status, `VerifyTransfer` before retry on timeout, hold release on final failure, raw-body webhook HMAC verification + event dedupe + monotonic state transitions (**A**); reconciliation job & `reconciliation_issues` (**B**). | [x] |
| FR-29 | Authenticate and manage admin access | **A** | M1 | Admin routes under `/v1/admin/*` require server-controlled `admin` role claim (customers get 403). Admin auth & password reset via Supabase Auth; admin actions written to `audit_log`. | [x] |
| FR-30 | View platform users and user details | **B** | M3 | `GET /v1/admin/stats` (total/verified/unverified users, total confirmed salary), `GET /v1/admin/users` (search + eligibility flag), `GET /v1/admin/users/{id}` (profile, KYC, salary account, wallets, beneficiaries, rules, splits). | [x] |
| FR-31 | View salary transactions & destination config | **B** | M3 | `GET /v1/admin/salary-transactions` (filter/search by user, date, status) + destination/rule details masked in admin user detail. | [x] |
| FR-32 | Initiate and review salary pay-ins | **A** | M2 | `POST /v1/admin/payins` (`Idempotency-Key`, verified users with active collection account only). Exercises real provider webhook flow (or signed HTTP POST to public webhook if Paystack test mode cannot credit DVA — see `SPIKES.md`). Records admin, amount, provider ref, env in `admin_payins`. | [x] |
| FR-33 | Manage admin profile and settings | **A** | M1 | Admins manage first/last name & phone via `/v1/me/profile` and password via Supabase Auth; changes audited in `audit_log`. | [x] |

---

## 2. Project Scope v0.1 Coverage

| Scope Section / Item | Tier | Milestone | Mapping & Notes | Status |
|---|---|---|---|---|
| §3 Regional KYC + One Interface (`VerificationProvider` + region router) | **A** | M1 | `VerificationProvider` (`StartKYC`, `GetStatus`, `HandleWebhook`) + Nigeria Dojah adapter + region router returning `unsupported_country` for non-NG. | [x] |
| §4 Auth, KYC, Income Source, Wallets/Beneficiaries, Split Rules, Auto & Manual Execution, Ledger & History | **A** | M1/M2 | Covered by FR-01 through FR-23 and FR-27/FR-28. | [x] |
| §4 Dashboard, Notifications & Email, Settings | **B / C** | M3 | Covered by FR-21, FR-24, FR-25. | [x] |
| §5 Hard Parts: Allocation engine, integer minor units, double-entry ledger, scheduling, idempotency & retries, security | **A** | M1/M2 | Tested against real Postgres (worked examples, property tests, concurrent debits, worker crash/resume, verify-before-retry, webhook replay, auth/ownership). | [x] |
| §5 Hard Parts: Reconciliation | **B** | M3 | `POST /internal/scheduler/tick` reconciliation + `reconcile` CLI command + `GET /v1/admin/reconciliation`. | [x] |
| §6 Cross-cutting: Audit log, Observability (`slog`, `/healthz`), Localization/currency (NGN kobo, `Africa/Lagos`), Tests & OpenAPI docs | **A** | M1/M2 | Built into M1 foundation and expanded through M3. | [x] |
| §6 Cross-cutting: Notifications, Transactional email, Receipts & statements (CSV/PDF), Sentry error tracking, Rate limiting | **B** | M3 | Delivered in M3 (email verified in M0 spike). | [x] |
| §6 Cross-cutting: User data export | **C** | M3 | `GET /v1/me/export` (cut first if timeboxed). | [x] |
| §6 Cross-cutting: All UI states, WCAG 2.2 AA | **Out of Scope** | — | Frontend/Mobile role scope; backend provides clear structured error codes and status fields to power UI states. | N/A |
| §8–§9 Free tools only, real sandboxes (not mocked), no real money, `TOOLS.md` writeup | **A** | M0–M3 | All integrations tested live in sandbox in M0 (`SPIKES.md`); choices justified in `TOOLS.md`. | [x] |
| Appendix B Provider-agnostic architecture (`VerificationProvider`, `PaymentProvider`, region router, normalized models, vendor-independent core) | **A** | M1/M2 | Core packages (`ledger`, `split`, `eligibility`, `worker`) never import `provider/*` adapters; fakes exist for failure-injection tests. | [x] |

---

## 3. Backend Engineer Role Brief v0.1 Deliverables & Expectations

| Role Brief Item | Tier | Milestone | Verification / Artifact | Status |
|---|---|---|---|---|
| Auth (sign up, sign in, sessions, password reset) + authorization on every protected endpoint | **A** | M0/M1 | Supabase Auth verified in M0; JWT JWKS + ownership + admin RBAC middleware tested in M1. | [x] |
| KYC integrated via Nigeria provider (Dojah); disbursement gated until verified; tiered limits in config table | **A** | M0/M1 | Dojah sandbox verified in M0; KYC flow + eligibility gate + limits config table in M1. | [x] |
| Dedicated virtual collection account via payment sandbox (Paystack); pay-in triggers split (never debits user's external bank) | **A** | M0/M2 | Paystack DVA + credit flow verified in M0; provisioning & pay-in webhook in M1/M2. | [x] |
| CRUD for wallets, beneficiaries, and split rules (fixed & percentage) | **A** | M1 | Full REST endpoints + OpenAPI spec + Postgres tests. | [x] |
| Automatic split on confirmed salary + manual Run Now; sandbox transfers to beneficiaries + internal move to savings | **A** | M2 | Outbox worker + Paystack transfer adapter + `RunSplit` + Run Now. | [x] |
| Transaction history, ledger-derived balances, receipts & statements | **A / B** | M2/M3 | History + receipt JSON (M2); PDF receipts + CSV/PDF statements (M3). | [x] |
| Qualities: accurate money (zero drift), auditable double-entry ledger, idempotent retry-safe transfers, no double-runs, secure API, notifications & emails, clean self-serve OpenAPI | **A / B** | M1–M3 | Full real-Postgres test suite + `reconcile` command + spec-coverage route test. | [x] |
| Deliverable: Code repository with clear `README.md` (setup, architecture, limitations, sandbox pay-in flow) | **A** | M3 | `README.md` in repo root. | [x] |
| Deliverable: Working live deployment URL on free host (Render) | **A** | M0–M3 | Hello-world + DB live in M0; updated at M1, M2, M3. | [x] |
| Deliverable: Hand-written `openapi.yaml` served at `/docs` + Postman collection + `curl` examples | **A** | M1–M3 | Spec-first `openapi.yaml` in M1 (route-coverage test enforced); Postman + curl in M3. | [x] |
| Deliverable: 3–5 minute demo script (sign-up, KYC, admin pay-in, split, skipped rule, forced failure + reversal, webhook replay, receipt) | **A** | M3 | `DEMO.md` / demo script in repo. | [x] |
| Deliverable: Required tool-choice writeup (`TOOLS.md`) + `DECISIONS.md` + `SPIKES.md` + `REQUIREMENTS.md` | **A** | M0–M3 | Maintained continuously from M0 through M3. | [x] |
