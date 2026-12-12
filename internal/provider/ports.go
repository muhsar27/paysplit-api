package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

var (
	ErrUnsupportedCountry  = errors.New("country is not supported for KYC")
	ErrProviderRateLimited = errors.New("upstream provider rate limit exceeded")
	ErrProviderRejected    = errors.New("upstream provider rejected request")
	ErrProviderUnavailable = errors.New("upstream provider temporarily unavailable")
	ErrInvalidWebhookSig   = errors.New("invalid webhook signature")
	ErrTransferNotFound    = errors.New("transfer not found at provider")
)

// KYCStartInput requests identity verification for a user.
type KYCStartInput struct {
	UserID    string
	Country   string
	IDType    string // "bvn" or "nin"
	IDNumber  string // Never log this value
	FirstName string
	LastName  string
}

// KYCResult is the normalized provider-agnostic KYC outcome.
type KYCResult struct {
	Provider        string
	ProviderRef     string
	IdentityStatus  string // pending | code_required | passed | failed
	LivenessStatus  string // not_started | pending | passed | failed
	OverallStatus   string // not_started | in_progress | pending_review | action_required | approved | rejected | reverification_required
	NextStep        string
	RejectionReason string
}

// KYCLivenessInput submits a selfie image for liveness checking (image is never persisted).
type KYCLivenessInput struct {
	UserID      string
	ProviderRef string
	ImageBase64 string
}

// KYCWebhookEvent is a normalized asynchronous KYC webhook update.
type KYCWebhookEvent struct {
	EventKey        string
	EventType       string
	ProviderRef     string
	OverallStatus   string
	IdentityStatus  string
	LivenessStatus  string
	RejectionReason string
}

// VerificationProvider is the provider-agnostic KYC port (Brief §5, Scope Appendix B).
type VerificationProvider interface {
	Name() string
	StartKYC(ctx context.Context, in KYCStartInput) (KYCResult, error)
	VerifyCode(ctx context.Context, providerRef, code string) (KYCResult, error)
	VerifyLiveness(ctx context.Context, in KYCLivenessInput) (KYCResult, error)
	GetStatus(ctx context.Context, providerRef string) (KYCResult, error)
	HandleWebhook(ctx context.Context, rawBody []byte, headers http.Header) (KYCWebhookEvent, error)
}

// RegionRouter selects the regional VerificationProvider adapter by ISO country code.
type RegionRouter struct {
	adapters map[string]VerificationProvider
}

func NewRegionRouter(adapters map[string]VerificationProvider) *RegionRouter {
	norm := make(map[string]VerificationProvider, len(adapters))
	for k, v := range adapters {
		norm[strings.ToUpper(strings.TrimSpace(k))] = v
	}
	return &RegionRouter{adapters: norm}
}

func (r *RegionRouter) ForCountry(country string) (VerificationProvider, error) {
	c := strings.ToUpper(strings.TrimSpace(country))
	p, ok := r.adapters[c]
	if !ok {
		return nil, ErrUnsupportedCountry
	}
	return p, nil
}

// ProvisionAccountInput requests a dedicated salary collection account for a verified user.
type ProvisionAccountInput struct {
	UserID    string
	Email     string
	FirstName string
	LastName  string
	Phone     string
	Country   string
}

// CollectionAccountResult is the normalized dedicated collection account returned by a PaymentProvider.
type CollectionAccountResult struct {
	Provider             string
	ProviderCustomerCode string
	ProviderAccountRef   string
	ProvisioningMode     string // "live" or "sandbox_simulated"
	BankName             string
	BankCode             string
	AccountNumber        string
	AccountName          string
}

// ResolvedAccount is returned by ResolveAccount.
type ResolvedAccount struct {
	BankCode      string
	AccountNumber string
	AccountName   string
}

// CreateRecipientInput creates a payout beneficiary at the payment provider.
type CreateRecipientInput struct {
	Name          string
	BankCode      string
	AccountNumber string
	Currency      string
}

// RecipientResult is returned by CreateRecipient.
type RecipientResult struct {
	RecipientCode string
	AccountName   string
	BankName      string
}

// PayInInput simulates or initiates a pay-in to a user's dedicated collection account.
type PayInInput struct {
	Reference        string
	AccountNumber    string
	CustomerEmail    string
	AmountKobo       int64
	Currency         string
	WebhookTargetURL string
}

// TransferInput initiates an idempotent external beneficiary transfer.
type TransferInput struct {
	Reference     string
	RecipientCode string
	AmountKobo    int64
	Currency      string
	Reason        string
}

// TransferResult is the normalized transfer outcome (never maps uncertain errors to success/failure).
type TransferResult struct {
	Reference            string
	ProviderTransferCode string
	Status               string // pending | success | failed | reversed
	FeeKobo              int64
	FailureReason        string
}

// PaymentWebhookEvent is a normalized inbound payment webhook event.
type PaymentWebhookEvent struct {
	EventKey          string
	EventType         string // salary_credit | transfer_success | transfer_failed | transfer_reversed | ignored
	ProviderReference string
	AccountNumber     string
	AmountKobo        int64
	FeeKobo           int64
	Currency          string
	Environment       string
	FailureReason     string
}

// PaymentProvider is the provider-agnostic payments port (Brief §5, Scope Appendix B).
type PaymentProvider interface {
	Name() string
	ProvisionCollectionAccount(ctx context.Context, in ProvisionAccountInput) (CollectionAccountResult, error)
	PayIn(ctx context.Context, in PayInInput) error
	CreateRecipient(ctx context.Context, in CreateRecipientInput) (RecipientResult, error)
	ResolveAccount(ctx context.Context, bankCode, accountNumber string) (ResolvedAccount, error)
	Transfer(ctx context.Context, in TransferInput) (TransferResult, error)
	VerifyTransfer(ctx context.Context, reference string) (TransferResult, error)
	HandleWebhook(ctx context.Context, rawBody []byte, headers http.Header) (PaymentWebhookEvent, error)
}
