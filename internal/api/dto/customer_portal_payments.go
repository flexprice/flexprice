package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// Checkout params for customer portal specific apis with limited capabilities.
// Omits PaymentProviderConfig on purpose: collection_method and max_mandate_limit
// are not a customer's to choose. PaymentProvider is optional here but required
// on the admin PaymentParams — the service resolves it when only one is configured.
// There is no save_payment_method flag: portal checkouts always vault, so the
// service must pass that to the provider.
type PortalCheckoutParams struct {
	RedirectionParams
	PaymentProvider *types.PaymentGatewayType `json:"payment_provider,omitempty"`
	// Authorisation for this one payment, given while the customer is present.
	// Deliberately not persisted. When false, checkout uses a payment link
	// (send_invoice). When true, the customer must already have a chargeable
	// saved method; a declined charge still surfaces a link via payment_action.
	UseSavedMethod        bool                   `json:"use_saved_method,omitempty"`
	IdempotencyKey        *string                `json:"idempotency_key,omitempty"`
	Metadata              map[string]string      `json:"metadata,omitempty"`
	EntityCreationOptions *EntityCreationOptions `json:"entity_creation_options,omitempty"`
}

// transaction_reason, expiry and priority are pinned server-side so a portal
// customer cannot grant themselves free credits or reorder consumption.
type PortalTopUpWalletRequest struct {
	CreditsToAdd   decimal.Decimal       `json:"credits_to_add" swaggertype:"string"`
	Amount         decimal.Decimal       `json:"amount,omitempty" swaggertype:"string"`
	IdempotencyKey *string               `json:"idempotency_key,omitempty"`
	Description    string                `json:"description,omitempty"`
	Checkout       *PortalCheckoutParams `json:"checkout,omitempty"`
}

// Exists because CheckoutSessionResponse embeds the domain session, including
// provider_result (gateway ids, intent ids) and payment_provider_config, none of
// which may reach a browser. payment_action is the only channel for provider data.
type PortalCheckoutSessionResponse struct {
	ID                string                   `json:"id"`
	CheckoutStatus    types.CheckoutStatus     `json:"checkout_status"`
	PaymentProvider   types.PaymentGatewayType `json:"payment_provider"`
	PaymentAction     *types.PaymentAction     `json:"payment_action,omitempty"`
	CheckoutInvoiceID *string                  `json:"checkout_invoice_id,omitempty"`
	CheckoutPaymentID *string                  `json:"checkout_payment_id,omitempty"`
	ExpiresAt         time.Time                `json:"expires_at"`
	CompletedAt       *time.Time               `json:"completed_at,omitempty"`
	CancelledAt       *time.Time               `json:"cancelled_at,omitempty"`
	FailureReason     *string                  `json:"failure_reason,omitempty"`

	// Terminal reports whether the session has finished. Poll until it is true
	// rather than hardcoding the status set.
	Terminal bool `json:"terminal"`

	// NextPollAfterMs is how long to wait before reading again. Zero means stop.
	NextPollAfterMs int64 `json:"next_poll_after_ms"`

	// Stale reports that this response is stored state that was not checked against
	// the payment provider on this request — the read was debounced, or the gateway
	// did not answer. Show "still checking" rather than presenting it as final.
	Stale                bool                  `json:"stale"`
	EntityCreationResult *EntityCreationResult `json:"entity_creation_result,omitempty"`
}

type PortalTopUpWalletResponse struct {
	WalletTransaction *WalletTransactionResponse     `json:"wallet_transaction"`
	InvoiceID         *string                        `json:"invoice_id,omitempty"`
	Wallet            *WalletResponse                `json:"wallet"`
	CheckoutSession   *PortalCheckoutSessionResponse `json:"checkout_session,omitempty"`
}

