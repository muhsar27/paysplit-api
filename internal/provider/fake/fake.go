package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/google/uuid"
	"github.com/muhsar27/paysplit-api/internal/provider"
)

// VerificationFake is an in-memory VerificationProvider for deterministic tests.
type VerificationFake struct {
	mu              sync.Mutex
	IdentityFails   bool
	LivenessFails   bool
	RequireCode     bool
	LastProviderRef string
}

func (f *VerificationFake) Name() string { return "fake-kyc" }

func (f *VerificationFake) StartKYC(_ context.Context, in provider.KYCStartInput) (provider.KYCResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := "fake_kyc_" + uuid.NewString()
	f.LastProviderRef = ref
	if f.IdentityFails {
		return provider.KYCResult{
			Provider:        f.Name(),
			ProviderRef:     ref,
			IdentityStatus:  "failed",
			LivenessStatus:  "not_started",
			OverallStatus:   "rejected",
			RejectionReason: "invalid identity",
		}, nil
	}
	if f.RequireCode {
		return provider.KYCResult{
			Provider:       f.Name(),
			ProviderRef:    ref,
			IdentityStatus: "code_required",
			LivenessStatus: "not_started",
			OverallStatus:  "action_required",
			NextStep:       "Enter the verification code sent to your phone.",
		}, nil
	}
	return provider.KYCResult{
		Provider:       f.Name(),
		ProviderRef:    ref,
		IdentityStatus: "passed",
		LivenessStatus: "not_started",
		OverallStatus:  "in_progress",
		NextStep:       "Complete liveness verification.",
	}, nil
}

func (f *VerificationFake) VerifyCode(_ context.Context, providerRef, code string) (provider.KYCResult, error) {
	if code != "123456" {
		return provider.KYCResult{
			Provider:        f.Name(),
			ProviderRef:     providerRef,
			IdentityStatus:  "code_required",
			LivenessStatus:  "not_started",
			OverallStatus:   "action_required",
			RejectionReason: "invalid code",
		}, nil
	}
	return provider.KYCResult{
		Provider:       f.Name(),
		ProviderRef:    providerRef,
		IdentityStatus: "passed",
		LivenessStatus: "not_started",
		OverallStatus:  "in_progress",
		NextStep:       "Complete liveness verification.",
	}, nil
}

func (f *VerificationFake) VerifyLiveness(_ context.Context, in provider.KYCLivenessInput) (provider.KYCResult, error) {
	if f.LivenessFails {
		return provider.KYCResult{
			Provider:        f.Name(),
			ProviderRef:     in.ProviderRef,
			IdentityStatus:  "passed",
			LivenessStatus:  "failed",
			OverallStatus:   "action_required",
			RejectionReason: "liveness failed",
		}, nil
	}
	return provider.KYCResult{
		Provider:       f.Name(),
		ProviderRef:    in.ProviderRef,
		IdentityStatus: "passed",
		LivenessStatus: "passed",
		OverallStatus:  "approved",
	}, nil
}

func (f *VerificationFake) GetStatus(_ context.Context, providerRef string) (provider.KYCResult, error) {
	return provider.KYCResult{Provider: f.Name(), ProviderRef: providerRef, OverallStatus: "approved"}, nil
}

func (f *VerificationFake) HandleWebhook(_ context.Context, _ []byte, _ http.Header) (provider.KYCWebhookEvent, error) {
	return provider.KYCWebhookEvent{}, nil
}

// PaymentFake is a controllable PaymentProvider for tests and failure/timeout injection.
type PaymentFake struct {
	mu                sync.Mutex
	ProvisionFails    bool
	TimeoutOnTransfer bool
	RejectTransfer    bool
	Transfers         map[string]provider.TransferResult
	TransferCallCount int
	VerifyCallCount   int
}

func NewPaymentFake() *PaymentFake {
	return &PaymentFake{
		Transfers: make(map[string]provider.TransferResult),
	}
}

