package subscription

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

type Subscription struct {
	// ID is the unique identifier for the subscription
	ID string `db:"id" json:"id"`

	// LookupKey is the key used to lookup the subscription in our system
	LookupKey string `db:"lookup_key" json:"lookup_key,omitempty"`

	// CustomerID is the identifier for the customer in our system
	CustomerID string `db:"customer_id" json:"customer_id"`

	// PlanID is the identifier for the plan in our system
	PlanID string `db:"plan_id" json:"plan_id"`

	SubscriptionStatus types.SubscriptionStatus `db:"subscription_status" json:"subscription_status"`

	// Currency is the currency of the subscription in lowercase 3 digit ISO codes
	Currency string `db:"currency" json:"currency"`

	// BillingAnchor is the reference point that aligns future billing cycle dates.
	// It sets the day of week for week intervals, the day of month for month and year intervals,
	// and the month of year for year intervals. The timestamp is in UTC format.
	BillingAnchor time.Time `db:"billing_anchor" json:"billing_anchor"`

	// BillingCycle is the cycle of the billing anchor.
	// This is used to determine the billing date for the subscription (i.e set the billing anchor)
	// If not set, the default value is anniversary. Possible values are anniversary and calendar.
	// Anniversary billing means the billing anchor will be the start date of the subscription.
	// Calendar billing means the billing anchor will be the appropriate date based on the billing period.
	// For example, if the billing period is month and the start date is 2025-04-15 then in case of
	// calendar billing the billing anchor will be 2025-05-01 vs 2025-04-15 for anniversary billing.
	BillingCycle types.BillingCycle `db:"billing_cycle" json:"billing_cycle"`

	// StartDate is the start date of the subscription
	StartDate time.Time `db:"start_date" json:"start_date"`

	// EndDate is the end date of the subscription
	EndDate *time.Time `db:"end_date" json:"end_date,omitempty"`

	// CurrentPeriodStart is the end of the current period that the subscription has been invoiced for.
	// At the end of this period, a new invoice will be created.
	CurrentPeriodStart time.Time `db:"current_period_start" json:"current_period_start"`

	// CurrentPeriodEnd is the end of the current period that the subscription has been invoiced for.
	// At the end of this period, a new invoice will be created.
	CurrentPeriodEnd time.Time `db:"current_period_end" json:"current_period_end"`

	// ActivatedAt is when the subscription first became active. An incomplete subscription with it had a renewal fail.
	// It is null if the subscription never became active, or did so before this was recorded.
	ActivatedAt *time.Time `db:"activated_at" json:"activated_at,omitempty"`

	// CanceledAt is the date the subscription was canceled
	CancelledAt *time.Time `db:"cancelled_at" json:"cancelled_at,omitempty"`

	// CancelAt is the date the subscription will be canceled
	CancelAt *time.Time `db:"cancel_at" json:"cancel_at"`

	// CancelAtPeriodEnd is whether the subscription was canceled at the end of the current period
	CancelAtPeriodEnd bool `db:"cancel_at_period_end" json:"cancel_at_period_end"`

	// TrialStart is the start date of the trial period
	TrialStart *time.Time `db:"trial_start" json:"trial_start"`

	// TrialEnd is the end date of the trial period
	TrialEnd *time.Time `db:"trial_end" json:"trial_end"`

	BillingCadence types.BillingCadence `db:"billing_cadence" json:"billing_cadence"`

	BillingPeriod types.BillingPeriod `db:"billing_period" json:"billing_period"`

	// BillingPeriodCount is the total number units of the billing period.
	BillingPeriodCount int `db:"billing_period_count" json:"billing_period_count" default:"1"`

	// Version is used for optimistic locking
	Version int `db:"version" json:"version" activity:"drop"`

	Metadata types.Metadata `db:"metadata" json:"metadata,omitempty" activity:"drop"`

	// EnvironmentID is the environment identifier for the subscription
	EnvironmentID string `db:"environment_id" json:"environment_id"`

	PauseStatus types.PauseStatus `db:"pause_status" json:"pause_status"`

	// ActivePauseID references the current active pause configuration
	// This will be null if no pause is active or scheduled
	ActivePauseID *string `db:"active_pause_id" json:"active_pause_id,omitempty"`

	// CommitmentAmount is the minimum amount a customer commits to paying for a billing period
	CommitmentAmount *decimal.Decimal `db:"commitment_amount" json:"commitment_amount,omitempty" swaggertype:"string"`

	// CommitmentDuration is the time frame of the commitment (e.g., ANNUAL commitment on a MONTHLY subscription)
	CommitmentDuration *types.BillingPeriod `db:"commitment_duration" json:"commitment_duration,omitempty"`

	// OverageFactor is a multiplier applied to usage beyond the commitment amount
	OverageFactor *decimal.Decimal `db:"overage_factor" json:"overage_factor,omitempty" swaggertype:"string"`

	// PaymentBehavior determines how subscription payments are handled
	PaymentBehavior string `db:"payment_behavior" json:"payment_behavior"`

	// CollectionMethod determines how invoices are collected
	CollectionMethod string `db:"collection_method" json:"collection_method"`

	// GatewayPaymentMethodID is the gateway payment method ID for this subscription
	GatewayPaymentMethodID *string `db:"gateway_payment_method_id" json:"gateway_payment_method_id,omitempty" activity:"redact"`

	LineItems []*SubscriptionLineItem `json:"line_items,omitempty"`

	Pauses []*SubscriptionPause `json:"pauses,omitempty"`

	Phases []*SubscriptionPhase `json:"phases,omitempty"`

	CouponAssociations []*coupon_association.CouponAssociation `json:"coupon_associations,omitempty"`

	Timezone string `json:"timezone"`

	ProrationBehavior types.ProrationBehavior `json:"proration_behavior"`

	PricingMode types.SubscriptionPricingMode `db:"pricing_mode" json:"pricing_mode"`

	// LineItemGrouping controls whether a charge shorter than the billing period bills
	// as one line item per charge period (default) or one per billing period.
	LineItemGrouping types.LineItemGrouping `db:"line_item_grouping" json:"line_item_grouping"`

	EnableTrueUp bool `json:"enable_true_up"`
	// InvoicingCustomerID is the customer ID to use for invoicing
	// This can differ from the subscription customer (e.g., parent company invoicing for child company)
	InvoicingCustomerID *string `db:"invoicing_customer_id" json:"invoicing_customer_id,omitempty"`

	// ParentSubscriptionID is the parent subscription ID for hierarchy (e.g. child subscription under a parent)
	ParentSubscriptionID *string `db:"parent_subscription_id" json:"parent_subscription_id,omitempty"`

	// Deprecated: use PaymentTermsType and PaymentTermsDays; it is derived from them.
	PaymentTerms *types.PaymentTerms `db:"payment_terms" json:"payment_terms,omitempty"`

	// PaymentTermsType sets when invoices fall due; nil uses the tenant's.
	PaymentTermsType *types.PaymentTermsType `json:"payment_terms_type,omitempty"`

	// PaymentTermsDays is the days after the issue date an invoice falls due; only with DAYS.
	PaymentTermsDays *int `json:"payment_terms_days,omitempty"`

	// Settings overrides the customer's and environment's settings for this subscription.
	Settings *types.SettingsOverride `db:"settings" json:"settings,omitempty"`

	// SubscriptionType categorises the subscription within a customer hierarchy (standalone, parent, inherited).
	SubscriptionType types.SubscriptionType `db:"subscription_type" json:"subscription_type"`

	// AutoInvoiceThreshold is the usage amount (in subscription currency) that triggers
	// an intermediate invoice. Overrides the plan-level threshold when set.
	// Nil means: inherit from the plan's threshold (which may also be nil = disabled).
	AutoInvoiceThreshold *decimal.Decimal `db:"auto_invoice_threshold" json:"auto_invoice_threshold,omitempty" swaggertype:"string"`

	// MarkupPercent is the percentage added to the plan's usage prices. Nil means no markup.
	MarkupPercent *decimal.Decimal `db:"markup_percent" json:"markup_percent,omitempty" swaggertype:"string"`

	// SyncedPriceSequence is the plan-price sequence up to which this
	// subscription's line items have been reconciled. Bumped by the
	// plan-price sync after a successful pass.
	SyncedPriceSequence int64 `db:"synced_price_sequence" json:"synced_price_sequence,omitempty" activity:"drop"`

	types.BaseModel
}

