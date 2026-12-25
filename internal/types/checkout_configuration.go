package types

import (
	"context"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/shopspring/decimal"
)

type CheckoutConfiguration struct {
	CreateSubscriptionParams *CreateSubscriptionParams `json:"create_subscription_params,omitempty"`
	ModifySubscriptionParams *ModifySubscriptionParams `json:"modify_subscription_params,omitempty"`
	WalletTopupParams        *WalletTopupParams        `json:"wallet_topup_params,omitempty"`
	AddAddonParams           *AddAddonParams           `json:"add_addon_params,omitempty"`
	AddAddonBatchParams      []*AddAddonParams         `json:"add_addon_batch_params,omitempty"`
	PayInvoiceParams         *PayInvoiceParams         `json:"pay_invoice_params,omitempty"`
	ChangePlanParams         *ChangePlanParams         `json:"change_plan_params,omitempty"`
}

// Validate validates that the configuration holds all required fields
// for the given checkout action. Called at request entry so errors surface before
// any DB operations begin.
func (c *CheckoutConfiguration) Validate(action CheckoutAction) error {
	switch action {
	case CheckoutActionCreateSubscription:
		if c.CreateSubscriptionParams == nil {
			return ierr.NewError("create_subscription_params is required for create_subscription action").
				WithHint("Provide create_subscription_params in configuration").
				Mark(ierr.ErrValidation)
		}
		return c.CreateSubscriptionParams.Validate()
	case CheckoutActionModifySubscription:
		if c.ModifySubscriptionParams == nil {
			return ierr.NewError("modify_subscription_params is required for modify_subscription action").
				WithHint("Provide modify_subscription_params in configuration").
				Mark(ierr.ErrValidation)
		}
		return c.ModifySubscriptionParams.Validate()
	case CheckoutActionWalletTopup:
		if c.WalletTopupParams == nil {
			return ierr.NewError("wallet_topup_params is required for wallet_topup action").
				WithHint("Provide wallet_topup_params in configuration").
				Mark(ierr.ErrValidation)
		}
		return c.WalletTopupParams.Validate()
	case CheckoutActionAddAddon:
		if c.AddAddonParams != nil && len(c.AddAddonBatchParams) > 0 {
			return ierr.NewError("add_addon_params and add_addon_batch_params are mutually exclusive").
				WithHint("Provide either add_addon_params or add_addon_batch_params in configuration").
				Mark(ierr.ErrValidation)
		}
		if len(c.AddAddonBatchParams) > 0 {
			return validateAddAddonBatch(c.AddAddonBatchParams)
		}
		if c.AddAddonParams == nil {
			return ierr.NewError("add_addon_params is required for add_addon action").
				WithHint("Provide add_addon_params in configuration").
				Mark(ierr.ErrValidation)
		}
		return c.AddAddonParams.Validate()
	case CheckoutActionPayInvoice:
		if c.PayInvoiceParams == nil {
			return ierr.NewError("pay_invoice_params is required for pay_invoice action").
				WithHint("Provide pay_invoice_params in configuration").
				Mark(ierr.ErrValidation)
		}
		return c.PayInvoiceParams.Validate()
	case CheckoutActionChangePlan:
		if c.ChangePlanParams == nil {
			return ierr.NewError("change_plan_params is required for change_plan action").
				WithHint("Provide change_plan_params in configuration").
				Mark(ierr.ErrValidation)
		}
		return c.ChangePlanParams.Validate()
	}
	return nil
}

// AddAddonEntries returns the batch entries, or the single entry when the session is not a batch.
func (c *CheckoutConfiguration) AddAddonEntries() []*AddAddonParams {
	if len(c.AddAddonBatchParams) > 0 {
		return c.AddAddonBatchParams
	}
	if c.AddAddonParams != nil {
		return []*AddAddonParams{c.AddAddonParams}
	}
	return nil
}

