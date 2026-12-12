package httpx

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInvalidToken     = errors.New("invalid or expired authentication token")
	ErrEmailUnverified  = errors.New("email address must be verified")
	ErrMissingAuthToken = errors.New("missing bearer token")
)

// AuthUser is extracted from a verified JWT and synced with the local users table.
type AuthUser struct {
	ID            uuid.UUID
	Email         string
	EmailVerified bool
	FirstName     string
	LastName      string
	Role          string // "customer" or "admin" (strictly from server-controlled app_metadata)
}

type authCtxKey struct{}

// UserFromContext returns the authenticated user attached by RequireAuth.
func UserFromContext(ctx context.Context) (AuthUser, bool) {
	u, ok := ctx.Value(authCtxKey{}).(AuthUser)
	return u, ok
}

// TokenVerifier verifies a raw JWT string and returns normalized AuthUser claims.
type TokenVerifier interface {
	Verify(ctx context.Context, token string) (AuthUser, error)
}

// JWKSVerifier verifies ES256/RS256 Supabase JWTs against a cached JWKS endpoint.
type JWKSVerifier struct {
	jwksURL  string
	issuer   string
	audience string
	client   *http.Client

	mu          sync.RWMutex
	keys        map[string]crypto.PublicKey
	lastFetched time.Time
	nowFn       func() time.Time
}

func NewJWKSVerifier(jwksURL, issuer, audience string) *JWKSVerifier {
	return &JWKSVerifier{
		jwksURL:  jwksURL,
		issuer:   strings.TrimRight(issuer, "/"),
		audience: audience,
		client:   &http.Client{Timeout: 10 * time.Second},
		keys:     make(map[string]crypto.PublicKey),
		nowFn:    time.Now,
	}
}

// NewStaticKeyVerifier creates a verifier backed by a local public key (for tests).
func NewStaticKeyVerifier(kid string, pub crypto.PublicKey, issuer, audience string) *JWKSVerifier {
	v := NewJWKSVerifier("", issuer, audience)
	v.keys[kid] = pub
	v.lastFetched = time.Now()
	return v
}

func (v *JWKSVerifier) Verify(ctx context.Context, token string) (AuthUser, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return AuthUser{}, ErrInvalidToken
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return AuthUser{}, ErrInvalidToken
	}
	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return AuthUser{}, ErrInvalidToken
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return AuthUser{}, ErrInvalidToken
	}

	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return AuthUser{}, ErrInvalidToken
	}
	if hdr.Alg != "ES256" && hdr.Alg != "RS256" {
		return AuthUser{}, fmt.Errorf("%w: unsupported alg %s", ErrInvalidToken, hdr.Alg)
	}

	pub, err := v.getKey(ctx, hdr.Kid)
	if err != nil {
		return AuthUser{}, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}

	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := verifySignature(hdr.Alg, pub, digest[:], sigBytes); err != nil {
		return AuthUser{}, ErrInvalidToken
	}

	var claims struct {
		Sub          string         `json:"sub"`
		Iss          string         `json:"iss"`
		Aud          any            `json:"aud"`
		Exp          int64          `json:"exp"`
		Email        string         `json:"email"`
		AppMetadata  map[string]any `json:"app_metadata"`
		UserMetadata map[string]any `json:"user_metadata"`
	}
	if err := json.Unmarshal(payBytes, &claims); err != nil {
		return AuthUser{}, ErrInvalidToken
	}

	now := v.nowFn().Unix()
	if claims.Exp <= now {
		return AuthUser{}, fmt.Errorf("%w: token expired", ErrInvalidToken)
	}
	if v.issuer != "" && strings.TrimRight(claims.Iss, "/") != v.issuer {
		return AuthUser{}, fmt.Errorf("%w: issuer mismatch", ErrInvalidToken)
	}
	if v.audience != "" && !audContains(claims.Aud, v.audience) {
		return AuthUser{}, fmt.Errorf("%w: audience mismatch", ErrInvalidToken)
	}

	uid, err := uuid.Parse(claims.Sub)
	if err != nil {
		return AuthUser{}, fmt.Errorf("%w: invalid sub", ErrInvalidToken)
	}

	emailVerified := false
	if claims.UserMetadata != nil {
		if ev, ok := claims.UserMetadata["email_verified"].(bool); ok {
			emailVerified = ev
		}
	}
	if !emailVerified {
		return AuthUser{}, ErrEmailUnverified
	}

	// Security invariant: role comes strictly from server-controlled app_metadata.
	role := "customer"
	if claims.AppMetadata != nil {
		if r, ok := claims.AppMetadata["app_role"].(string); ok && strings.EqualFold(r, "admin") {
			role = "admin"
		} else if r, ok := claims.AppMetadata["role"].(string); ok && strings.EqualFold(r, "admin") {
			role = "admin"
		}
	}

	firstName, lastName := "", ""
	if claims.UserMetadata != nil {
		firstName, _ = claims.UserMetadata["first_name"].(string)
		lastName, _ = claims.UserMetadata["last_name"].(string)
	}

	return AuthUser{
		ID:            uid,
		Email:         claims.Email,
		EmailVerified: emailVerified,
		FirstName:     strings.TrimSpace(firstName),
		LastName:      strings.TrimSpace(lastName),
		Role:          role,
	}, nil
}