func (s *Subscription) GetLineItems() []*SubscriptionLineItem {
	if s == nil {
		return nil
	}

	return s.LineItems
}

// GetInvoicingCustomerID returns the invoicing customer ID if available, otherwise falls back to the subscription customer ID.
// This provides backward compatibility for subscriptions that don't have an invoicing customer ID set.
func (s *Subscription) GetInvoicingCustomerID() string {
	if s.InvoicingCustomerID != nil && *s.InvoicingCustomerID != "" {
		return *s.InvoicingCustomerID
	}
	return s.CustomerID
}

// HasMixedBillingPeriods returns true when the subscription's line items have more
// than one distinct BillingPeriod. Safe to call with nil/empty LineItems (returns false).
func (s *Subscription) HasMixedBillingPeriods() bool {
	return hasMixedBillingPeriods(s.LineItems)
}

// hasMixedBillingPeriods is a standalone helper usable before the subscription is persisted.
func hasMixedBillingPeriods(items []*SubscriptionLineItem) bool {
	if len(items) <= 1 {
		return false
	}
	first := items[0].BillingPeriod
	for _, item := range items[1:] {
		if item.BillingPeriod != first {
			return true
		}
	}
	return false
}

// HasCommitment returns true if the subscription has subscription-level commitment configured
// (commitment amount and overage factor both set and greater than zero/one).
func (s *Subscription) HasCommitment() bool {
	return s.CommitmentAmount != nil &&
		s.CommitmentAmount.GreaterThan(decimal.Zero) &&
		s.OverageFactor != nil &&
		s.OverageFactor.GreaterThan(decimal.NewFromInt(1))
}

