package paystack

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/muhsar27/paysplit-api/internal/provider"
)

// Adapter implements provider.PaymentProvider using Paystack REST API (test mode).
type Adapter struct {
	baseURL   string
	secretKey string
	client    *http.Client
}

func New(baseURL, secretKey string) *Adapter {
	return &Adapter{
		baseURL:   strings.TrimRight(baseURL, "/"),
		secretKey: secretKey,
		client:    &http.Client{Timeout: 25 * time.Second},
	}
}

func (a *Adapter) Name() string { return "paystack" }

func (a *Adapter) isTestMode() bool {
	return strings.HasPrefix(a.secretKey, "sk_test_")
}

func (a *Adapter) doJSON(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, r)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.secretKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", provider.ErrProviderUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// ProvisionCollectionAccount creates a real Paystack customer and attempts DVA provisioning.
// Per M0 spike (D-006): starter test accounts return 403 feature_unavailable; in test mode we
// fall back to a deterministic PaySplit sandbox NUBAN linked to the real Paystack customer_code.
func (a *Adapter) ProvisionCollectionAccount(ctx context.Context, in provider.ProvisionAccountInput) (provider.CollectionAccountResult, error) {
	email := strings.TrimSpace(in.Email)
	if strings.HasSuffix(strings.ToLower(email), ".test") {
		email = strings.TrimSuffix(email, ".test") + ".example.com"
	}

	status, raw, err := a.doJSON(ctx, http.MethodPost, "/customer", map[string]any{
		"email":      email,
		"first_name": in.FirstName,
		"last_name":  in.LastName,
		"phone":      in.Phone,
	})
	if err != nil {
		return provider.CollectionAccountResult{}, err
	}
	if status < 200 || status >= 300 {
		return provider.CollectionAccountResult{}, fmt.Errorf("%w: paystack create customer http %d", provider.ErrProviderRejected, status)
	}

	var custResp struct {
		Data struct {
			CustomerCode string `json:"customer_code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &custResp); err != nil || custResp.Data.CustomerCode == "" {
		return provider.CollectionAccountResult{}, fmt.Errorf("%w: missing paystack customer_code", provider.ErrProviderUnavailable)
	}
	custCode := custResp.Data.CustomerCode

	// Attempt real Paystack DVA provisioning first.
	dvaStatus, dvaRaw, err := a.doJSON(ctx, http.MethodPost, "/dedicated_account", map[string]any{
		"customer":       custCode,
		"preferred_bank": "test-bank",
	})
	if err != nil {
		return provider.CollectionAccountResult{}, err
	}

	if dvaStatus >= 200 && dvaStatus < 300 {
		var dvaResp struct {
			Data struct {
				ID            any    `json:"id"`
				AccountName   string `json:"account_name"`
				AccountNumber string `json:"account_number"`
				Bank          struct {
					Name string `json:"name"`
					Slug string `json:"slug"`
				} `json:"bank"`
			} `json:"data"`
		}
		if err := json.Unmarshal(dvaRaw, &dvaResp); err == nil && dvaResp.Data.AccountNumber != "" {
			return provider.CollectionAccountResult{
				Provider:             a.Name(),
				ProviderCustomerCode: custCode,
				ProviderAccountRef:   fmt.Sprintf("dva_%v", dvaResp.Data.ID),
				ProvisioningMode:     "live",
				BankName:             dvaResp.Data.Bank.Name,
				BankCode:             dvaResp.Data.Bank.Slug,
				AccountNumber:        dvaResp.Data.AccountNumber,
				AccountName:          dvaResp.Data.AccountName,
			}, nil
		}
	}

	var errResp struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(dvaRaw, &errResp)

	if dvaStatus == http.StatusForbidden && errResp.Code == "feature_unavailable" && a.isTestMode() {
		acctNum := deterministicSandboxNUBAN(in.UserID, custCode)
		fullName := strings.TrimSpace(in.FirstName + " " + in.LastName)
		if fullName == "" {
			fullName = email
		}
		return provider.CollectionAccountResult{
			Provider:             a.Name(),
			ProviderCustomerCode: custCode,
			ProviderAccountRef:   "dva_sim_" + custCode,
			ProvisioningMode:     "sandbox_simulated",
			BankName:             "PaySplit Test Bank (Paystack Sandbox)",
			BankCode:             "999001",
			AccountNumber:        acctNum,
			AccountName:          "PAYSPLIT / " + strings.ToUpper(fullName),
		}, nil
	}

	return provider.CollectionAccountResult{}, fmt.Errorf("%w: paystack dva http %d (%s)", provider.ErrProviderRejected, dvaStatus, errResp.Message)
}

func deterministicSandboxNUBAN(userID, custCode string) string {
	h := sha256.Sum256([]byte(userID + ":" + custCode))
	num := binary.BigEndian.Uint64(h[:8]) % 100000000
	return fmt.Sprintf("99%08d", num)
}

// ResolveAccount looks up a Nigerian bank account name via Paystack /bank/resolve.
func (a *Adapter) ResolveAccount(ctx context.Context, bankCode, accountNumber string) (provider.ResolvedAccount, error) {
	path := fmt.Sprintf("/bank/resolve?account_number=%s&bank_code=%s",
		url.QueryEscape(strings.TrimSpace(accountNumber)),
		url.QueryEscape(strings.TrimSpace(bankCode)),
	)
	status, raw, err := a.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return provider.ResolvedAccount{}, err
	}
	if status == http.StatusTooManyRequests {
		return provider.ResolvedAccount{}, provider.ErrProviderRateLimited
	}
	if status < 200 || status >= 300 {
		var errResp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &errResp)
		return provider.ResolvedAccount{}, fmt.Errorf("%w: %s", provider.ErrProviderRejected, errResp.Message)
	}

	var resp struct {
		Data struct {
			AccountNumber string `json:"account_number"`
			AccountName   string `json:"account_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Data.AccountName == "" {
		return provider.ResolvedAccount{}, fmt.Errorf("%w: malformed resolve response", provider.ErrProviderUnavailable)
	}
	return provider.ResolvedAccount{
		BankCode:      bankCode,
		AccountNumber: resp.Data.AccountNumber,
		AccountName:   resp.Data.AccountName,
	}, nil
}

// CreateRecipient creates a Paystack transfer recipient (NUBAN).
func (a *Adapter) CreateRecipient(ctx context.Context, in provider.CreateRecipientInput) (provider.RecipientResult, error) {
	cur := in.Currency
	if cur == "" {
		cur = "NGN"
	}
	status, raw, err := a.doJSON(ctx, http.MethodPost, "/transferrecipient", map[string]any{
		"type":           "nuban",
		"name":           in.Name,
		"account_number": in.AccountNumber,
		"bank_code":      in.BankCode,
		"currency":       cur,
	})
	if err != nil {
		return provider.RecipientResult{}, err
	}
	if status == http.StatusTooManyRequests {
		return provider.RecipientResult{}, provider.ErrProviderRateLimited
	}
	if status < 200 || status >= 300 {
		var errResp struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &errResp)
		return provider.RecipientResult{}, fmt.Errorf("%w: %s", provider.ErrProviderRejected, errResp.Message)
	}

	var resp struct {
		Data struct {
			RecipientCode string `json:"recipient_code"`
			Details       struct {
				AccountName string `json:"account_name"`
				BankName    string `json:"bank_name"`
			} `json:"details"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Data.RecipientCode == "" {
		return provider.RecipientResult{}, fmt.Errorf("%w: missing recipient_code", provider.ErrProviderUnavailable)
	}
	return provider.RecipientResult{
		RecipientCode: resp.Data.RecipientCode,
		AccountName:   resp.Data.Details.AccountName,
		BankName:      resp.Data.Details.BankName,
	}, nil
}

// PayIn posts a Paystack-format charge.success webhook signed with HMAC-SHA512 to WebhookTargetURL (Brief §8).
func (a *Adapter) PayIn(ctx context.Context, in provider.PayInInput) error {
	if in.WebhookTargetURL == "" {
		return fmt.Errorf("webhook target URL is required for sandbox pay-in")
	}
	cur := in.Currency
	if cur == "" {
		cur = "NGN"
	}
	payload := map[string]any{
		"event": "charge.success",
		"data": map[string]any{
			"id":        time.Now().UnixNano(),
			"domain":    "test",
			"status":    "success",
			"reference": in.Reference,
			"amount":    in.AmountKobo,
			"fees":      0,
			"channel":   "dedicated_nuban",
			"currency":  cur,
			"paid_at":   time.Now().UTC().Format(time.RFC3339),
			"customer": map[string]any{
				"email": in.CustomerEmail,
			},
			"metadata": map[string]any{
				"receiver_account_number": in.AccountNumber,
				"paysplit_sandbox_payin":  true,
			},
			"authorization": map[string]any{
				"receiver_bank_account_number": in.AccountNumber,
				"channel":                      "dedicated_nuban",
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	sig := a.SignWebhook(raw)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.WebhookTargetURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Paystack-Signature", sig)

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: pay-in webhook delivery failed: %v", provider.ErrProviderUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%w: webhook returned http %d: %s", provider.ErrProviderRejected, resp.StatusCode, string(b))
	}
	return nil
}

// Transfer initiates an idempotent Paystack transfer. On duplicate_transfer_reference (D-007),
// calls VerifyTransfer to fetch authoritative state rather than failing.
func (a *Adapter) Transfer(ctx context.Context, in provider.TransferInput) (provider.TransferResult, error) {
	status, raw, err := a.doJSON(ctx, http.MethodPost, "/transfer", map[string]any{
		"source":    "balance",
		"amount":    in.AmountKobo,
		"recipient": in.RecipientCode,
		"reason":    in.Reason,
		"reference": in.Reference,
	})
	if err != nil {
		return provider.TransferResult{}, err
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		return provider.TransferResult{}, fmt.Errorf("%w: paystack transfer http %d", provider.ErrProviderUnavailable, status)
	}
	if status < 200 || status >= 300 {
		var errResp struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &errResp)
		if errResp.Code == "duplicate_transfer_reference" {
			return a.VerifyTransfer(ctx, in.Reference)
		}
		return provider.TransferResult{}, fmt.Errorf("%w: %s (%s)", provider.ErrProviderRejected, errResp.Message, errResp.Code)
	}

	var resp struct {
		Data struct {
			Reference    string `json:"reference"`
			TransferCode string `json:"transfer_code"`
			Status       string `json:"status"`
			FeeCharged   int64  `json:"fee_charged"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return provider.TransferResult{}, fmt.Errorf("%w: malformed transfer response", provider.ErrProviderUnavailable)
	}
	return provider.TransferResult{
		Reference:            resp.Data.Reference,
		ProviderTransferCode: resp.Data.TransferCode,
		Status:               normalizeTransferStatus(resp.Data.Status),
		FeeKobo:              resp.Data.FeeCharged,
	}, nil
}

// VerifyTransfer queries Paystack GET /transfer/verify/:reference for authoritative transfer state.
func (a *Adapter) VerifyTransfer(ctx context.Context, reference string) (provider.TransferResult, error) {
	status, raw, err := a.doJSON(ctx, http.MethodGet, "/transfer/verify/"+url.PathEscape(reference), nil)
	if err != nil {
		return provider.TransferResult{}, err
	}
	if status == http.StatusNotFound {
		return provider.TransferResult{}, provider.ErrTransferNotFound
	}
	if status == http.StatusTooManyRequests || status >= 500 {
		return provider.TransferResult{}, fmt.Errorf("%w: verify http %d", provider.ErrProviderUnavailable, status)
	}
	if status < 200 || status >= 300 {
		return provider.TransferResult{}, fmt.Errorf("%w: verify http %d", provider.ErrProviderRejected, status)
	}
	var resp struct {
		Data struct {
			Reference    string `json:"reference"`
			TransferCode string `json:"transfer_code"`
			Status       string `json:"status"`
			FeeCharged   int64  `json:"fee_charged"`
			Failures     any    `json:"failures"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return provider.TransferResult{}, fmt.Errorf("%w: malformed verify response", provider.ErrProviderUnavailable)
	}
	reason := ""
	if resp.Data.Failures != nil {
		reason = fmt.Sprintf("%v", resp.Data.Failures)
	}
	return provider.TransferResult{
		Reference:            resp.Data.Reference,
		ProviderTransferCode: resp.Data.TransferCode,
		Status:               normalizeTransferStatus(resp.Data.Status),
		FeeKobo:              resp.Data.FeeCharged,
		FailureReason:        reason,
	}, nil
}

// SignWebhook computes the Paystack HMAC-SHA512 hex signature over rawBody.
func (a *Adapter) SignWebhook(rawBody []byte) string {
	mac := hmac.New(sha512.New, []byte(a.secretKey))
	mac.Write(rawBody)
	return hex.EncodeToString(mac.Sum(nil))
}

// HandleWebhook verifies X-Paystack-Signature on the raw body and normalizes the event.
func (a *Adapter) HandleWebhook(_ context.Context, rawBody []byte, headers http.Header) (provider.PaymentWebhookEvent, error) {
	sig := strings.TrimSpace(headers.Get("X-Paystack-Signature"))
	expected := a.SignWebhook(rawBody)
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(expected)) {
		return provider.PaymentWebhookEvent{}, provider.ErrInvalidWebhookSig
	}

	var evt struct {
		Event string `json:"event"`
		Data  struct {
			ID            any    `json:"id"`
			Domain        string `json:"domain"`
			Reference     string `json:"reference"`
			Amount        int64  `json:"amount"`
			Fees          int64  `json:"fees"`
			Channel       string `json:"channel"`
			Currency      string `json:"currency"`
			Reason        string `json:"reason"`
			Authorization struct {
				ReceiverBankAccountNumber string `json:"receiver_bank_account_number"`
			} `json:"authorization"`
			Metadata map[string]any `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawBody, &evt); err != nil {
		return provider.PaymentWebhookEvent{}, fmt.Errorf("invalid paystack webhook json: %w", err)
	}

	acctNum := evt.Data.Authorization.ReceiverBankAccountNumber
	if acctNum == "" && evt.Data.Metadata != nil {
		if v, ok := evt.Data.Metadata["receiver_account_number"].(string); ok {
			acctNum = v
		}
	}

	env := evt.Data.Domain
	if env == "" {
		env = "test"
	}

	eventKey := fmt.Sprintf("%s:%s", evt.Event, evt.Data.Reference)
	mapped := provider.PaymentWebhookEvent{
		EventKey:          eventKey,
		EventType:         "ignored",
		ProviderReference: evt.Data.Reference,
		AccountNumber:     acctNum,
		AmountKobo:        evt.Data.Amount,
		FeeKobo:           evt.Data.Fees,
		Currency:          evt.Data.Currency,
		Environment:       env,
		FailureReason:     evt.Data.Reason,
	}

	switch evt.Event {
	case "charge.success":
		if evt.Data.Channel == "dedicated_nuban" || acctNum != "" {
			mapped.EventType = "salary_credit"
		}
	case "transfer.success":
		mapped.EventType = "transfer_success"
	case "transfer.failed":
		mapped.EventType = "transfer_failed"
	case "transfer.reversed":
		mapped.EventType = "transfer_reversed"
	}
	return mapped, nil
}

func normalizeTransferStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "success":
		return "success"
	case "failed", "abandoned":
		return "failed"
	case "reversed":
		return "reversed"
	default:
		// pending, queued, otp, received, etc. -> NEVER shown as success or failure.
		return "pending"
	}
}
