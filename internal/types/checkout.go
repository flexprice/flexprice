package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// ── Enums ────────────────────────────────────────────────────────────────────

type CheckoutStatus string

const (
	CheckoutStatusInitiated CheckoutStatus = "initiated"
	CheckoutStatusPending   CheckoutStatus = "pending"
	CheckoutStatusCompleted CheckoutStatus = "completed"
	CheckoutStatusFailed    CheckoutStatus = "failed"
	CheckoutStatusExpired   CheckoutStatus = "expired"
)

func (s CheckoutStatus) String() string { return string(s) }

func (s CheckoutStatus) Validate() error {
	allowed := []CheckoutStatus{
		CheckoutStatusInitiated,
		CheckoutStatusPending,
		CheckoutStatusCompleted,
		CheckoutStatusFailed,
		CheckoutStatusExpired,
	}
	if s != "" && !lo.Contains(allowed, s) {
		return ierr.NewError("invalid checkout status").
			WithHint("Allowed values: initiated, pending, completed, failed, expired").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ActiveCheckoutStatuses is the complement of IsTerminal, as a slice because the
// repository builds SQL predicates from it. The same set is encoded in the partial
// indexes on checkout_sessions, so adding a status needs a migration too.
func ActiveCheckoutStatuses() []CheckoutStatus {
	return []CheckoutStatus{CheckoutStatusInitiated, CheckoutStatusPending}
}

// IsTerminal reports whether the session has finished. Declared here because the set
// was otherwise retyped by hand at every call site.
func (s CheckoutStatus) IsTerminal() bool {
	switch s {
	case CheckoutStatusCompleted, CheckoutStatusFailed, CheckoutStatusExpired:
		return true
	default:
		return false
	}
}

type CheckoutAction string

const (
	CheckoutActionCreateSubscription CheckoutAction = "create_subscription"
	CheckoutActionModifySubscription CheckoutAction = "modify_subscription"
	CheckoutActionWalletTopup        CheckoutAction = "wallet_topup"
	CheckoutActionAddAddon           CheckoutAction = "add_addon"
	CheckoutActionPayInvoice         CheckoutAction = "pay_invoice"
	CheckoutActionChangePlan         CheckoutAction = "change_plan"
)

func (a CheckoutAction) String() string { return string(a) }

func (a CheckoutAction) Validate() error {
	allowed := []CheckoutAction{
		CheckoutActionCreateSubscription,
		CheckoutActionModifySubscription,
		CheckoutActionWalletTopup,
		CheckoutActionAddAddon,
		CheckoutActionPayInvoice,
		CheckoutActionChangePlan,
	}
	if a != "" && !lo.Contains(allowed, a) {
		return ierr.NewError("invalid checkout action").
			WithHint("Allowed values: create_subscription, modify_subscription, wallet_topup, add_addon, pay_invoice, change_plan").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

type CheckoutPaymentProvider string

const (
	CheckoutPaymentProviderRazorpay  CheckoutPaymentProvider = "razorpay"
	CheckoutPaymentProviderChargebee CheckoutPaymentProvider = "chargebee"
	CheckoutPaymentProviderStripe    CheckoutPaymentProvider = "stripe"
	CheckoutPaymentProviderMoyasar   CheckoutPaymentProvider = "moyasar"
)

func (p CheckoutPaymentProvider) String() string { return string(p) }

func (p CheckoutPaymentProvider) Validate() error {
	allowed := []CheckoutPaymentProvider{
		CheckoutPaymentProviderRazorpay,
		CheckoutPaymentProviderChargebee,
		CheckoutPaymentProviderStripe,
		CheckoutPaymentProviderMoyasar,
	}
	if p != "" && !lo.Contains(allowed, p) {
		return ierr.NewError("invalid checkout payment provider").
			WithHint("Allowed values: razorpay, chargebee, stripe, moyasar").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ToPaymentGateway maps a checkout provider onto the gateway that settles it.
func (p CheckoutPaymentProvider) ToPaymentGateway() (PaymentGatewayType, bool) {
	switch p {
	case CheckoutPaymentProviderRazorpay:
		return PaymentGatewayTypeRazorpay, true
	case CheckoutPaymentProviderChargebee:
		return PaymentGatewayTypeChargebee, true
	case CheckoutPaymentProviderStripe:
		return PaymentGatewayTypeStripe, true
	case CheckoutPaymentProviderMoyasar:
		return PaymentGatewayTypeMoyasar, true
	default:
		return "", false
	}
}

// CheckoutProviderFromGateway is the reverse. ok=false means the gateway has no
// hosted-checkout adapter, so it cannot back a checkout session.
func CheckoutProviderFromGateway(g PaymentGatewayType) (CheckoutPaymentProvider, bool) {
	switch g {
	case PaymentGatewayTypeRazorpay:
		return CheckoutPaymentProviderRazorpay, true
	case PaymentGatewayTypeChargebee:
		return CheckoutPaymentProviderChargebee, true
	case PaymentGatewayTypeStripe:
		return CheckoutPaymentProviderStripe, true
	case PaymentGatewayTypeMoyasar:
		return CheckoutPaymentProviderMoyasar, true
	default:
		return "", false
	}
}

// LinkExpiry is how long the provider-hosted payment object stays payable. Sent to
// the provider at creation, so the gateway stops accepting payments at a known time.
func (p CheckoutPaymentProvider) LinkExpiry() time.Duration {
	switch p {
	case CheckoutPaymentProviderRazorpay:
		// Razorpay's floor is 15m, checked on receipt — asking for exactly 15 arrives
		// under it. Leave headroom rather than race the boundary.
		return 20 * time.Minute
	case CheckoutPaymentProviderChargebee:
		// Chargebee hosted pages live 5 days and payment_intents 30 min, and the adapter
		// cannot shorten either. Sized so SessionExpiry lands on the 30m intent rather
		// than past it: an abandoned session must die before the intent's fund hold does.
		return 25 * time.Minute
	case CheckoutPaymentProviderStripe:
		// Stripe rejects an expires_at under 30m, so asking for exactly 30 sits on the
		// floor and arrives under it. Leave headroom rather than race the boundary.
		return 35 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// SessionGrace is how long the session outlives the provider link. The gateway must
// close first: once the link is dead no new payment can start, so this window only
// covers a payment already in flight. Without it we tear the drafts down under a slow
// payer and their payment lands on an expired session, where the only outcome is a refund.
func (p CheckoutPaymentProvider) SessionGrace() time.Duration {
	return 5 * time.Minute
}

// ClosesLinkOnSessionEnd reports whether a session that ends unpaid closes its provider link,
// so the customer cannot pay after the session is gone.
func (p CheckoutPaymentProvider) ClosesLinkOnSessionEnd() bool {
	return p == CheckoutPaymentProviderStripe || p == CheckoutPaymentProviderMoyasar
}

// SavedMethodSettlement is how long a charge on a saved method can take to settle.
// Razorpay debits a mandate 24-36h after the pre-debit notice, and eNACH takes up to 2 working days more; zero means it settles at once.
func (p CheckoutPaymentProvider) SavedMethodSettlement(method PaymentMethodType) time.Duration {
	switch {
	case p == CheckoutPaymentProviderRazorpay && method == PaymentMethodTypeENACH:
		return 7 * 24 * time.Hour
	case p == CheckoutPaymentProviderRazorpay:
		return 72 * time.Hour
	default:
		return 0
	}
}

// SessionExpiry is the link's lifetime plus the grace window, derived from LinkExpiry
// so the two cannot drift apart.
func (p CheckoutPaymentProvider) SessionExpiry() time.Duration {
	return p.LinkExpiry() + p.SessionGrace()
}

// ValidateLinkExpiry rejects a link expiry shorter than the provider default.
func (p CheckoutPaymentProvider) ValidateLinkExpiry(cfg *CheckoutPaymentProviderConfig) error {
	if cfg == nil || !cfg.LinkExpiry.IsSet() {
		return nil
	}
	expiry, err := cfg.LinkExpiry.ToDuration()
	if err != nil {
		return err
	}
	if expiry < p.LinkExpiry() {
		return ierr.NewError("link_expiry is too short").
			WithHintf("link_expiry must be at least %s for %s", p.LinkExpiry(), p).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ResolveSessionExpiry is SessionExpiry with the checkout's link expiry override applied.
func (p CheckoutPaymentProvider) ResolveSessionExpiry(cfg *CheckoutPaymentProviderConfig) time.Duration {
	if cfg == nil || !cfg.LinkExpiry.IsSet() {
		return p.SessionExpiry()
	}
	expiry, err := cfg.LinkExpiry.ToDuration()
	if err != nil {
		return p.SessionExpiry()
	}
	return expiry + p.SessionGrace()
}

type PaymentActionType string

const (
	PaymentActionTypeCheckoutURL PaymentActionType = "checkout_url"
	PaymentActionTypePaymentLink PaymentActionType = "payment_link"
)

func (t PaymentActionType) String() string { return string(t) }

func (t PaymentActionType) Validate() error {
	allowed := []PaymentActionType{PaymentActionTypeCheckoutURL, PaymentActionTypePaymentLink}
	if t != "" && !lo.Contains(allowed, t) {
		return ierr.NewError("invalid payment action type").
			WithHint("Allowed values: checkout_url, payment_link").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PaymentAction is the customer-facing next step to complete payment.
// Surfaced in CheckoutSessionResponse; the full CheckoutProviderResult is never exposed.
type PaymentAction struct {
	Type PaymentActionType `json:"type"`
	URL  string            `json:"url"`
}

// ── Filter ───────────────────────────────────────────────────────────────────

type CheckoutSessionFilter struct {
	*QueryFilter
	CustomerIDs        []string                     `json:"customer_ids,omitempty"`
	Actions            []CheckoutAction             `json:"actions,omitempty"`
	PaymentProviders   []CheckoutPaymentProvider    `json:"payment_providers,omitempty"`
	CheckoutStatuses   []CheckoutStatus             `json:"checkout_statuses,omitempty"`
	ExpiresAtLT        *time.Time                   `json:"expires_at_lt,omitempty"`
	ExpiresAtGT        *time.Time                   `json:"expires_at_gt,omitempty"`
	CheckoutInvoiceIDs []string                     `json:"checkout_invoice_ids,omitempty"`
	CheckoutPaymentIDs []string                     `json:"checkout_payment_ids,omitempty"`
	Configuration      *CheckoutConfigurationFilter `json:"configuration,omitempty"`
}

// CheckoutConfigurationFilter matches fields inside checkout_sessions.configuration
// JSONB. Each non-empty field is ANDed as a path equality predicate.
type CheckoutConfigurationFilter struct {
	WalletID       string `json:"wallet_id,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
}

func (f *CheckoutConfigurationFilter) IsEmpty() bool {
	return f == nil || (f.WalletID == "" && f.SubscriptionID == "")
}

func NewDefaultCheckoutSessionFilter() *CheckoutSessionFilter {
	return &CheckoutSessionFilter{QueryFilter: NewDefaultQueryFilter()}
}

func (f *CheckoutSessionFilter) GetStatus() string {
	if f == nil || f.QueryFilter == nil {
		return ""
	}

	return f.QueryFilter.GetStatus()
}

func (f *CheckoutSessionFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}
	for _, a := range f.Actions {
		if err := a.Validate(); err != nil {
			return err
		}
	}
	for _, p := range f.PaymentProviders {
		if err := p.Validate(); err != nil {
			return err
		}
	}

	for _, s := range f.CheckoutStatuses {
		if err := s.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// CheckoutSessionCleanupResult holds per-run counts from CleanupAllExpiredSessions.
type CheckoutSessionCleanupResult struct {
	Total     int
	Succeeded int
	Failed    int
}
