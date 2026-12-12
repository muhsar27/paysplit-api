package httpx_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/httpx"
)

func signES256(t *testing.T, priv *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrJSON, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": kid, "typ": "JWT"})
	payJSON, _ := json.Marshal(claims)
	h := base64.RawURLEncoding.EncodeToString(hdrJSON)
	p := base64.RawURLEncoding.EncodeToString(payJSON)
	digest := sha256.Sum256([]byte(h + "." + p))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestJWKSVerifier_ES256ClaimsAndSecurity(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const (
		kid = "test-kid-1"
		iss = "https://example.supabase.co/auth/v1"
		aud = "authenticated"
	)
	verifier := httpx.NewStaticKeyVerifier(kid, &priv.PublicKey, iss, aud)
	uid := uuid.New()

	// 1. Valid admin token (role from app_metadata.app_role)
	tok := signES256(t, priv, kid, map[string]any{
		"sub":           uid.String(),
		"iss":           iss,
		"aud":           aud,
		"exp":           time.Now().Add(time.Hour).Unix(),
		"email":         "admin@paysplit.ng",
		"app_metadata":  map[string]any{"app_role": "admin"},
		"user_metadata": map[string]any{"email_verified": true, "first_name": "Ada", "last_name": "Obi"},
	})
	u, err := verifier.Verify(context.Background(), tok)
	if err != nil {
		t.Fatalf("expected valid token, got %v", err)
	}
	if u.ID != uid || u.Role != "admin" || !u.EmailVerified {
		t.Fatalf("unexpected user claims: %+v", u)
	}

	// 2. Customer cannot self-elevate role via user_metadata
	custTok := signES256(t, priv, kid, map[string]any{
		"sub":           uid.String(),
		"iss":           iss,
		"aud":           aud,
		"exp":           time.Now().Add(time.Hour).Unix(),
		"email":         "user@paysplit.ng",
		"app_metadata":  map[string]any{"provider": "email"},
		"user_metadata": map[string]any{"email_verified": true, "role": "admin", "app_role": "admin"},
	})
	u2, err := verifier.Verify(context.Background(), custTok)
	if err != nil {
		t.Fatalf("expected valid customer token, got %v", err)
	}
	if u2.Role != "customer" {
		t.Fatalf("security failure: user_metadata elevated role to %q", u2.Role)
	}

	// 3. Unverified email rejected
	unverTok := signES256(t, priv, kid, map[string]any{
		"sub":           uid.String(),
		"iss":           iss,
		"aud":           aud,
		"exp":           time.Now().Add(time.Hour).Unix(),
		"email":         "unver@paysplit.ng",
		"user_metadata": map[string]any{"email_verified": false},
	})
	if _, err := verifier.Verify(context.Background(), unverTok); !errors.Is(err, httpx.ErrEmailUnverified) {
		t.Fatalf("expected ErrEmailUnverified, got %v", err)
	}

	// 4. Expired token rejected
	expTok := signES256(t, priv, kid, map[string]any{
		"sub":           uid.String(),
		"iss":           iss,
		"aud":           aud,
		"exp":           time.Now().Add(-time.Minute).Unix(),
		"email":         "old@paysplit.ng",
		"user_metadata": map[string]any{"email_verified": true},
	})
	if _, err := verifier.Verify(context.Background(), expTok); !errors.Is(err, httpx.ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for expired token, got %v", err)
	}

	// 5. Wrong issuer rejected
	badIss := signES256(t, priv, kid, map[string]any{
		"sub":           uid.String(),
		"iss":           "https://evil.example.com/auth/v1",
		"aud":           aud,
		"exp":           time.Now().Add(time.Hour).Unix(),
		"email":         "x@paysplit.ng",
		"user_metadata": map[string]any{"email_verified": true},
	})
	if _, err := verifier.Verify(context.Background(), badIss); !errors.Is(err, httpx.ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for wrong issuer, got %v", err)
	}
}
