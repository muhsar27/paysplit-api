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
	"strings"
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
)

func TestM3_DashboardWalletMoveStatementsNotificationsAdminSchedulerAndRateLimit(t *testing.T) {
	config.LoadDotEnv("../../.env")
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres M3 tests")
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
		kid     = "m3-test-kid"
		iss     = "https://paysplit-test.supabase.co/auth/v1"
		aud     = "authenticated"
		schedSc = "super-secret-tick"
	)
	verifier := httpx.NewStaticKeyVerifier(kid, &priv.PublicKey, iss, aud)
	kycFake := &fake.VerificationFake{}
	payFake := fake.NewPaymentFake()
	kycRouter := provider.NewRegionRouter(map[string]provider.VerificationProvider{"NG": kycFake})

	store := db.NewStore(pool)
	srv := httpx.NewServer(
		config.Config{SchedulerSecret: schedSc},
		store,
		verifier,
		kycRouter,
		payFake,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		paysplit.OpenAPISpec,
	)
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
			"user_metadata": map[string]any{"email_verified": true, "first_name": "Ada", "last_name": "Lovelace"},
		})
	}

	doRaw := func(method, path, token string, extra map[string]string, body any) (*http.Response, []byte) {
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
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	doJSON := func(method, path, token string, extra map[string]string, body any) (*http.Response, map[string]any) {
		resp, raw := doRaw(method, path, token, extra, body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		return resp, m
	}

	uid := uuid.New()
	admID := uuid.New()
	tok := mint(uid, fmt.Sprintf("m3.%s@example.com", uid.String()[:8]), "customer")
	tokAdm := mint(admID, fmt.Sprintf("m3adm.%s@example.com", admID.String()[:8]), "admin")

	// Pre-KYC wallet creation + verify wallet-to-salary is BLOCKED before KYC approval
	_, wBody := doJSON("POST", "/v1/wallets", tok, nil, map[string]any{"name": "Savings", "category": "Savings", "target_amount_kobo": 50000000})
	walletID := wBody["id"].(string)
	if resp, _ := doJSON("POST", "/v1/wallets/"+walletID+"/move-to-salary", tok, map[string]string{"Idempotency-Key": "prekyc-w2s"}, map[string]int64{"amount_kobo": 1000}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 pre-KYC wallet-to-salary, got %d", resp.StatusCode)
	}

	// Complete KYC + create active rule + admin pay-in 600,000 NGN
	doJSON("PATCH", "/v1/me/profile", tok, nil, map[string]string{"country": "NG", "phone": "+2348012345678"})
	doJSON("PUT", "/v1/me/salary-date", tok, nil, map[string]int{"expected_salary_day": 25})
	doJSON("POST", "/v1/kyc/identity", tok, nil, map[string]string{"id_type": "bvn", "id_number": "22222222222"})
	doJSON("POST", "/v1/kyc/liveness", tok, nil, map[string]string{"selfie_image_base64": "dGVzdA=="})
	doJSON("POST", "/v1/split-rules", tok, nil, map[string]any{
		"name": "Savings 200k", "destination_type": "wallet", "destination_id": walletID,
		"allocation_method": "fixed", "fixed_amount_kobo": 20000000, "priority": 1, "activate": true,
	})
	piResp, _ := doJSON("POST", "/v1/admin/payins", tokAdm, map[string]string{"Idempotency-Key": "m3-pi-" + uid.String()}, map[string]any{
		"user_id": uid, "amount_kobo": 60000000,
	})
	if piResp.StatusCode != http.StatusCreated {
		t.Fatalf("admin payin expected 201, got %d", piResp.StatusCode)
	}

	// 1. Wallet-to-salary: overdraft rejected (422), valid 50,000 NGN succeeds & replays idempotently
	if resp, _ := doJSON("POST", "/v1/wallets/"+walletID+"/move-to-salary", tok, map[string]string{"Idempotency-Key": "w2s-over-" + uid.String()}, map[string]int64{"amount_kobo": 99999999}); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 overdraft wallet-to-salary, got %d", resp.StatusCode)
	}
	mResp, mBody := doJSON("POST", "/v1/wallets/"+walletID+"/move-to-salary", tok, map[string]string{"Idempotency-Key": "w2s-ok-" + uid.String()}, map[string]int64{"amount_kobo": 5000000})
	if mResp.StatusCode != http.StatusOK || int64(mBody["wallet_balance_kobo"].(float64)) != 15000000 || int64(mBody["collection_balance_kobo"].(float64)) != 45000000 {
		t.Fatalf("wallet-to-salary mismatch: status=%d body=%v", mResp.StatusCode, mBody)
	}
	// Idempotency replay
	mRep, _ := doJSON("POST", "/v1/wallets/"+walletID+"/move-to-salary", tok, map[string]string{"Idempotency-Key": "w2s-ok-" + uid.String()}, map[string]int64{"amount_kobo": 5000000})
	if mRep.StatusCode != http.StatusOK || mRep.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("expected replayed 200, got %d hdr=%q", mRep.StatusCode, mRep.Header.Get("Idempotent-Replayed"))
	}

	// 2. Dashboard reflects authoritative ledger-derived balances
	dResp, dBody := doJSON("GET", "/v1/dashboard", tok, nil, nil)
	if dResp.StatusCode != http.StatusOK ||
		int64(dBody["salary_received_kobo"].(float64)) != 60000000 ||
		int64(dBody["total_wallet_balance_kobo"].(float64)) != 15000000 ||
		int64(dBody["salary_remaining_kobo"].(float64)) != 45000000 {
		t.Fatalf("dashboard mismatch: status=%d body=%v", dResp.StatusCode, dBody)
	}

	// 3. Statements (JSON, CSV, PDF) — totals MUST reconcile against transactions!
	// Transactions: salary_received (+60M), wallet_allocation (-20M), wallet_to_salary (+5M) -> credits=65M, debits=20M, net=45M!
	sResp, sJSON := doJSON("GET", "/v1/statements?format=json", tok, nil, nil)
	if sResp.StatusCode != http.StatusOK ||
		int64(sJSON["TotalCreditsKobo"].(float64)) != 65000000 ||
		int64(sJSON["TotalDebitsKobo"].(float64)) != 20000000 ||
		int64(sJSON["NetMovementKobo"].(float64)) != 45000000 {
		t.Fatalf("statement JSON totals mismatch: status=%d body=%v", sResp.StatusCode, sJSON)
	}
	csvResp, csvBytes := doRaw("GET", "/v1/statements?format=csv", tok, nil, nil)
	if csvResp.StatusCode != http.StatusOK || !strings.Contains(string(csvBytes), "65000000") {
		t.Fatalf("statement CSV failed: status=%d", csvResp.StatusCode)
	}
	pdfResp, pdfBytes := doRaw("GET", "/v1/statements?format=pdf", tok, nil, nil)
	if pdfResp.StatusCode != http.StatusOK || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		t.Fatalf("statement PDF failed: status=%d len=%d", pdfResp.StatusCode, len(pdfBytes))
	}

	// 4. PDF Receipt
	_, txList := doJSON("GET", "/v1/transactions", tok, nil, nil)
	firstTxID := txList["data"].([]any)[0].(map[string]any)["id"].(string)
	rcptResp, rcptPDF := doRaw("GET", "/v1/transactions/"+firstTxID+"/receipt?format=pdf", tok, nil, nil)
	if rcptResp.StatusCode != http.StatusOK || !bytes.HasPrefix(rcptPDF, []byte("%PDF-")) {
		t.Fatalf("receipt PDF failed: status=%d len=%d", rcptResp.StatusCode, len(rcptPDF))
	}

	// 5. Notifications, preferences & data export
	nResp, nBody := doJSON("GET", "/v1/notifications", tok, nil, nil)
	nItems, _ := nBody["data"].([]any)
	if nResp.StatusCode != http.StatusOK || len(nItems) == 0 {
		t.Fatalf("expected in-app notifications, got status=%d count=%d", nResp.StatusCode, len(nItems))
	}
	firstNotifID := nItems[0].(map[string]any)["id"].(string)
	if resp, _ := doJSON("POST", "/v1/notifications/"+firstNotifID+"/read", tok, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("mark notification read expected 200, got %d", resp.StatusCode)
	}
	if resp, _ := doJSON("PUT", "/v1/me/notification-prefs", tok, nil, map[string]bool{"email_monthly_summary": false}); resp.StatusCode != http.StatusOK {
		t.Fatalf("update prefs expected 200, got %d", resp.StatusCode)
	}
	if resp, _ := doJSON("GET", "/v1/me/export", tok, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("export expected 200, got %d", resp.StatusCode)
	}

	// 6. Admin reads (403 for customer, 200 for admin)
	for _, p := range []string{"/v1/admin/users", "/v1/admin/users/" + uid.String(), "/v1/admin/salary-transactions", "/v1/admin/reconciliation"} {
		if resp, _ := doJSON("GET", p, tok, nil, nil); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("customer -> %s expected 403, got %d", p, resp.StatusCode)
		}
		if resp, _ := doJSON("GET", p, tokAdm, nil, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("admin -> %s expected 200, got %d", p, resp.StatusCode)
		}
	}

	// 7. Scheduler tick (401 without secret, 200 with secret)
	if resp, _ := doJSON("POST", "/internal/scheduler/tick", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("scheduler tick without secret expected 401, got %d", resp.StatusCode)
	}
	tResp, tBody := doJSON("POST", "/internal/scheduler/tick", "", map[string]string{"X-Scheduler-Secret": schedSc}, nil)
	if tResp.StatusCode != http.StatusOK || int64(tBody["ledger_global_sum"].(float64)) != 0 {
		t.Fatalf("scheduler tick mismatch: status=%d body=%v", tResp.StatusCode, tBody)
	}

	// 8. Rate limiter triggers 429 on KYC route burst (>20/min)
	hit429 := false
	for i := 0; i < 25; i++ {
		r, _ := doJSON("GET", "/v1/kyc", tok, nil, nil)
		if r.StatusCode == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected 429 rate_limited on KYC burst")
	}

	// Global zero-sum invariant
	if sum, err := ledger.VerifyGlobalZeroSum(ctx, pool); err != nil || sum != 0 {
		t.Fatalf("global ledger drift: sum=%d err=%v", sum, err)
	}
}