type CreateSubscriptionParams struct {
	SubscriptionID string `json:"subscription_id,omitempty"`

	PlanID        string            `json:"plan_id"`
	Currency      string            `json:"currency"`
	LookupKey     string            `json:"lookup_key,omitempty"`
	StartDate     *time.Time        `json:"start_date,omitempty"`
	EndDate       *time.Time        `json:"end_date,omitempty"`
	BillingPeriod BillingPeriod     `json:"billing_period"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// Validate checks that all required fields for subscription creation are present
// and internally consistent, mirroring CreateSubscriptionRequest validation rules.
func (p *CreateSubscriptionParams) Validate() error {
	if p == nil {
		return ierr.NewError("create_subscription_params is required").
			Mark(ierr.ErrValidation)
	}

	if p.SubscriptionID != "" {
		return nil
	}

	if p.PlanID == "" {
		return ierr.NewError("plan_id is required").
			WithHint("Provide a valid plan_id in create_subscription_params").
			Mark(ierr.ErrValidation)
	}

	if err := ValidateCurrencyCode(p.Currency); err != nil {
		return err
	}

	if p.BillingPeriod == "" {
		return ierr.NewError("billing_period is required").
			WithHint("Provide a valid billing_period in create_subscription_params (e.g. MONTHLY, ANNUAL)").
			Mark(ierr.ErrValidation)
	}
	if err := p.BillingPeriod.Validate(); err != nil {
		return err
	}

	if p.StartDate != nil && p.EndDate != nil && p.EndDate.Before(*p.StartDate) {
		return ierr.NewError("end_date cannot be before start_date").
			WithHint("Ensure the subscription end date is on or after the start date").
			WithReportableDetails(map[string]any{
				"start_date": p.StartDate,
				"end_date":   p.EndDate,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type ModifySubscriptionType string

const (
	ModifySubscriptionTypeQuantityChange ModifySubscriptionType = "quantity_change"
	ModifySubscriptionTypeLineItemChange ModifySubscriptionType = "line_item_change"
	ModifySubscriptionTypeTrialEnd       ModifySubscriptionType = "trial_end"
)

// ModifySubscriptionParams is persisted on checkout sessions for payment-gated
// subscription modifications (e.g. quantity_change). Applied on payment success.
type ModifySubscriptionParams struct {
	SubscriptionID        string                       `json:"subscription_id"`
	ModifyType            ModifySubscriptionType       `json:"modify_type,omitempty"`
	LineItemModifications []ModifySubscriptionLineItem `json:"line_item_modifications"`
	// TrialEndAt is where a trial_end checkout starts the first paid period.
	TrialEndAt *time.Time `json:"trial_end_at,omitempty"`
}

// ModifySubscriptionLineItem is one close-and-replace intent for a line item.
type ModifySubscriptionLineItem struct {
	LineItemID    string           `json:"line_item_id"`
	Quantity      *decimal.Decimal `json:"quantity,omitempty" swaggertype:"string"`
	Amount        *decimal.Decimal `json:"amount,omitempty" swaggertype:"string"`
	EffectiveDate *time.Time       `json:"effective_date,omitempty"`
	Coupons       []CouponRef      `json:"coupons,omitempty"`
}

// CouponRef is a coupon resolved at quote time, applied as-is at execute time and on replay.
type CouponRef struct {
	AssociationID string     `json:"association_id"`
	CouponID      string     `json:"coupon_id"`
	PriceID       *string    `json:"price_id,omitempty"`
	StartDate     time.Time  `json:"start_date"`
	EndDate       *time.Time `json:"end_date,omitempty"`
}

func (p *ModifySubscriptionParams) Validate() error {
	if p == nil {
		return ierr.NewError("modify_subscription_params is required").
			Mark(ierr.ErrValidation)
	}
	if p.SubscriptionID == "" {
		return ierr.NewError("subscription_id is required").
			WithHint("Provide subscription_id in modify_subscription_params").
			Mark(ierr.ErrValidation)
	}
	// A trial end changes no line items; it needs only the conversion start.
	if p.ModifyType == ModifySubscriptionTypeTrialEnd {
		if p.TrialEndAt == nil {
			return ierr.NewError("trial_end_at is required for trial_end").
				Mark(ierr.ErrValidation)
		}
		return nil
	}
	if len(p.LineItemModifications) == 0 {
		return ierr.NewError("line_item_modifications is required").
			WithHint("Provide at least one line_item_modification").
			Mark(ierr.ErrValidation)
	}
	for i, mod := range p.LineItemModifications {
		if mod.LineItemID == "" {
			return ierr.NewError("line_item_id is required").
				WithHint("Each line_item_modification must have a non-empty line_item_id").
				WithReportableDetails(map[string]any{"index": i}).
				Mark(ierr.ErrValidation)
		}
		if mod.Quantity != nil && mod.Quantity.IsNegative() {
			return ierr.NewError("quantity must be non-negative").
				WithHint("Quantity cannot be negative").
				WithReportableDetails(map[string]any{"index": i, "line_item_id": mod.LineItemID}).
				Mark(ierr.ErrValidation)
		}
		if mod.Amount != nil && mod.Amount.IsNegative() {
			return ierr.NewError("amount must be non-negative").
				WithHint("Amount cannot be negative").
				WithReportableDetails(map[string]any{"index": i, "line_item_id": mod.LineItemID}).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// AddAddonParams is persisted on checkout sessions for payment-gated addon attach.
// The association rows it references already exist as addon_status = pending; payment
// success flips them to active and materializes their line items and credit grants.
// List-shaped so batching more than one addon per session is additive; the attach endpoint
// is single-addon today, so sessions carry one, but completion loops the list.
type AddAddonParams struct {
	SubscriptionID string           `json:"subscription_id"`
	Addons         []AddAddonRef    `json:"addons"`
	Removes        []RemoveAddonRef `json:"removes,omitempty"`
}

// AddAddonRef is one pending addon attach, carrying everything needed to replay the attach
// at completion without trusting execute-time state.
type AddAddonRef struct {
	AssociationID string       `json:"association_id"`
	AddonID       string       `json:"addon_id"`
	Cadence       AddonCadence `json:"cadence"`
	// Needed to prorate the addon's first credit grant.
	ProrationBehavior ProrationBehavior `json:"proration_behavior,omitempty"`
	StartDate         time.Time         `json:"start_date"`
	Coupons           []CouponRef       `json:"coupons,omitempty"`
	// Price overrides minted at execute time; completion repoints the line items instead of minting again.
	PriceOverrides []AddonPriceOverrideRef `json:"price_overrides,omitempty"`
}

// AddonPriceOverrideRef maps an addon's plan price to the subscription-scoped price minted for it.
type AddonPriceOverrideRef struct {
	PriceID         string           `json:"price_id"`
	OverridePriceID string           `json:"override_price_id"`
	Quantity        *decimal.Decimal `json:"quantity,omitempty" swaggertype:"string"`
}

// OverridePriceIDs returns the subscription-scoped prices minted for this attach.
func (r AddAddonRef) OverridePriceIDs() []string {
	ids := make([]string, 0, len(r.PriceOverrides))
	for _, override := range r.PriceOverrides {
		ids = append(ids, override.OverridePriceID)
	}
	return ids
}

// RemoveAddonRef is one removal riding along with a payment-gated attach. It persists nothing
// at execute time, so it replays by association rather than by addon.
type RemoveAddonRef struct {
	AssociationID     string            `json:"association_id"`
	Reason            string            `json:"reason,omitempty"`
	ProrationBehavior ProrationBehavior `json:"proration_behavior,omitempty"`
	EffectiveDate     time.Time         `json:"effective_date"`
}

func (p *AddAddonParams) Validate() error {
	if p == nil {
		return ierr.NewError("add_addon_params is required").
			Mark(ierr.ErrValidation)
	}
	if p.SubscriptionID == "" {
		return ierr.NewError("subscription_id is required").
			WithHint("Provide subscription_id in add_addon_params").
			Mark(ierr.ErrValidation)
	}
	if len(p.Addons) == 0 {
		return ierr.NewError("at least one addon is required").
			WithHint("add_addon_params must carry at least one addon").
			Mark(ierr.ErrValidation)
	}
	return p.validateRefs()
}

// validateAddAddonBatch allows removal-only entries as long as the batch adds at least one addon.
func validateAddAddonBatch(batch []*AddAddonParams) error {
	hasAddon := false
	for i, p := range batch {
		if p == nil || p.SubscriptionID == "" {
			return ierr.NewError("subscription_id is required").
				WithHint("Each add_addon_batch_params entry must have a subscription_id").
				WithReportableDetails(map[string]any{"index": i}).
				Mark(ierr.ErrValidation)
		}
		if err := p.validateRefs(); err != nil {
			return err
		}
		hasAddon = hasAddon || len(p.Addons) > 0
	}
	if !hasAddon {
		return ierr.NewError("at least one addon is required").
			WithHint("add_addon_batch_params must carry at least one addon").
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (p *AddAddonParams) validateRefs() error {
	for i, ref := range p.Addons {
		if ref.AssociationID == "" {
			return ierr.NewError("association_id is required").
				WithHint("Each addon must reference its pending addon association").
				WithReportableDetails(map[string]any{"index": i}).
				Mark(ierr.ErrValidation)
		}
		if ref.AddonID == "" {
			return ierr.NewError("addon_id is required").
				WithHint("Each addon must have a non-empty addon_id").
				WithReportableDetails(map[string]any{"index": i}).
				Mark(ierr.ErrValidation)
		}
		if err := ref.Cadence.Validate(); err != nil {
			return err
		}
		if ref.ProrationBehavior != "" {
			if err := ref.ProrationBehavior.Validate(); err != nil {
				return err
			}
		}
		if ref.StartDate.IsZero() {
			return ierr.NewError("start_date is required").
				WithHint("start_date must be resolved at execute time so completion replays the same attach date").
				WithReportableDetails(map[string]any{"index": i, "addon_id": ref.AddonID}).
				Mark(ierr.ErrValidation)
		}
	}

	seen := make(map[string]struct{}, len(p.Removes))
	for i, ref := range p.Removes {
		if ref.AssociationID == "" {
			return ierr.NewError("association_id is required").
				WithHint("Each remove must reference the addon association being removed").
				WithReportableDetails(map[string]any{"index": i}).
				Mark(ierr.ErrValidation)
		}
		if _, ok := seen[ref.AssociationID]; ok {
			return ierr.NewError("duplicate association_id in removes").
				WithHint("Each addon association can be removed at most once per checkout session").
				WithReportableDetails(map[string]any{"index": i, "association_id": ref.AssociationID}).
				Mark(ierr.ErrValidation)
		}
		seen[ref.AssociationID] = struct{}{}

		if ref.ProrationBehavior != "" {
			if err := ref.ProrationBehavior.Validate(); err != nil {
				return err
			}
		}
		if ref.EffectiveDate.IsZero() {
			return ierr.NewError("effective_date is required").
				WithHint("effective_date must be resolved at execute time so completion replays the same removal date").
				WithReportableDetails(map[string]any{"index": i, "association_id": ref.AssociationID}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// WalletTopupParams is persisted on checkout sessions for payment-gated wallet
// top-ups. Credits are applied on payment success via invoice metadata
// (wallet_transaction_id), not by re-running top-up from this config.
type WalletTopupParams struct {
	WalletID            string `json:"wallet_id" validate:"required"`
	WalletTransactionID string `json:"wallet_transaction_id,omitempty"`
}

// PayInvoiceParams is persisted on checkout sessions for payment-gated one-off invoices.
// InvoiceID duplicates session.CheckoutInvoiceID so completion can cross-check the two.
type PayInvoiceParams struct {
	InvoiceID string `json:"invoice_id" validate:"required"`
}

func (p *PayInvoiceParams) Validate() error {
	if p == nil {
		return ierr.NewError("pay_invoice_params is required").
			Mark(ierr.ErrValidation)
	}
	return validator.ValidateRequest(p)
}

func (p *WalletTopupParams) Validate() error {
	if p == nil {
		return ierr.NewError("wallet_topup_params is required").
			Mark(ierr.ErrValidation)
	}
	return validator.ValidateRequest(p)
}

// ── JSONB result structs ──────────────────────────────────────────────────────

type CheckoutResult struct {
	CreateSubscriptionResult *CreateSubscriptionResult `json:"create_subscription_result,omitempty"`
}

type CreateSubscriptionResult struct {
	SubscriptionID string `json:"subscription_id"`
	InvoiceID      string `json:"invoice_id"`
	PaymentID      string `json:"payment_id"`
}

// ── JSONB provider_result structs ────────────────────────────────────────────

// CheckoutProviderResult is the flat, action-agnostic provider response stored in
// checkout_sessions.provider_result. It is never serialized to API callers directly —
// use PaymentAction() to extract the safe-to-expose action.
type CheckoutProviderResult struct {
	// NextAction is what the customer must do to complete payment.
	NextAction *PaymentAction `json:"next_action,omitempty"`

	// ProviderSessionID is stored in EntityIntegrationMapping at link creation.
	//   Stripe:   Checkout Session ID  (cs_xxx)
	//   Razorpay: Payment Link ID      (plink_xxx)
	//   Nomod:    Payment Link ID      (NOTE: webhook uses Charge ID; look up by PaymentLinkID field)
	//   Moyasar:  Payment ID
	ProviderSessionID string `json:"provider_session_id,omitempty"`

	// ProviderPaymentIntentID is the provider-side charge/intent ID.
	// Stripe returns this at link creation (pi_xxx); others populate it from the webhook payload.
	ProviderPaymentIntentID string `json:"provider_payment_intent_id,omitempty"`

	// ExpiresAt is the provider URL expiry. When set and earlier than the session expiry,
	// executeCheckoutAction tightens the session expiry to match.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`

	// ProviderMetadata holds provider-specific data not needed for business logic.
	ProviderMetadata map[string]string `json:"provider_metadata,omitempty"`
}