func (v *JWKSVerifier) getKey(ctx context.Context, kid string) (crypto.PublicKey, error) {
	v.mu.RLock()
	pub, ok := v.keys[kid]
	stale := time.Since(v.lastFetched) > 15*time.Minute
	v.mu.RUnlock()

	if ok && !stale {
		return pub, nil
	}
	if v.jwksURL == "" {
		if ok {
			return pub, nil
		}
		return nil, fmt.Errorf("unknown kid %q", kid)
	}

	if err := v.refresh(ctx); err != nil {
		if ok {
			return pub, nil
		}
		return nil, err
	}

	v.mu.RLock()
	defer v.mu.RUnlock()
	if p, found := v.keys[kid]; found {
		return p, nil
	}
	// If token omitted kid and JWKS has a single key, use it.
	if kid == "" && len(v.keys) == 1 {
		for _, p := range v.keys {
			return p, nil
		}
	}
	return nil, fmt.Errorf("unknown kid %q after refresh", kid)
}

func (v *JWKSVerifier) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("jwks http %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}

	parsed := make(map[string]crypto.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		switch k.Kty {
		case "EC":
			if k.Crv != "P-256" {
				continue
			}
			xb, err1 := base64.RawURLEncoding.DecodeString(k.X)
			yb, err2 := base64.RawURLEncoding.DecodeString(k.Y)
			if err1 != nil || err2 != nil {
				continue
			}
			parsed[k.Kid] = &ecdsa.PublicKey{
				Curve: elliptic.P256(),
				X:     new(big.Int).SetBytes(xb),
				Y:     new(big.Int).SetBytes(yb),
			}
		case "RSA":
			nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
			eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
			if err1 != nil || err2 != nil {
				continue
			}
			parsed[k.Kid] = &rsa.PublicKey{
				N: new(big.Int).SetBytes(nb),
				E: int(new(big.Int).SetBytes(eb).Int64()),
			}
		}
	}

	v.mu.Lock()
	v.keys = parsed
	v.lastFetched = time.Now()
	v.mu.Unlock()
	return nil
}

func verifySignature(alg string, pub crypto.PublicKey, digest, sig []byte) error {
	switch alg {
	case "ES256":
		ecPub, ok := pub.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return ErrInvalidToken
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		if !ecdsa.Verify(ecPub, digest, r, s) {
			return ErrInvalidToken
		}
		return nil
	case "RS256":
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return ErrInvalidToken
		}
		if err := rsa.VerifyPKCS1v15(rsaPub, crypto.SHA256, digest, sig); err != nil {
			return ErrInvalidToken
		}
		return nil
	default:
		return ErrInvalidToken
	}
}

func audContains(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}
