package httpx_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	paysplit "github.com/muhsar27/paysplit-api"
	"github.com/muhsar27/paysplit-api/internal/config"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/httpx"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/provider"
	"github.com/muhsar27/paysplit-api/internal/provider/fake"
	"github.com/muhsar27/paysplit-api/internal/worker"
)

func TestM2_EngineWebhooksCrashRecoveryConcurrentRunNow(t *testing.T) {
	config.LoadDotEnv("../../.env")
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres M2 tests")
	}

	ctx := context.Background()
	if err := db.RunMigrations(ctx, dsn); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	pool, err := db.NewPool(ctx, dsn)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	defer pool.Close()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const (
		kid = "m2-test-kid"
		iss = "https://paysplit-test.supabase.co/auth/v1"
		aud = "authenticated"
	)
	verifier := httpx.NewStaticKeyVerifier(kid, &priv.PublicKey, iss, aud)
	kycFake := &fake.VerificationFake{}
	payFake := fake.NewPaymentFake()
	kycRouter := provider.NewRegionRouter(map[string]provider.VerificationProvider{"NG": kycFake})

	store := db.NewStore(pool)
	srv := httpx.NewServer(
		config.Config{},
		store,
		verifier,
		kycRouter,
		payFake,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		paysplit.OpenAPISpec,
	)
	srv.Worker.BaseBackoff = 10 * time.Millisecond
	ts := httptest.NewServer(srv.Router())
	defer ts.Close()

	mint := func(uid uuid.UUID, email, role string) string {
		appMeta := map[string]any{"provider": "email"}
		if role != "" {
			appMeta["app_role"] = role
		}
		return signES256(t, priv, kid, map[string]any{
			"sub":           uid.String(),
			"iss":           iss,
			"aud":           aud,
			"exp":           time.Now().Add(time.Hour).Unix(),
			"email":         email,
			"app_metadata":  appMeta,
			"user_metadata": map[string]any{"email_verified": true, "first_name": "Split", "last_name": "Tester"},
		})
	}

	doReq := func(method, path, token string, extraHeaders map[string]string, body any) (*http.Response, map[string]any) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+path, r)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		return resp, parsed
	}

	// Helper: onboard + KYC-approve a user with active collection account.
	setupVerifiedUser := func() (uuid.UUID, string, string) {
		uid := uuid.New()
		tok := mint(uid, fmt.Sprintf("m2.%s@example.com", uid.String()[:8]), "customer")
		doReq("PATCH", "/v1/me/profile", tok, nil, map[string]string{"country": "NG", "phone": "+2348012345678"})
		doReq("POST", "/v1/kyc/identity", tok, nil, map[string]string{"id_type": "bvn", "id_number": "22222222222"})
		doReq("POST", "/v1/kyc/liveness", tok, nil, map[string]string{"selfie_image_base64": "dGVzdA=="})
		_, ca := doReq("GET", "/v1/collection-account", tok, nil, nil)
		acctNum, _ := ca["account_number"].(string)
		if acctNum == "" {
			t.Fatalf("expected active collection account, got %v", ca)
		}
		return uid, tok, acctNum
	}

	adminID := uuid.New()
	tokAdmin := mint(adminID, fmt.Sprintf("adm.%s@example.com", adminID.String()[:8]), "admin")

	// =========================================================================
	// 1. END-TO-END WORKED EXAMPLES (600k & 250k) + WEBHOOK REPLAY IDEMPOTENCY
	// =========================================================================
	t.Run("worked_examples_and_webhook_replay", func(t *testing.T) {
		uid, tok, acctNum := setupVerifiedUser()

		// Create destinations: 1 Savings wallet, 3 Beneficiaries (Mother, Brother, Tithe)
		_, w1 := doReq("POST", "/v1/wallets", tok, nil, map[string]any{"name": "Savings", "category": "Savings"})
		_, b1 := doReq("POST", "/v1/beneficiaries", tok, nil, map[string]any{"name": "Mother", "category": "Family", "bank_name": "Zenith", "bank_code": "057", "account_number": "1000000001"})
		_, b2 := doReq("POST", "/v1/beneficiaries", tok, nil, map[string]any{"name": "Brother", "category": "Family", "bank_name": "Zenith", "bank_code": "057", "account_number": "1000000002"})
		_, b3 := doReq("POST", "/v1/beneficiaries", tok, nil, map[string]any{"name": "Church", "category": "Other", "bank_name": "Zenith", "bank_code": "057", "account_number": "1000000003"})

		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{"name": "Savings", "destination_type": "wallet", "destination_id": w1["id"], "allocation_method": "fixed", "fixed_amount_kobo": 20000000, "priority": 1, "activate": true})
		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{"name": "Mother", "destination_type": "beneficiary", "destination_id": b1["id"], "allocation_method": "fixed", "fixed_amount_kobo": 10000000, "priority": 2, "activate": true})
		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{"name": "Brother", "destination_type": "beneficiary", "destination_id": b2["id"], "allocation_method": "fixed", "fixed_amount_kobo": 5000000, "priority": 3, "activate": true})
		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{"name": "Tithe", "destination_type": "beneficiary", "destination_id": b3["id"], "allocation_method": "percentage", "percentage_bps": 1000, "priority": 4, "activate": true})

		// Worked Example 1: Admin Pay-in 600,000 NGN (60,000,000 kobo)
		resp, pi1 := doReq("POST", "/v1/admin/payins", tokAdmin, map[string]string{"Idempotency-Key": "pi-600k-" + uid.String()}, map[string]any{
			"user_id": uid, "amount_kobo": 60000000,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("admin payin 600k expected 201, got %d (%v)", resp.StatusCode, pi1)
		}
		run1, _ := pi1["split_run"].(map[string]any)
		if run1 == nil || run1["status"] != "successful" || int64(run1["remainder_kobo"].(float64)) != 19000000 {
			t.Fatalf("example 1 mismatch: %v", run1)
		}

		// Replay exact same Paystack webhook 3 times -> balances & runs must NOT change!
		provRef := pi1["provider_reference"].(string)
		for i := 0; i < 3; i++ {
			wResp, wBody := doReq("POST", "/webhooks/paystack", "", map[string]string{"X-Fake-Signature": "valid"}, provider.PaymentWebhookEvent{
				EventKey: "charge.success:" + provRef, EventType: "salary_credit",
				ProviderReference: provRef, AccountNumber: acctNum, AmountKobo: 60000000, Currency: "NGN", Environment: "test",
			})
			if wResp.StatusCode != http.StatusOK || wBody["status"] != "duplicate_ignored" {
				t.Fatalf("webhook replay #%d expected duplicate_ignored, got %d %v", i, wResp.StatusCode, wBody)
			}
		}

		_, caAfter := doReq("GET", "/v1/collection-account", tok, nil, nil)
		if int64(caAfter["balance_kobo"].(float64)) != 19000000 {
			t.Fatalf("expected collection remainder 19,000,000 after replay, got %v", caAfter["balance_kobo"])
		}

		// Worked Example 2: Admin Pay-in 250,000 NGN (25,000,000 kobo) -> Partially Completed, remainder 0
		resp, pi2 := doReq("POST", "/v1/admin/payins", tokAdmin, map[string]string{"Idempotency-Key": "pi-250k-" + uid.String()}, map[string]any{
			"user_id": uid, "amount_kobo": 25000000,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("admin payin 250k expected 201, got %d (%v)", resp.StatusCode, pi2)
		}
		run2, _ := pi2["split_run"].(map[string]any)
		if run2 == nil || run2["status"] != "partially_completed" || int64(run2["remainder_kobo"].(float64)) != 0 {
			t.Fatalf("example 2 mismatch: %v", run2)
		}

		// History & JSON Receipt check
		tResp, tBody := doReq("GET", "/v1/transactions?limit=3", tok, nil, nil)
		if tResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/transactions expected 200, got %d", tResp.StatusCode)
		}
		items := tBody["data"].([]any)
		if len(items) != 3 || tBody["next_cursor"].(string) == "" {
			t.Fatalf("expected 3 items with cursor, got len=%d cursor=%v", len(items), tBody["next_cursor"])
		}
		firstTxID := items[0].(map[string]any)["id"].(string)
		rResp, rBody := doReq("GET", "/v1/transactions/"+firstTxID+"/receipt", tok, nil, nil)
		if rResp.StatusCode != http.StatusOK || rBody["transaction_id"] != firstTxID {
			t.Fatalf("GET receipt expected 200, got %d (%v)", rResp.StatusCode, rBody)
		}
	})

	// =========================================================================
	// 2. WORKER CRASH MID-TRANSFER & VERIFY-BEFORE-RETRY (STRICTLY ONE PAYOUT)
	// =========================================================================
	t.Run("worker_crash_mid_transfer_gives_one_payout_via_verify_before_retry", func(t *testing.T) {
		uid, tok, acctNum := setupVerifiedUser()
		_, b1 := doReq("POST", "/v1/beneficiaries", tok, nil, map[string]any{"name": "Mom", "category": "Family", "bank_name": "Zenith", "bank_code": "057", "account_number": "1000000010"})
		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{"name": "Mom 50k", "destination_type": "beneficiary", "destination_id": b1["id"], "allocation_method": "fixed", "fixed_amount_kobo": 5000000, "priority": 1, "activate": true})

		// Clear any pending outbox jobs from previous test runs so we step deterministically.
		_, _ = pool.Exec(ctx, `UPDATE outbox SET status = 'done' WHERE status IN ('pending', 'processing')`)

		// Reset fake counters & inject timeout AFTER provider accepts transfer!
		payFake.TransferCallCount = 0
		payFake.VerifyCallCount = 0
		payFake.TimeoutOnTransfer = true
		defer func() { payFake.TimeoutOnTransfer = false }()

		// Confirm salary credit directly so we control worker stepping deterministically.
		ref := "crash_sal_" + uuid.NewString()
		rec, created, err := srv.Engine.ConfirmSalaryCredit(ctx, provider.PaymentWebhookEvent{
			EventKey: "charge.success:" + ref, EventType: "salary_credit",
			ProviderReference: ref, AccountNumber: acctNum, AmountKobo: 10000000, Currency: "NGN", Environment: "test",
		}, []byte(`{}`), "test-crash")
		if err != nil || !created {
			t.Fatalf("confirm salary credit: err=%v created=%v", err, created)
		}

		// Worker 1 processes auto_split, notification email jobs, and the first execute_transfer attempt (which times out!).
		w1 := worker.NewWorker("worker-1", srv.Engine, srv.ProvisionForWorker, nil)
		w1.BaseBackoff = 1 * time.Millisecond
		for step := 0; step < 10 && payFake.TransferCallCount == 0; step++ {
			if _, err := w1.ClaimAndProcessOne(ctx); err != nil {
				t.Fatalf("worker-1 step %d: %v", step, err)
			}
		}
		if payFake.TransferCallCount != 1 {
			t.Fatalf("expected TransferCallCount=1, got %d", payFake.TransferCallCount)
		}

		// Verify status is 'retrying' (never shown as success or failure on timeout!)
		var trID uuid.UUID
		var trStatus string
		var trRef string
		err = pool.QueryRow(ctx, `SELECT id, status, provider_reference FROM transfers WHERE user_id = $1`, uid).Scan(&trID, &trStatus, &trRef)
		if err != nil || trStatus != "retrying" {
			t.Fatalf("expected transfer status='retrying' after timeout, got %q (err=%v)", trStatus, err)
		}

		// Simulate worker crash leaving THIS transfer's job stuck in 'processing' for 10 minutes
		_, _ = pool.Exec(ctx, `UPDATE outbox SET status = 'processing', locked_at = now() - interval '10 minutes' WHERE dedupe_key = $1`, "transfer:"+trID.String())

		// Drain any pending email notifications before recovering the crashed transfer job
		_, _ = pool.Exec(ctx, `UPDATE outbox SET status = 'done' WHERE job_type = 'send_email' AND status = 'pending'`)

		// Worker 2 recovers stale lock and processes job -> MUST call VerifyTransfer BEFORE retry!
		payFake.TimeoutOnTransfer = false
		w2 := worker.NewWorker("worker-2", srv.Engine, srv.ProvisionForWorker, nil)
		recovered, err := w2.RecoverStaleJobs(ctx, 2*time.Minute)
		if err != nil || recovered < 1 {
			t.Fatalf("expected >=1 recovered stale job, got %d (err=%v)", recovered, err)
		}
		if _, err := w2.ClaimAndProcessOne(ctx); err != nil {
			t.Fatalf("worker-2 resume: %v", err)
		}

		if payFake.TransferCallCount != 1 {
			t.Fatalf("DOUBLE PAYOUT BUG: Transfer called %d times, expected strictly 1", payFake.TransferCallCount)
		}
		if payFake.VerifyCallCount < 1 {
			t.Fatalf("expected VerifyTransfer to be called before retry, got %d", payFake.VerifyCallCount)
		}

		err = pool.QueryRow(ctx, `SELECT status FROM transfers WHERE provider_reference = $1`, trRef).Scan(&trStatus)
		if err != nil || trStatus != "success" {
			t.Fatalf("expected transfer status='success' after verify, got %q (err=%v)", trStatus, err)
		}

		// Out-of-order stale transfer.failed webhook must NEVER regress 'success'!
		staleResp, _ := doReq("POST", "/webhooks/paystack", "", map[string]string{"X-Fake-Signature": "valid"}, provider.PaymentWebhookEvent{
			EventKey: "transfer.failed:stale:" + trRef, EventType: "transfer_failed",
			ProviderReference: trRef, FailureReason: "stale failure",
		})
		if staleResp.StatusCode != http.StatusOK {
			t.Fatalf("stale webhook expected 200, got %d", staleResp.StatusCode)
		}
		_ = pool.QueryRow(ctx, `SELECT status FROM transfers WHERE provider_reference = $1`, trRef).Scan(&trStatus)
		if trStatus != "success" {
			t.Fatalf("out-of-order webhook regressed final status to %q", trStatus)
		}
		_ = rec
	})

	// =========================================================================
	// 3. FORCED TRANSFER FAILURE RELEASES PAYOUT HOLD BACK TO COLLECTION
	// =========================================================================
	t.Run("forced_transfer_failure_releases_hold", func(t *testing.T) {
		uid, tok, _ := setupVerifiedUser()
		_, b1 := doReq("POST", "/v1/beneficiaries", tok, nil, map[string]any{"name": "FailRecip", "category": "Family", "bank_name": "Zenith", "bank_code": "057", "account_number": "1000000099"})
		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{"name": "FailRule", "destination_type": "beneficiary", "destination_id": b1["id"], "allocation_method": "fixed", "fixed_amount_kobo": 3000000, "priority": 1, "activate": true})

		payFake.RejectTransfer = true
		defer func() { payFake.RejectTransfer = false }()

		resp, pi := doReq("POST", "/v1/admin/payins", tokAdmin, map[string]string{"Idempotency-Key": "pi-fail-" + uid.String()}, map[string]any{
			"user_id": uid, "amount_kobo": 10000000,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected 201, got %d (%v)", resp.StatusCode, pi)
		}
		// Since the only transfer failed, hold must be released so full 100,000 NGN remains in collection account!
		_, ca := doReq("GET", "/v1/collection-account", tok, nil, nil)
		if int64(ca["balance_kobo"].(float64)) != 10000000 {
			t.Fatalf("expected full 10,000,000 kobo restored to collection after failure, got %v", ca["balance_kobo"])
		}
	})

	// =========================================================================
	// 4. CONCURRENT RUN NOW + AUTO VS MANUAL RACE -> STRICTLY ONE SPLIT RUN
	// =========================================================================
	t.Run("concurrent_run_now_and_auto_race_gives_one_run", func(t *testing.T) {
		uid, tok, acctNum := setupVerifiedUser()
		_, w1 := doReq("POST", "/v1/wallets", tok, nil, map[string]any{"name": "Emergency", "category": "Emergency"})

		// Confirm salary receipt while user has NO active rules -> stays unsplit!
		ref := "race_sal_" + uuid.NewString()
		rec, _, err := srv.Engine.ConfirmSalaryCredit(ctx, provider.PaymentWebhookEvent{
			EventKey: "charge.success:" + ref, EventType: "salary_credit",
			ProviderReference: ref, AccountNumber: acctNum, AmountKobo: 15000000, Currency: "NGN", Environment: "test",
		}, []byte(`{}`), "test-race")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = srv.Worker.DrainPending(ctx, 10) // marks unsplit_no_rules

		// Now activate a rule and verify Preview does NOT move money!
		doReq("POST", "/v1/split-rules", tok, nil, map[string]any{
			"name": "Emerg 50k", "destination_type": "wallet", "destination_id": w1["id"],
			"allocation_method": "fixed", "fixed_amount_kobo": 5000000, "priority": 1, "activate": true,
		})
		pResp, pBody := doReq("POST", "/v1/split-runs/preview", tok, nil, nil)
		if pResp.StatusCode != http.StatusOK || int64(pBody["remainder_kobo"].(float64)) != 10000000 {
			t.Fatalf("preview mismatch: status=%d body=%v", pResp.StatusCode, pBody)
		}
		// Collection balance must still be untouched 15,000,000!
		_, caBefore := doReq("GET", "/v1/collection-account", tok, nil, nil)
		if int64(caBefore["balance_kobo"].(float64)) != 15000000 {
			t.Fatalf("preview mutated balance: %v", caBefore["balance_kobo"])
		}

		// Launch 8 concurrent manual Run Now calls + 2 auto_split engine calls racing on the SAME receipt!
		var created201 atomic.Int32
		var conflict409 atomic.Int32
		var winningKey string
		var keyMu sync.Mutex
		start := make(chan struct{})
		var wg sync.WaitGroup

		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				k := fmt.Sprintf("race-key-%s-%d", uid.String()[:8], idx)
				resp, _ := doReq("POST", "/v1/split-runs", tok, map[string]string{"Idempotency-Key": k}, map[string]any{"salary_receipt_id": rec.ID})
				if resp.StatusCode == http.StatusCreated {
					created201.Add(1)
					keyMu.Lock()
					winningKey = k
					keyMu.Unlock()
				} else if resp.StatusCode == http.StatusConflict {
					conflict409.Add(1)
				}
			}(i)
		}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, _ = srv.Engine.ExecuteSplitForReceipt(ctx, rec.ID, "auto", "race-auto")
			}()
		}
		close(start)
		wg.Wait()

		var runCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM split_runs WHERE salary_receipt_id = $1`, rec.ID).Scan(&runCount); err != nil {
			t.Fatal(err)
		}
		if runCount != 1 {
			t.Fatalf("RACE CONDITION BUG: expected strictly 1 split_run for receipt %s, got %d", rec.ID, runCount)
		}
		if created201.Load() > 1 {
			t.Fatalf("expected at most 1 HTTP 201, got %d", created201.Load())
		}

		// Replaying winning Idempotency-Key returns cached 201 with Idempotent-Replayed: true
		if winningKey != "" {
			rep, _ := doReq("POST", "/v1/split-runs", tok, map[string]string{"Idempotency-Key": winningKey}, map[string]any{"salary_receipt_id": rec.ID})
			if rep.StatusCode != http.StatusCreated || rep.Header.Get("Idempotent-Replayed") != "true" {
				t.Fatalf("expected replayed 201, got %d hdr=%q", rep.StatusCode, rep.Header.Get("Idempotent-Replayed"))
			}
		}
	})

	// Global zero-sum invariant across EVERY transaction created in the test database!
	globalSum, err := ledger.VerifyGlobalZeroSum(ctx, pool)
	if err != nil || globalSum != 0 {
		t.Fatalf("GLOBAL LEDGER DRIFT: sum=%d err=%v", globalSum, err)
	}
}