// Flow-neutral: whether the provider uses a hosted page, an in-page SDK or a
// direct vault is its property, not a client choice, so there is no per-flow
// endpoint. Read AddPaymentMethodResponse.Action for what to do next.
type PortalAddPaymentMethodRequest struct {
	PaymentProvider types.PaymentGatewayType `json:"payment_provider" binding:"required"`
	// PaymentMethodType is what to set up, one of the provider's add_payment_method payment_method_types. Omitted, the provider's own.
	PaymentMethodType string `json:"payment_method_type,omitempty"`
	// SetDefault makes the saved method the default where the provider supports it. Omitted, true.
	SetDefault *bool `json:"set_default,omitempty"`
	RedirectionParams
}

type PortalDeletePaymentMethodRequest struct {
	PaymentProvider types.PaymentGatewayType `json:"payment_provider" binding:"required"`
	PaymentMethodID string                   `json:"payment_method_id" binding:"required"`
}

type PortalSetDefaultPaymentMethodRequest struct {
	PaymentProvider types.PaymentGatewayType `json:"payment_provider" binding:"required"`
	PaymentMethodID string                   `json:"payment_method_id" binding:"required"`
}

// Narrower than the admin UpdateWalletRequest, which also carries Config,
// AlertSettings and Metadata. Invoicing is withheld — it selects the transaction
// reason and is the tenant's call. No auto-charge flag: enabling auto top-up is
// itself the consent to be charged unattended, so it always tries the saved method.
type PortalUpdateAutoTopupRequest struct {
	Enabled   bool             `json:"enabled"`
	Threshold *decimal.Decimal `json:"threshold,omitempty" swaggertype:"string"`
	Amount    *decimal.Decimal `json:"amount,omitempty" swaggertype:"string"`
	Cooldown  *types.Duration  `json:"cooldown,omitempty"`
}

// Amount is absent on purpose — it comes from the invoice, so a customer cannot
// part-pay. SaveCardAndMakeDefault and GatewayOptions from CreatePaymentRequest
// are withheld for the same reason: paying must not silently vault a default card.
type PortalPayInvoiceRequest struct {
	RedirectionParams
	PaymentProvider *types.PaymentGatewayType `json:"payment_provider,omitempty"`
	IdempotencyKey  *string                   `json:"idempotency_key,omitempty"`
}

type PortalPayInvoiceResponse struct {
	PaymentID     string               `json:"payment_id"`
	InvoiceID     string               `json:"invoice_id"`
	Status        types.PaymentStatus  `json:"status"`
	Amount        decimal.Decimal      `json:"amount" swaggertype:"string"`
	Currency      string               `json:"currency"`
	PaymentAction *types.PaymentAction `json:"payment_action,omitempty"`
}

// PortalUpdateCustomerRequest contains customer-editable profile fields.
type PortalUpdateCustomerRequest struct {
	Name              *string `json:"name"`
	Email             *string `json:"email" validate:"omitempty,email"`
	Contact           *string `json:"contact" validate:"omitempty,max=20"`
	AddressLine1      *string `json:"address_line1" validate:"omitempty,max=255"`
	AddressLine2      *string `json:"address_line2" validate:"omitempty,max=255"`
	AddressCity       *string `json:"address_city" validate:"omitempty,max=100"`
	AddressState      *string `json:"address_state" validate:"omitempty,max=100"`
	AddressPostalCode *string `json:"address_postal_code" validate:"omitempty,max=20"`
	AddressCountry    *string `json:"address_country" validate:"omitempty,len=2,iso3166_1_alpha2"`
	Timezone          *string `json:"timezone" validate:"omitempty,timezone"`
}

// ToUpdateCustomerRequest maps editable profile fields to a customer update.
func (r PortalUpdateCustomerRequest) ToUpdateCustomerRequest() UpdateCustomerRequest {
	return UpdateCustomerRequest{
		Name:              r.Name,
		Email:             r.Email,
		Contact:           r.Contact,
		AddressLine1:      r.AddressLine1,
		AddressLine2:      r.AddressLine2,
		AddressCity:       r.AddressCity,
		AddressState:      r.AddressState,
		AddressPostalCode: r.AddressPostalCode,
		AddressCountry:    r.AddressCountry,
		Timezone:          r.Timezone,
	}
}
