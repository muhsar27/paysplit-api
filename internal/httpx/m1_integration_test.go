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

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	paysplit "github.com/muhsar27/paysplit-api"
	"github.com/muhsar27/paysplit-api/internal/config"
	"github.com/muhsar27/paysplit-api/internal/db"
	"github.com/muhsar27/paysplit-api/internal/httpx"
	"github.com/muhsar27/paysplit-api/internal/ledger"
	"github.com/muhsar27/paysplit-api/internal/provider"
	"github.com/muhsar27/paysplit-api/internal/provider/fake"
	"gopkg.in/yaml.v3"
)

func TestOpenAPIRouteCoverage(t *testing.T) {
	var spec struct {
		Tags []struct {
			Name string `yaml:"name"`
		} `yaml:"tags"`
		Paths map[string]map[string]struct {
			Tags []string `yaml:"tags"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(paysplit.OpenAPISpec, &spec); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	definedTags := make(map[string]bool, len(spec.Tags))
	for _, tg := range spec.Tags {
		definedTags[tg.Name] = true
	}

	srv := httpx.NewServer(config.Config{}, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), paysplit.OpenAPISpec)
	router := srv.Router()

	var missing []string
	var untagged []string
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodOptions || method == http.MethodHead {
			return nil
		}
		pathMethods, ok := spec.Paths[route]
		if !ok {
			missing = append(missing, fmt.Sprintf("%s %s (path missing)", method, route))
			return nil
		}
		op, ok := pathMethods[strings.ToLower(method)]
		if !ok {
			missing = append(missing, fmt.Sprintf("%s %s (method missing)", method, route))
			return nil
		}
		if len(op.Tags) == 0 {
			untagged = append(untagged, fmt.Sprintf("%s %s (missing tags)", method, route))
		}
		for _, tg := range op.Tags {
			if !definedTags[tg] {
				untagged = append(untagged, fmt.Sprintf("%s %s (undefined tag %q)", method, route, tg))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	if len(missing) > 0 {
		t.Fatalf("undocumented routes in openapi.yaml:\n%s", strings.Join(missing, "\n"))
	}
	if len(untagged) > 0 {
		t.Fatalf("untagged or invalid-tag routes in openapi.yaml:\n%s", strings.Join(untagged, "\n"))
	}
}

func TestSalaryDateClamping(t *testing.T) {
	// Feb 2026 has 28 days; day 31 must clamp to 2026-02-28.
	feb := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	if got := httpx.NextExpectedSalaryDate(feb, 31); got != "2026-02-28" {
		t.Fatalf("expected 2026-02-28, got %s", got)
	}
	// If today is Feb 28 (or past), next clamped day 31 is March 31.
	mar := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	if got := httpx.NextExpectedSalaryDate(mar, 31); got != "2026-04-30" {
		t.Fatalf("expected 2026-04-30, got %s", got)
	}
}

func TestM1_EndToEndSecurityKYCGatingCRUDProvisioning(t *testing.T) {
	config.LoadDotEnv("../../.env")
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping real-Postgres integration test")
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
		kid = "m1-test-kid"
		iss = "https://paysplit-test.supabase.co/auth/v1"
		aud = "authenticated"
	)
	verifier := httpx.NewStaticKeyVerifier(kid, &priv.PublicKey, iss, aud)
	kycFake := &fake.VerificationFake{}
	payFake := fake.NewPaymentFake()
	kycRouter := provider.NewRegionRouter(map[string]provider.VerificationProvider{"NG": kycFake})

	store := db.NewStore(pool)
	srv := httpx.NewServer(
		config.Config{CORSAllowOrigins: []string{"http://localhost:3000"}},
		store,
		verifier,
		kycRouter,
		payFake,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		paysplit.OpenAPISpec,
	)
	ts := httptest.NewServer(srv.Router())
	defer ts.Close()

	mintToken := func(uid uuid.UUID, email, role string, emailVerified bool) string {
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
			"user_metadata": map[string]any{"email_verified": emailVerified, "first_name": "Test", "last_name": "User"},
		})
	}

	doReq := func(method, path, token string, body any) (*http.Response, map[string]any) {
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

	userA := uuid.New()
	userB := uuid.New()
	adminID := uuid.New()
	tokA := mintToken(userA, fmt.Sprintf("a.%s@example.com", userA.String()[:8]), "customer", true)
	tokB := mintToken(userB, fmt.Sprintf("b.%s@example.com", userB.String()[:8]), "customer", true)
	tokAdmin := mintToken(adminID, fmt.Sprintf("adm.%s@example.com", adminID.String()[:8]), "admin", true)
	tokUnver := mintToken(uuid.New(), "unver@example.com", "customer", false)

	// 1. Auth & Role checks
	if resp, _ := doReq("GET", "/v1/me", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}
	if resp, _ := doReq("GET", "/v1/me", tokUnver, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unverified email, got %d", resp.StatusCode)
	}
	if resp, _ := doReq("GET", "/v1/admin/stats", tokA, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 customer->admin, got %d", resp.StatusCode)
	}
	if resp, _ := doReq("GET", "/v1/admin/stats", tokAdmin, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 admin->admin, got %d", resp.StatusCode)
	}

	// 2. GET /v1/me creates user profile with unverified KYC status
	resp, meBody := doReq("GET", "/v1/me", tokA, nil)
	if resp.StatusCode != http.StatusOK || meBody["kyc_status"] != "not_started" {
		t.Fatalf("GET /v1/me unexpected: status=%d body=%v", resp.StatusCode, meBody)
	}

	// 3. Region router returns unsupported_country for non-NG
	resp, _ = doReq("PATCH", "/v1/me/profile", tokA, map[string]string{
		"first_name": "Ada", "last_name": "Okafor", "country": "US", "phone": "+14155550199",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH profile US expected 200, got %d", resp.StatusCode)
	}
	resp, errBody := doReq("POST", "/v1/kyc/identity", tokA, map[string]string{
		"id_type": "bvn", "id_number": "22222222222",
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 unsupported_country, got %d (%v)", resp.StatusCode, errBody)
	}
	if errObj, _ := errBody["error"].(map[string]any); errObj["code"] != "unsupported_country" {
		t.Fatalf("expected code unsupported_country, got %v", errBody)
	}

	// Switch to NG + set salary date 31
	resp, _ = doReq("PATCH", "/v1/me/profile", tokA, map[string]string{
		"first_name": "Ada", "last_name": "Okafor", "country": "NG", "phone": "08012345678",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH profile NG expected 200, got %d", resp.StatusCode)
	}
	resp, _ = doReq("PUT", "/v1/me/salary-date", tokA, map[string]int{"expected_salary_day": 31})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT salary-date expected 200, got %d", resp.StatusCode)
	}

	// 4. Pre-KYC allowed actions: wallets, beneficiaries, draft split rules
	resp, wBody := doReq("POST", "/v1/wallets", tokA, map[string]any{
		"name": "Savings", "category": "Savings", "target_amount_kobo": 20000000,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create wallet expected 201, got %d (%v)", resp.StatusCode, wBody)
	}
	walletID := wBody["id"].(string)

	resp, bBody := doReq("POST", "/v1/beneficiaries", tokA, map[string]any{
		"name": "Mother", "category": "Family", "bank_name": "Zenith Bank", "bank_code": "057", "account_number": "1000000001",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create beneficiary expected 201, got %d (%v)", resp.StatusCode, bBody)
	}
	if bBody["account_number_masked"] != "******0001" {
		t.Fatalf("expected masked account number ******0001, got %v", bBody["account_number_masked"])
	}
	benefID := bBody["id"].(string)

	resp, rBody := doReq("POST", "/v1/split-rules", tokA, map[string]any{
		"name": "Save 200k", "destination_type": "wallet", "destination_id": walletID,
		"allocation_method": "fixed", "fixed_amount_kobo": 20000000, "priority": 1,
	})
	if resp.StatusCode != http.StatusCreated || rBody["status"] != "draft" {
		t.Fatalf("create draft rule expected 201 draft, got %d (%v)", resp.StatusCode, rBody)
	}
	ruleID := rBody["id"].(string)

	// Duplicate rule for same destination rejected with 409
	if resp, _ := doReq("POST", "/v1/split-rules", tokA, map[string]any{
		"name": "Duplicate", "destination_type": "wallet", "destination_id": walletID,
		"allocation_method": "fixed", "fixed_amount_kobo": 100000, "priority": 2,
	}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 duplicate destination rule, got %d", resp.StatusCode)
	}

	// 5. Pre-KYC blocked actions via direct API calls
	if resp, _ := doReq("POST", "/v1/split-rules/"+ruleID+"/activate", tokA, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 kyc_required activating rule before KYC, got %d", resp.StatusCode)
	}
	if resp, _ := doReq("POST", "/v1/collection-account", tokA, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 kyc_required provisioning account before KYC, got %d", resp.StatusCode)
	}

	// 6. Cross-user isolation returns 404 (never leaks existence)
	if resp, _ := doReq("GET", "/v1/wallets/"+walletID, tokB, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 cross-user wallet GET, got %d", resp.StatusCode)
	}
	if resp, _ := doReq("GET", "/v1/beneficiaries/"+benefID, tokB, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 cross-user beneficiary GET, got %d", resp.StatusCode)
	}
	if resp, _ := doReq("GET", "/v1/split-rules/"+ruleID, tokB, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 cross-user split-rule GET, got %d", resp.StatusCode)
	}

	// 7. Complete KYC (Identity + Liveness) -> reaches active collection account provisioning
	resp, kyc1 := doReq("POST", "/v1/kyc/identity", tokA, map[string]string{
		"id_type": "bvn", "id_number": "22222222222",
	})
	if resp.StatusCode != http.StatusOK || kyc1["overall_status"] != "in_progress" {
		t.Fatalf("kyc identity expected 200 in_progress, got %d (%v)", resp.StatusCode, kyc1)
	}
	// Still blocked before liveness passes!
	if resp, _ := doReq("POST", "/v1/split-rules/"+ruleID+"/activate", tokA, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 before liveness passes, got %d", resp.StatusCode)
	}

	resp, kyc2 := doReq("POST", "/v1/kyc/liveness", tokA, map[string]string{
		"selfie_image_base64": "dGVzdA==",
	})
	if resp.StatusCode != http.StatusOK || kyc2["overall_status"] != "approved" {
		t.Fatalf("kyc liveness expected 200 approved, got %d (%v)", resp.StatusCode, kyc2)
	}

	resp, caBody := doReq("GET", "/v1/collection-account", tokA, nil)
	if resp.StatusCode != http.StatusOK || caBody["status"] != "active" || caBody["account_number"] == "" {
		t.Fatalf("expected active provisioned collection account, got %d (%v)", resp.StatusCode, caBody)
	}

	// Now rule activation succeeds!
	resp, actBody := doReq("POST", "/v1/split-rules/"+ruleID+"/activate", tokA, nil)
	if resp.StatusCode != http.StatusOK || actBody["status"] != "active" {
		t.Fatalf("expected 200 active split rule after KYC approval, got %d (%v)", resp.StatusCode, actBody)
	}

	// 8. Wallet with non-zero ledger balance cannot be deleted
	wlUUID := uuid.MustParse(walletID)
	wlRec, err := store.GetWalletByIDForUser(ctx, pool, wlUUID, userA)
	if err != nil {
		t.Fatal(err)
	}
	clearingID, err := ledger.GetAccountIDByCode(ctx, pool, ledger.SystemClearingCodeNGN)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ledger.PostTransaction(ctx, tx, ledger.PostInput{
		Reference: "fund_wallet_" + uuid.NewString(),
		TxType:    ledger.TxTypeWalletAllocation,
		Entries: []ledger.EntryInput{
			{AccountID: clearingID, AmountKobo: -5000},
			{AccountID: wlRec.LedgerAccountID, AmountKobo: 5000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if resp, _ := doReq("DELETE", "/v1/wallets/"+walletID, tokA, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting non-zero wallet, got %d", resp.StatusCode)
	}
}
