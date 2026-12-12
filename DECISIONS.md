# Architectural & Product Decisions

Logged continuously per Working Rule 0.4.

## D-001: Stack Selection (Go, Supabase, Mailtrap, Render)
- **Decision:** Use Go (`chi`, `pgx` + `sqlc`, `goose`), **Supabase** for both Auth (JWT verification via JWKS) and Postgres (single project, skipping Neon for app DB), **Dojah** for KYC, **Paystack** (test mode) for payments, **Mailtrap** behind a `Mailer` interface for email, `fpdf` for PDFs, `slog` + Sentry for observability, and **Render** free tier for hosting (connected via GitHub repo `muhsar27/paysplit-api` with env vars set in Render dashboard).
- **Why:** Simplifies infrastructure to one Supabase project for both Auth and Postgres while satisfying all stack requirements in the brief and keeping secrets off the repo.

## D-002: Test Database Strategy Without Docker
- **Decision:** Run integration/concurrency tests against a dedicated disposable PostgreSQL database (`TEST_DATABASE_URL`) — either local PostgreSQL 16 on Windows or a separate free Neon database dedicated solely to tests. Never point tests at the app database.
- **Why:** Docker is not installed on this workstation; local PostgreSQL 16 (or an isolated Neon DB) provides real Postgres semantics for concurrency, `FOR UPDATE SKIP LOCKED`, and deferred ledger balance triggers without risking app data.

## D-003: Worked Example 2 Percentage Calculation (`25,000` vs `60,000`)
- **Decision:** For Salary `250,000` with Rule 4 (`Tithe 10%`), the rule's requested amount is `25,000` (`floor(250,000 * 1000 / 10000)`), not `60,000` as printed in Section 1's summary table.
- **Why:** Confirmed with the project owner to align with Section 2 ("Percent of the original receipt, floor rounding") and Section 7 (`floor(receipt * bps / 10000)`). Rule 4 is still skipped because available funds are `0`, yielding `remainder = 0` and status `Partially Completed`.

## D-004: Secrets Hygiene
- **Decision:** Store local sandbox credentials strictly in a gitignored `.env` (using `.env.example` as template); use Paystack test keys (`sk_test_...`) only; keep Supabase `service_role` key server-side only; configure Render environment variables in the Render dashboard rather than handing over a Render API key.
- **Why:** Prevents accidental secret leakage into git history or chat logs and enforces least privilege.

## D-005: Author `openapi.yaml` Spec-First
- **Decision:** Author `openapi.yaml` (OpenAPI 3.1) from scratch in M1 aligned with the Role Brief, PRD v1.2, and Implementation Brief §12 route map, enforced by a route-coverage test.
- **Why:** No external reference OpenAPI link exists; user confirmed we should author the contract directly.

## D-006: Paystack DVA Starter-Account Fallback & Admin Pay-in Flow
- **Decision:** `ProvisionCollectionAccount` calls Paystack `POST /customer` followed by `POST /dedicated_account`; when Paystack returns `403 feature_unavailable` in test mode, fall back to a deterministic PaySplit sandbox virtual account linked to the real Paystack `customer_code` (`provisioning_mode = 'sandbox_simulated'`). `POST /v1/admin/payins` sends a Paystack-format `charge.success` (`channel: "dedicated_nuban"`) event signed with `HMAC-SHA512(PAYSTACK_SECRET_KEY)` over HTTP to our public `/webhooks/paystack` endpoint.
- **Why:** Proved in M0 spike that Paystack starter test accounts return `403 feature_unavailable` on all DVA endpoints. This matches Brief §8 ("post a correctly signed provider-format event to your own public webhook over HTTP, and say so in the README") while exercising the real Paystack customer API and real webhook verification/dedupe/ledger pipeline.