// CheckoutProviderResultBuilder assembles a CheckoutProviderResult, optionally on top
// of one already stored.
//
// Most callers only learn part of the result — a webhook knows the gateway payment id
// but not the redirect action recorded at link creation — so the value that gets
// persisted has to combine what a caller brings with what is already there. Writing a
// caller's fragment straight to the column would drop the NextAction and
// ProviderSessionID, leaving no trace back to the provider object.
type CheckoutProviderResultBuilder struct {
	result CheckoutProviderResult
}

// NewCheckoutProviderResultFrom starts from an existing result — typically the one
// already stored on the session — so an overlay only has to supply what it knows.
// A nil base starts empty.
func NewCheckoutProviderResultFrom(base *CheckoutProviderResult) *CheckoutProviderResultBuilder {
	b := &CheckoutProviderResultBuilder{}
	if base != nil {
		b.result = *base
		// Clone rather than alias: the base belongs to the caller and the built value
		// gets persisted.
		if base.ProviderMetadata != nil {
			b.result.ProviderMetadata = make(map[string]string, len(base.ProviderMetadata))
			for k, v := range base.ProviderMetadata {
				b.result.ProviderMetadata[k] = v
			}
		}
	}
	return b
}

// Overlay applies the non-empty fields of r, leaving everything else as it was.
// Emptiness is the signal for "I do not know this", which is why a caller passing a
// fragment cannot erase what is already recorded.
func (b *CheckoutProviderResultBuilder) Overlay(r *CheckoutProviderResult) *CheckoutProviderResultBuilder {
	if b == nil || r == nil {
		return b
	}
	if r.NextAction != nil {
		b.result.NextAction = r.NextAction
	}
	if r.ProviderSessionID != "" {
		b.result.ProviderSessionID = r.ProviderSessionID
	}
	if r.ProviderPaymentIntentID != "" {
		b.result.ProviderPaymentIntentID = r.ProviderPaymentIntentID
	}
	if r.ExpiresAt != nil {
		b.result.ExpiresAt = r.ExpiresAt
	}
	for k, v := range r.ProviderMetadata {
		if b.result.ProviderMetadata == nil {
			b.result.ProviderMetadata = make(map[string]string, len(r.ProviderMetadata))
		}
		b.result.ProviderMetadata[k] = v
	}
	return b
}