func (f *PaymentFake) Name() string { return "fake-payments" }

func (f *PaymentFake) ProvisionCollectionAccount(_ context.Context, in provider.ProvisionAccountInput) (provider.CollectionAccountResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ProvisionFails {
		return provider.CollectionAccountResult{}, provider.ErrProviderUnavailable
	}
	short := in.UserID
	if len(short) > 8 {
		short = short[:8]
	}
	// Derive unique 10-digit sandbox NUBAN from userID hex
	var sum uint64
	for i := 0; i < len(in.UserID); i++ {
		sum = sum*31 + uint64(in.UserID[i])
	}
	return provider.CollectionAccountResult{
		Provider:             f.Name(),
		ProviderCustomerCode: "CUS_FAKE_" + short,
		ProviderAccountRef:   "DVA_FAKE_" + short,
		ProvisioningMode:     "sandbox_simulated",
		BankName:             "Fake Test Bank",
		BankCode:             "999",
		AccountNumber:        fmt.Sprintf("99%08d", sum%100000000),
		AccountName:          "PAYSPLIT / " + in.FirstName + " " + in.LastName,
	}, nil
}

func (f *PaymentFake) PayIn(ctx context.Context, in provider.PayInInput) error {
	if in.WebhookTargetURL == "" {
		return nil
	}
	raw, _ := json.Marshal(provider.PaymentWebhookEvent{
		EventKey:          "charge.success:" + in.Reference,
		EventType:         "salary_credit",
		ProviderReference: in.Reference,
		AccountNumber:     in.AccountNumber,
		AmountKobo:        in.AmountKobo,
		FeeKobo:           0,
		Currency:          "NGN",
		Environment:       "test",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.WebhookTargetURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fake-Signature", "valid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("webhook http %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

func (f *PaymentFake) CreateRecipient(_ context.Context, in provider.CreateRecipientInput) (provider.RecipientResult, error) {
	return provider.RecipientResult{
		RecipientCode: "RCP_FAKE_" + in.AccountNumber,
		AccountName:   "RESOLVED " + in.Name,
		BankName:      "Fake Bank",
	}, nil
}

func (f *PaymentFake) ResolveAccount(_ context.Context, bankCode, accountNumber string) (provider.ResolvedAccount, error) {
	return provider.ResolvedAccount{
		BankCode:      bankCode,
		AccountNumber: accountNumber,
		AccountName:   "TEST ACCOUNT " + accountNumber,
	}, nil
}

func (f *PaymentFake) Transfer(_ context.Context, in provider.TransferInput) (provider.TransferResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.TransferCallCount++
	if f.RejectTransfer {
		return provider.TransferResult{}, fmt.Errorf("%w: forced failure", provider.ErrProviderRejected)
	}
	res := provider.TransferResult{
		Reference:            in.Reference,
		ProviderTransferCode: "TRF_FAKE_" + in.Reference,
		Status:               "success",
	}
	f.Transfers[in.Reference] = res
	if f.TimeoutOnTransfer {
		return provider.TransferResult{}, context.DeadlineExceeded
	}
	return res, nil
}

func (f *PaymentFake) VerifyTransfer(_ context.Context, reference string) (provider.TransferResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.VerifyCallCount++
	res, ok := f.Transfers[reference]
	if !ok {
		return provider.TransferResult{}, provider.ErrTransferNotFound
	}
	return res, nil
}

func (f *PaymentFake) HandleWebhook(_ context.Context, rawBody []byte, headers http.Header) (provider.PaymentWebhookEvent, error) {
	if headers.Get("X-Fake-Signature") != "valid" {
		return provider.PaymentWebhookEvent{}, provider.ErrInvalidWebhookSig
	}
	var evt provider.PaymentWebhookEvent
	if err := json.Unmarshal(rawBody, &evt); err != nil {
		return provider.PaymentWebhookEvent{}, err
	}
	return evt, nil
}