## D-007: Paystack `duplicate_transfer_reference` Handling
- **Decision:** When `POST /transfer` returns HTTP 400 with `code == "duplicate_transfer_reference"`, the Paystack adapter does NOT mark the transfer failed; it calls `VerifyTransfer(reference)` to reconcile the authoritative provider status.
- **Why:** Proved in M0 spike that Paystack enforces idempotency by returning HTTP 400 `duplicate_transfer_reference` on re-submission of an existing reference.

## D-008: Dojah 2-Step Verification (`GET /kyc/{bvn|nin}` + `POST /ml/liveness/`)
- **Decision:** Implement Nigeria KYC as two clean synchronous Dojah calls: Step 1 (`POST /v1/kyc/identity`) calls `GET /api/v1/kyc/bvn` or `GET /api/v1/kyc/nin`; Step 2 (`POST /v1/kyc/liveness`) calls `POST /api/v1/ml/liveness/`. Do NOT use `POST /api/v1/kyc/nin/verify`.
- **Why:** Proved in M0 spike that Dojah sandbox's `POST /api/v1/kyc/nin/verify` truncates its 284 KB response mid-base64 producing malformed JSON, whereas `GET /kyc/bvn`, `GET /kyc/nin`, and `POST /ml/liveness/` all return clean, valid JSON HTTP 200 responses and map cleanly to the two-step API routes.

## D-009: Supabase Origin Normalization & ES256 JWKS Verification
- **Decision:** Normalize `SUPABASE_URL` to scheme+host origin before appending `/auth/v1/...`; verify ES256 JWTs using cached JWKS from `/auth/v1/.well-known/jwks.json`; enforce `iss`, `aud`, `exp`, `user_metadata.email_verified == true`, and read admin role exclusively from server-controlled `app_metadata.app_role`.
- **Why:** Proved in M0 spike that Supabase signs tokens with ES256 (EC P-256) and publishes public keys on `/.well-known/jwks.json`, and that trailing paths like `/rest/v1/` break Auth URL construction.

## D-010: Mailtrap Rate-Limit Protection
- **Decision:** Deliver emails via Mailtrap SMTP behind the `Mailer` interface with per-second pacing and exponential retry backoff in the `notify` worker.
- **Why:** Proved in M0 spike that Mailtrap free testing tier returns HTTP 429 (`Too many emails per second`) on rapid back-to-back sends.

## D-011: Milestone Branching Workflow
- **Decision:** Keep M0 commit `7f936c2` on `main` as baseline; develop every subsequent milestone on dedicated branches (`feat/m1-foundation`, `feat/m2-engine`, `feat/m3-completion`) and merge via PR rather than pushing directly to `main`.
- **Why:** Keeps `main` reviewable and ensures clean milestone-by-milestone code review.

## D-012: Typed `pgx/v5` Store Alongside `sqlc.yaml`
- **Decision:** Keep `sqlc.yaml` and `sql/queries/m1.sql` in sync with `migrations/` while implementing `internal/db/store.go` as explicit, strongly-typed `pgx/v5` SQL queries (zero ORM).
- **Why:** Prebuilt `sqlc` Windows binaries fail with `0xC0000135` (missing MinGW runtime DLLs) on this workstation and compiling `sqlc` from source exceeds the host's ~900 MB free virtual commit memory. Explicit typed `pgx/v5` queries preserve zero-ORM SQL clarity and compile cleanly on both Windows and Render.

## D-013: Embedded Goose-Compatible Migration Runner
- **Decision:** Keep all SQL migrations in standard `goose` format (`-- +goose Up` / `-- +goose Down`) tracked in `goose_db_version`, executed directly via `pgx/v5` in `internal/db/migrate.go` rather than importing `pressly/goose/v3` as a Go library.
- **Why:** Importing `goose/v3` forces `go mod tidy` to pull `modernc.org/sqlite` (~250 MB) and other unused drivers, which exhausted the workstation's remaining disk space (0.48 GB free). Running the same goose SQL files via `pgx/v5` keeps `go.mod` to 4 minimal dependencies while remaining 100% compatible with the `goose` CLI.




