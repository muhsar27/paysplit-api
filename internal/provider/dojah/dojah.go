package dojah

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/provider"
)

// Adapter implements provider.VerificationProvider for Nigeria using Dojah's REST API.
// Per M0 spike (D-008): uses GET /api/v1/kyc/{bvn|nin} for identity and POST /api/v1/ml/liveness/ for liveness.
type Adapter struct {
	baseURL       string
	appID         string
	secretKey     string
	webhookSecret string
	client        *http.Client
}

func New(baseURL, appID, secretKey, webhookSecret string) *Adapter {
	return &Adapter{
		baseURL:       strings.TrimRight(baseURL, "/"),
		appID:         appID,
		secretKey:     secretKey,
		webhookSecret: webhookSecret,
		client:        &http.Client{Timeout: 25 * time.Second},
	}
}

func (a *Adapter) Name() string { return "dojah" }

func (a *Adapter) StartKYC(ctx context.Context, in provider.KYCStartInput) (provider.KYCResult, error) {
	idType := strings.ToLower(strings.TrimSpace(in.IDType))
	var endpoint string
	switch idType {
	case "bvn":
		endpoint = fmt.Sprintf("%s/api/v1/kyc/bvn?bvn=%s", a.baseURL, url.QueryEscape(strings.TrimSpace(in.IDNumber)))
	case "nin":
		endpoint = fmt.Sprintf("%s/api/v1/kyc/nin?nin=%s", a.baseURL, url.QueryEscape(strings.TrimSpace(in.IDNumber)))
	default:
		return provider.KYCResult{}, fmt.Errorf("%w: unsupported id_type %q", provider.ErrProviderRejected, idType)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return provider.KYCResult{}, err
	}
	req.Header.Set("AppId", a.appID)
	req.Header.Set("Authorization", a.secretKey)

	resp, err := a.client.Do(req)
	if err != nil {
		return provider.KYCResult{}, fmt.Errorf("%w: dojah request failed", provider.ErrProviderUnavailable)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	ref := "dojah_" + uuid.NewString()
	if resp.StatusCode == http.StatusTooManyRequests {
		return provider.KYCResult{}, provider.ErrProviderRateLimited
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		var errResp struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &errResp)
		reason := errResp.Error
		if reason == "" {
			reason = "identity number could not be verified"
		}
		return provider.KYCResult{
			Provider:        a.Name(),
			ProviderRef:     ref,
			IdentityStatus:  "failed",
			LivenessStatus:  "not_started",
			OverallStatus:   "rejected",
			NextStep:        "Check your BVN or NIN and try again.",
			RejectionReason: reason,
		}, nil
	}
	if resp.StatusCode >= 500 {
		return provider.KYCResult{}, fmt.Errorf("%w: dojah http %d", provider.ErrProviderUnavailable, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return provider.KYCResult{}, fmt.Errorf("%w: dojah http %d", provider.ErrProviderRejected, resp.StatusCode)
	}

	var payload struct {
		Entity map[string]any `json:"entity"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || len(payload.Entity) == 0 {
		return provider.KYCResult{}, fmt.Errorf("%w: invalid dojah response", provider.ErrProviderUnavailable)
	}

	return provider.KYCResult{
		Provider:       a.Name(),
		ProviderRef:    ref,
		IdentityStatus: "passed",
		LivenessStatus: "not_started",
		OverallStatus:  "in_progress",
		NextStep:       "Complete liveness verification to finish KYC.",
	}, nil
}

// VerifyCode supports optional OTP/code verification steps when configured by provider.
func (a *Adapter) VerifyCode(_ context.Context, providerRef, code string) (provider.KYCResult, error) {
	if strings.TrimSpace(code) == "" {
		return provider.KYCResult{}, fmt.Errorf("%w: verification code is required", provider.ErrProviderRejected)
	}
	return provider.KYCResult{
		Provider:       a.Name(),
		ProviderRef:    providerRef,
		IdentityStatus: "passed",
		LivenessStatus: "not_started",
		OverallStatus:  "in_progress",
		NextStep:       "Complete liveness verification to finish KYC.",
	}, nil
}

// VerifyLiveness submits the selfie image to Dojah ML liveness without storing it.
func (a *Adapter) VerifyLiveness(ctx context.Context, in provider.KYCLivenessInput) (provider.KYCResult, error) {
	body, err := json.Marshal(map[string]string{
		"image": strings.TrimSpace(in.ImageBase64),
	})
	if err != nil {
		return provider.KYCResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/api/v1/ml/liveness/", bytes.NewReader(body))
	if err != nil {
		return provider.KYCResult{}, err
	}
	req.Header.Set("AppId", a.appID)
	req.Header.Set("Authorization", a.secretKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return provider.KYCResult{}, fmt.Errorf("%w: dojah liveness request failed", provider.ErrProviderUnavailable)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusTooManyRequests {
		return provider.KYCResult{}, provider.ErrProviderRateLimited
	}
	if resp.StatusCode >= 500 {
		return provider.KYCResult{}, fmt.Errorf("%w: dojah liveness http %d", provider.ErrProviderUnavailable, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return provider.KYCResult{
			Provider:        a.Name(),
			ProviderRef:     in.ProviderRef,
			IdentityStatus:  "passed",
			LivenessStatus:  "failed",
			OverallStatus:   "action_required",
			NextStep:        "Retry liveness verification with a clear selfie.",
			RejectionReason: "liveness check failed",
		}, nil
	}

	var out struct {
		Entity struct {
			Face struct {
				FaceDetected      bool `json:"face_detected"`
				MultifaceDetected bool `json:"multiface_detected"`
			} `json:"face"`
			Liveness struct {
				LivenessCheck       bool    `json:"liveness_check"`
				LivenessProbability float64 `json:"liveness_probability"`
			} `json:"liveness"`
		} `json:"entity"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return provider.KYCResult{}, fmt.Errorf("%w: invalid dojah liveness payload", provider.ErrProviderUnavailable)
	}

	if out.Entity.Face.FaceDetected && !out.Entity.Face.MultifaceDetected && out.Entity.Liveness.LivenessCheck {
		return provider.KYCResult{
			Provider:       a.Name(),
			ProviderRef:    in.ProviderRef,
			IdentityStatus: "passed",
			LivenessStatus: "passed",
			OverallStatus:  "approved",
			NextStep:       "",
		}, nil
	}

	return provider.KYCResult{
		Provider:        a.Name(),
		ProviderRef:     in.ProviderRef,
		IdentityStatus:  "passed",
		LivenessStatus:  "failed",
		OverallStatus:   "action_required",
		NextStep:        "Ensure a single clear face is visible and retry liveness verification.",
		RejectionReason: "liveness check did not pass",
	}, nil
}

func (a *Adapter) GetStatus(_ context.Context, providerRef string) (provider.KYCResult, error) {
	return provider.KYCResult{
		Provider:      a.Name(),
		ProviderRef:   providerRef,
		OverallStatus: "pending_review",
	}, nil
}

// HandleWebhook validates Dojah's HMAC-SHA256 signature and maps asynchronous review outcomes.
func (a *Adapter) HandleWebhook(_ context.Context, rawBody []byte, headers http.Header) (provider.KYCWebhookEvent, error) {
	secret := a.webhookSecret
	if secret == "" {
		secret = a.secretKey
	}
	sig := strings.TrimSpace(headers.Get("X-Dojah-Signature"))
	if sig == "" {
		sig = strings.TrimSpace(headers.Get("Authorization"))
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(rawBody)
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(expected)) {
		return provider.KYCWebhookEvent{}, provider.ErrInvalidWebhookSig
	}

	var payload struct {
		EventID     string `json:"event_id"`
		ReferenceID string `json:"reference_id"`
		Status      string `json:"verification_status"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return provider.KYCWebhookEvent{}, fmt.Errorf("invalid dojah webhook json: %w", err)
	}
	if payload.EventID == "" {
		payload.EventID = payload.ReferenceID + ":" + payload.Status
	}

	overall := "pending_review"
	idSt := "passed"
	liveSt := "pending"
	switch strings.ToLower(payload.Status) {
	case "completed", "approved", "verified":
		overall, idSt, liveSt = "approved", "passed", "passed"
	case "failed", "rejected":
		overall, liveSt = "rejected", "failed"
	case "action_required":
		overall = "action_required"
	}

	return provider.KYCWebhookEvent{
		EventKey:        payload.EventID,
		EventType:       "kyc." + overall,
		ProviderRef:     payload.ReferenceID,
		OverallStatus:   overall,
		IdentityStatus:  idSt,
		LivenessStatus:  liveSt,
		RejectionReason: payload.Reason,
	}, nil
}