// Build returns the assembled result. Safe on a nil builder.
func (b *CheckoutProviderResultBuilder) Build() *CheckoutProviderResult {
	if b == nil {
		return nil
	}
	result := b.result
	return &result
}

func (r *CheckoutProviderResult) PaymentAction() *PaymentAction {
	if r == nil {
		return nil
	}
	return r.NextAction
}

// CheckoutPaymentProviderConfig is the per-checkout payment behavior config,
// stored in CheckoutSession.payment_provider_config.
type CheckoutPaymentProviderConfig struct {
	CollectionMethod CollectionMethod  `json:"collection_method,omitempty"`
	PaymentMethod    PaymentMethodType `json:"payment_method,omitempty"`
	MaxMandateLimit  *decimal.Decimal  `json:"max_mandate_limit,omitempty" swaggertype:"string"`

	// CustomerNotPresent is the unattended/MIT opt-in. Zero value (omitted) means
	// the customer is present, so a missed auto-charge may fall back to a hosted
	// authorization link. Set true only from merchant-initiated paths (auto top-up).
	CustomerNotPresent bool `json:"customer_not_present,omitempty"`

	// NotifyCustomer lets the gateway email/SMS the payment link to the customer.
	NotifyCustomer bool `json:"notify_customer,omitempty"`

	// LinkExpiry overrides how long the hosted payment page stays payable; nil keeps the provider default.
	LinkExpiry *Duration `json:"link_expiry,omitempty"`
}