// HasPositiveAutoInvoiceThreshold reports whether subscription-level mid-period
// auto invoice threshold billing is configured (> 0). Matches cron/repo eligibility.
func (s *Subscription) HasPositiveAutoInvoiceThreshold() bool {
	return s.AutoInvoiceThreshold != nil && s.AutoInvoiceThreshold.GreaterThan(decimal.Zero)
}

// SkipsInvoicing reports whether the subscription is invoiced outside Flexprice, so nothing is billed automatically.
func (s *Subscription) SkipsInvoicing() bool {
	return s.Settings != nil && s.Settings.SubscriptionConfig != nil && lo.FromPtr(s.Settings.SubscriptionConfig.SkipInvoicing)
}

func FromEntList(subs []*ent.Subscription) []*Subscription {
	return lo.Map(subs, func(sub *ent.Subscription, _ int) *Subscription {
		return GetSubscriptionFromEnt(sub)
	})
}

func GetSubscriptionFromEnt(sub *ent.Subscription) *Subscription {
	var lineItems []*SubscriptionLineItem
	if sub.Edges.LineItems != nil {
		lineItems = make([]*SubscriptionLineItem, len(sub.Edges.LineItems))
		for i, item := range sub.Edges.LineItems {
			lineItems[i] = SubscriptionLineItemFromEnt(item)
		}
	}

	var pauses []*SubscriptionPause
	if sub.Edges.Pauses != nil {
		pauses = SubscriptionPauseListFromEnt(sub.Edges.Pauses)
	}

	var phases []*SubscriptionPhase
	if sub.Edges.Phases != nil {
		phases = SubscriptionPhaseListFromEnt(sub.Edges.Phases)
	}

	var couponAssociations []*coupon_association.CouponAssociation
	if sub.Edges.CouponAssociations != nil {
		couponAssociations = coupon_association.FromEntList(sub.Edges.CouponAssociations)
	}

	paymentTermsType, paymentTermsDays := lo.FromPtr(sub.PaymentTerms).Parts()

	return &Subscription{
		ID:                     sub.ID,
		LookupKey:              sub.LookupKey,
		CustomerID:             sub.CustomerID,
		PlanID:                 sub.PlanID,
		SubscriptionStatus:     types.SubscriptionStatus(sub.SubscriptionStatus),
		Currency:               sub.Currency,
		BillingAnchor:          sub.BillingAnchor,
		StartDate:              sub.StartDate,
		EndDate:                sub.EndDate,
		CurrentPeriodStart:     sub.CurrentPeriodStart,
		CurrentPeriodEnd:       sub.CurrentPeriodEnd,
		ActivatedAt:            sub.ActivatedAt,
		CancelledAt:            sub.CancelledAt,
		CancelAt:               sub.CancelAt,
		CancelAtPeriodEnd:      sub.CancelAtPeriodEnd,
		TrialStart:             sub.TrialStart,
		TrialEnd:               sub.TrialEnd,
		BillingCadence:         types.BillingCadence(sub.BillingCadence),
		BillingPeriod:          types.BillingPeriod(sub.BillingPeriod),
		BillingPeriodCount:     sub.BillingPeriodCount,
		BillingCycle:           types.BillingCycle(sub.BillingCycle),
		Version:                sub.Version,
		Metadata:               sub.Metadata,
		EnvironmentID:          sub.EnvironmentID,
		PauseStatus:            types.PauseStatus(sub.PauseStatus),
		ActivePauseID:          sub.ActivePauseID,
		CommitmentAmount:       sub.CommitmentAmount,
		CommitmentDuration:     sub.CommitmentDuration,
		OverageFactor:          sub.OverageFactor,
		PaymentBehavior:        string(sub.PaymentBehavior),
		CollectionMethod:       string(sub.CollectionMethod),
		GatewayPaymentMethodID: lo.ToPtr(sub.GatewayPaymentMethodID),

		LineItems:            lineItems,
		CouponAssociations:   couponAssociations,
		Pauses:               pauses,
		Phases:               phases,
		Timezone:             sub.Timezone,
		ProrationBehavior:    types.ProrationBehavior(sub.ProrationBehavior),
		PricingMode:          sub.PricingMode.Default(),
		LineItemGrouping:     types.LineItemGrouping(sub.LineItemGrouping),
		EnableTrueUp:         sub.EnableTrueUp,
		InvoicingCustomerID:  sub.InvoicingCustomerID,
		ParentSubscriptionID: sub.ParentSubscriptionID,
		PaymentTerms:         sub.PaymentTerms,
		PaymentTermsType:     paymentTermsType,
		PaymentTermsDays:     paymentTermsDays,
		Settings:             sub.Settings,
		SubscriptionType:     types.SubscriptionType(sub.SubscriptionType),
		AutoInvoiceThreshold: sub.AutoInvoiceThreshold,
		MarkupPercent:        sub.MarkupPercent,
		SyncedPriceSequence:  sub.SyncedPriceSequence,
		BaseModel: types.BaseModel{
			TenantID:  sub.TenantID,
			Status:    types.Status(sub.Status),
			CreatedAt: sub.CreatedAt,
			CreatedBy: sub.CreatedBy,
			UpdatedAt: sub.UpdatedAt,
			UpdatedBy: sub.UpdatedBy,
		},
	}
}