func (c *CheckoutPaymentProviderConfig) Validate() error {
	if c == nil {
		return nil
	}

	// PaymentMethod is optional (empty = provider picks / tries saved methods in order).
	if c.PaymentMethod != "" {
		if err := c.PaymentMethod.Validate(); err != nil {
			return err
		}
	}

	if err := c.CollectionMethod.Validate(); err != nil {
		return err
	}

	if c.MaxMandateLimit != nil && c.MaxMandateLimit.LessThanOrEqual(decimal.Zero) {
		return ierr.NewError("mandate_limit must be greater than zero").Mark(ierr.ErrValidation)
	}
	return c.LinkExpiry.Validate()
}

type ChangePlanParams struct {
	SubscriptionID    string                `json:"subscription_id" validate:"required"`
	FromPlanID        string                `json:"from_plan_id" validate:"required"`
	TargetPlanID      string                `json:"target_plan_id" validate:"required"`
	ProrationBehavior ProrationBehavior     `json:"proration_behavior" validate:"required"`
	AddonBehaviour    EntityChangeBehaviour `json:"addon_behaviour" validate:"required"`
	// AddonOverrides carries per-association behaviours keyed by addon_associations.id,
	// restored into the replayed change so a dropped addon stays dropped.
	AddonOverrides     map[string]EntityChangeBehaviour `json:"addon_overrides,omitempty"`
	OnPendingSchedule  OnPendingSchedulePolicy          `json:"on_pending_schedule" validate:"required"`
	EffectiveAt        time.Time                        `json:"effective_at" validate:"required"`
	QuotedCharge       decimal.Decimal                  `json:"quoted_charge" swaggertype:"string"`
	AppliedAt          *time.Time                       `json:"applied_at,omitempty"`
	OpeningLineItemIDs map[string]string                `json:"opening_line_item_ids,omitempty" swaggerignore:"true"`
	Events             []*WebhookEvent                  `json:"events,omitempty" swaggerignore:"true"`
	EventsPublishedAt  *time.Time                       `json:"events_published_at,omitempty" swaggerignore:"true"`
	IdempotencyKey     *string                          `json:"idempotency_key,omitempty"`
	ActorType          ActorType                        `json:"actor_type,omitempty"`
	ActorID            string                           `json:"actor_id,omitempty"`
	Source             Source                           `json:"source,omitempty"`
}

func (p *ChangePlanParams) WithActorFromContext(ctx context.Context) *ChangePlanParams {
	actor, source, ok := GetActor(ctx)
	if !ok {
		return p
	}
	p.ActorType = actor.Type
	p.ActorID = actor.ID
	p.Source = source
	return p
}

func (p *ChangePlanParams) ActorContext(ctx context.Context) context.Context {
	if p.ActorType == "" {
		return ctx
	}
	return SetActor(ctx, Actor{Type: p.ActorType, ID: p.ActorID}, p.Source)
}

func (p *ChangePlanParams) Validate() error {
	if p == nil {
		return ierr.NewError("change_plan_params is required").
			Mark(ierr.ErrValidation)
	}
	if err := validator.ValidateRequest(p); err != nil {
		return err
	}
	if err := p.ProrationBehavior.Validate(); err != nil {
		return err
	}
	if err := p.AddonBehaviour.Validate(); err != nil {
		return err
	}
	return p.OnPendingSchedule.Validate()
}
