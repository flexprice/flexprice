package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/invopop/jsonschema"
	"github.com/samber/lo"
)

// SubscriptionType categorises a subscription within a customer hierarchy.
type SubscriptionType string

const (
	// SubscriptionTypeStandalone is a regular subscription with no hierarchy relationship.
	// No invoicing_customer_id or parent_subscription_id may be set.
	SubscriptionTypeStandalone SubscriptionType = "standalone"

	// SubscriptionTypeDelegatedInvoicing has its own line items but the invoice is raised against a
	// different customer (invoicing_customer_id is required; parent_subscription_id must be unset).
	SubscriptionTypeDelegatedInvoicing SubscriptionType = "delegated_invoicing"

	// SubscriptionTypeParent is the primary subscription that owns line items and aggregates
	// usage from child (inherited) subscriptions, and triggers clubbed invoices for grouped_invoicing children.
	SubscriptionTypeParent SubscriptionType = "parent"

	// SubscriptionTypeInherited is a skeleton subscription created for each child customer
	// in a hierarchy. It carries no line items; events are matched via the parent subscription.
	SubscriptionTypeInherited SubscriptionType = "inherited"

	// SubscriptionTypeGroupedInvoicing has its own line items and entitlements but its invoice
	// is clubbed into the parent's invoice. parent_subscription_id is required; invoicing_customer_id is optional.
	SubscriptionTypeGroupedInvoicing SubscriptionType = "grouped_invoicing"
)

var SubscriptionTypeValues = []SubscriptionType{
	SubscriptionTypeStandalone,
	SubscriptionTypeDelegatedInvoicing,
	SubscriptionTypeParent,
	SubscriptionTypeInherited,
	SubscriptionTypeGroupedInvoicing,
}

var SubscriptionTypesWithLineItems = []SubscriptionType{
	SubscriptionTypeStandalone,
	SubscriptionTypeDelegatedInvoicing,
	SubscriptionTypeParent,
	SubscriptionTypeGroupedInvoicing,
}

func (t SubscriptionType) String() string {
	return string(t)
}

func (t SubscriptionType) Validate() error {
	if t == "" {
		return nil
	}

	if !lo.Contains(SubscriptionTypeValues, t) {
		return ierr.NewError("invalid subscription type").
			WithHint("Subscription type must be one of: standalone, delegated_invoicing, parent, inherited, grouped_invoicing").
			WithReportableDetails(map[string]any{
				"subscription_type": t,
				"allowed_values":    SubscriptionTypeValues,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SubscriptionLineItemEntityType is the type of the source of a subscription line item
// It is optional and can be used to differentiate between plan and addon line items
type SubscriptionLineItemEntityType string

const (
	SubscriptionLineItemEntityTypePlan         SubscriptionLineItemEntityType = "plan"
	SubscriptionLineItemEntityTypeAddon        SubscriptionLineItemEntityType = "addon"
	SubscriptionLineItemEntityTypeSubscription SubscriptionLineItemEntityType = "subscription"
)

// SubscriptionLineItemMetadataKeyPredecessorID is stored on a successor line item
// created by an update so cancellation can restore only that predecessor.
const SubscriptionLineItemMetadataKeyPredecessorID = "predecessor_line_item_id"

// SubscriptionLineItemMetadataKeySuccessorID is stored on a predecessor so delete
// can reject a line that still has a later scheduled version.
const SubscriptionLineItemMetadataKeySuccessorID = "successor_line_item_id"

// SubscriptionStatus is the status of a subscription
// For now taking inspiration from Stripe's subscription statuses
// https://stripe.com/docs/api/subscriptions/object#subscription_object-status
type SubscriptionStatus string

const (
	SubscriptionStatusActive     SubscriptionStatus = "active"
	SubscriptionStatusPaused     SubscriptionStatus = "paused"
	SubscriptionStatusCancelled  SubscriptionStatus = "cancelled"
	SubscriptionStatusIncomplete SubscriptionStatus = "incomplete"
	SubscriptionStatusTrialing   SubscriptionStatus = "trialing"
	SubscriptionStatusDraft      SubscriptionStatus = "draft"
)

func (s SubscriptionStatus) String() string {
	return string(s)
}

// AllSubscriptionStatuses is every status a subscription can hold. Pass it on a
// filter to opt out of the repository's default narrowing to active.
func AllSubscriptionStatuses() []SubscriptionStatus {
	return []SubscriptionStatus{
		SubscriptionStatusActive,
		SubscriptionStatusPaused,
		SubscriptionStatusCancelled,
		SubscriptionStatusIncomplete,
		SubscriptionStatusTrialing,
		SubscriptionStatusDraft,
	}
}

// BillableSubscriptionStatuses are the statuses change_plan counts; others are ignored.
func BillableSubscriptionStatuses() []SubscriptionStatus {
	return []SubscriptionStatus{
		SubscriptionStatusActive,
		SubscriptionStatusTrialing,
		SubscriptionStatusPaused,
		SubscriptionStatusIncomplete,
	}
}

func (s SubscriptionStatus) Validate() error {
	allowed := AllSubscriptionStatuses()

	if s != "" && !lo.Contains(allowed, s) {
		return ierr.NewError("invalid subscription status").
			WithHint("Invalid subscription status").
			WithReportableDetails(map[string]any{
				"status":         s,
				"allowed_status": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PaymentBehavior determines how subscription payments are handled
type PaymentBehavior string

const (
	// PaymentBehaviorAllowIncomplete - Immediately attempts payment. If fails, subscription becomes incomplete
	PaymentBehaviorAllowIncomplete PaymentBehavior = "allow_incomplete"

	// PaymentBehaviorDefaultIncomplete - Always creates incomplete subscription if payment required
	PaymentBehaviorDefaultIncomplete PaymentBehavior = "default_incomplete"

	// PaymentBehaviorErrorIfIncomplete - Fails subscription creation if payment fails
	PaymentBehaviorErrorIfIncomplete PaymentBehavior = "error_if_incomplete"

	// PaymentBehaviorDefaultActive - Creates active subscription without payment attempt
	PaymentBehaviorDefaultActive PaymentBehavior = "default_active"
)

func (p PaymentBehavior) String() string {
	return string(p)
}

// CancellationReasonPaymentOverdue is set by auto-cancellation when an invoice stays unpaid past due date + grace.
const CancellationReasonPaymentOverdue = "payment_overdue"

// CancellationReasonPauseExpired is set when a paused subscription is not resumed before its auto-cancel time.
const CancellationReasonPauseExpired = "pause_expired"

// IncompletePaymentBehaviors returns the behaviors that gate a subscription on invoice payment.
func IncompletePaymentBehaviors() []PaymentBehavior {
	return []PaymentBehavior{
		PaymentBehaviorAllowIncomplete,
		PaymentBehaviorDefaultIncomplete,
		PaymentBehaviorErrorIfIncomplete,
	}
}

// IsIncompleteType reports whether the behavior gates the subscription on invoice payment.
func (p PaymentBehavior) IsIncompleteType() bool {
	return lo.Contains(IncompletePaymentBehaviors(), p)
}

func (p PaymentBehavior) Validate() error {
	allowed := []PaymentBehavior{
		PaymentBehaviorAllowIncomplete,
		PaymentBehaviorDefaultIncomplete,
		PaymentBehaviorErrorIfIncomplete,
		PaymentBehaviorDefaultActive,
	}

	if p != "" && !lo.Contains(allowed, p) {
		return ierr.NewError("invalid payment behavior").
			WithHint("Invalid payment behavior").
			WithReportableDetails(map[string]any{
				"payment_behavior": p,
				"allowed_values":   allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// CollectionMethod determines how invoices are collected for subscriptions
type CollectionMethod string

const (
	// CollectionMethodChargeAutomatically - Automatically charge payment method
	CollectionMethodChargeAutomatically CollectionMethod = "charge_automatically"

	// CollectionMethodSendInvoice - Send invoice to customer for manual payment
	CollectionMethodSendInvoice CollectionMethod = "send_invoice"
)

var CollectionMethodValues = []CollectionMethod{
	CollectionMethodChargeAutomatically,
	CollectionMethodSendInvoice,
}

func (CollectionMethod) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Enum: enumValues(CollectionMethodValues)}
}

func (c CollectionMethod) String() string {
	return string(c)
}

func (c CollectionMethod) Validate() error {
	allowed := CollectionMethodValues

	if c != "" && !lo.Contains(allowed, c) {
		return ierr.NewError("invalid collection method").
			WithHint("Invalid collection method").
			WithReportableDetails(map[string]any{
				"collection_method": c,
				"allowed_values":    allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// LineItemGrouping controls how many invoice line items a charge produces when its
// cadence is shorter than the subscription's. Presentation only: charges are always
// computed per charge period, so the total is the same under either value.
type LineItemGrouping string

const (
	// LineItemGroupingPerChargePeriod - one line item per charge period (monthly price on a quarterly sub bills as 3 rows)
	LineItemGroupingPerChargePeriod LineItemGrouping = "per_charge_period"

	// LineItemGroupingPerBillingPeriod - those rows collapsed into one spanning the billing period
	LineItemGroupingPerBillingPeriod LineItemGrouping = "per_billing_period"
)

func (g LineItemGrouping) String() string {
	return string(g)
}

func (g LineItemGrouping) Validate() error {
	allowed := []LineItemGrouping{
		LineItemGroupingPerChargePeriod,
		LineItemGroupingPerBillingPeriod,
	}

	if g != "" && !lo.Contains(allowed, g) {
		return ierr.NewError("invalid line item grouping").
			WithHint("Invalid line item grouping").
			WithReportableDetails(map[string]any{
				"line_item_grouping": g,
				"allowed_values":     allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// Default resolves an unset value to the fan-out behavior that predates this setting.
func (g LineItemGrouping) Default() LineItemGrouping {
	if g == "" {
		return LineItemGroupingPerChargePeriod
	}
	return g
}

func (g LineItemGrouping) MergesIntoBillingPeriod() bool {
	return g.Default() == LineItemGroupingPerBillingPeriod
}

// PauseStatus represents the pause state of a subscription
type PauseStatus string

const (
	// PauseStatusNone indicates the subscription is not paused
	PauseStatusNone PauseStatus = "none"

	// PauseStatusActive indicates the subscription is currently paused
	PauseStatusActive PauseStatus = "active"

	// PauseStatusScheduled indicates the subscription is scheduled to be paused
	PauseStatusScheduled PauseStatus = "scheduled"

	// PauseStatusCompleted indicates the pause has been completed (subscription resumed)
	PauseStatusCompleted PauseStatus = "completed"

	// PauseStatusCancelled indicates the pause was cancelled
	PauseStatusCancelled PauseStatus = "cancelled"
)

func (s PauseStatus) String() string {
	return string(s)
}

func (s PauseStatus) Validate() error {
	allowed := []PauseStatus{
		PauseStatusNone,
		PauseStatusActive,
		PauseStatusScheduled,
		PauseStatusCompleted,
		PauseStatusCancelled,
	}

	if s != "" && !lo.Contains(allowed, s) {
		return ierr.NewError("invalid pause status").
			WithHint("Invalid pause status").
			WithReportableDetails(map[string]any{
				"status":         s,
				"allowed_status": allowed,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// SubscriptionFilter represents filters for subscription queries
type SubscriptionFilter struct {
	HasSubscriptionGrant bool                    `json:"-" form:"-"`
	AddonID              string                  `json:"-" form:"-"`
	PricingMode          SubscriptionPricingMode `json:"-" form:"-"`
	PriceCurrency        string                  `json:"-" form:"-"`
	PricePeriodCount     int                     `json:"-" form:"-"`

	*QueryFilter
	*TimeRangeFilter

	// ParentSubscriptionIDs filters by parent subscription IDs
	ParentSubscriptionIDs []string `json:"parent_subscription_ids,omitempty" form:"parent_subscription_ids"`

	Filters []*FilterCondition `json:"filters,omitempty" form:"filters" validate:"omitempty"`
	Sort    []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`

	SubscriptionIDs []string `json:"subscription_ids,omitempty" form:"subscription_ids"`
	// CustomerID filters by customer ID
	CustomerID string `json:"customer_id,omitempty" form:"customer_id"`

	// CustomerIDs filters by customer IDs
	CustomerIDs []string `json:"customer_ids,omitempty" form:"customer_ids"`

	// ExternalCustomerID filters by external customer ID
	ExternalCustomerID string `json:"external_customer_id,omitempty" form:"external_customer_id"`
	// InvoicingCustomerIDs filters by invoicing customer ID
	InvoicingCustomerIDs []string `json:"invoicing_customer_ids,omitempty" form:"invoicing_customer_ids"`
	// PlanID filters by plan ID
	PlanID string `json:"plan_id,omitempty" form:"plan_id"`

	// IDAfter keeps subscriptions whose ID sorts after it. With Sort "id" it pages by key, which reads each row once
	// where an offset re-reads every row before the page.
	IDAfter string `json:"-" form:"-"`
	// SubscriptionStatus filters by subscription status
	SubscriptionStatus []SubscriptionStatus `json:"subscription_status,omitempty" form:"subscription_status"`
	// BillingCadence filters by billing cadence
	BillingCadence []BillingCadence `json:"billing_cadence,omitempty" form:"billing_cadence"`
	// BillingPeriod filters by billing period
	BillingPeriod []BillingPeriod `json:"billing_period,omitempty" form:"billing_period"`
	// SubscriptionStatusNotIn filters by subscription status not in the list
	SubscriptionStatusNotIn []SubscriptionStatus `json:"-"`
	// ActiveAt filters subscriptions that are active at the given time
	ActiveAt *time.Time `json:"active_at,omitempty" form:"active_at"`

	// EffectiveDateForUpdate selects subscriptions that need a billing-period pass on or before this time:
	// current_period_end <= date OR (cancel_at IS NOT NULL AND cancel_at <= date).
	// When nil, period/cancel cutoff logic is not applied by this field (see TimeRangeFilter for legacy period-end filtering).
	EffectiveDateForUpdate *time.Time `json:"effective_date_for_update,omitempty" form:"effective_date_for_update"`
	// TrialEndDueLTE, when set, restricts to subscriptions with trial_end not nil and trial_end <= trial_end_due_lte.
	// Use with subscription_status trialing for trial-end cron processing.
	TrialEndDueLTE *time.Time `json:"trial_end_due_lte,omitempty" form:"trial_end_due_lte"`
	// SubscriptionType filters by subscription type
	SubscriptionTypes []SubscriptionType `json:"subscription_type,omitempty" form:"subscription_type"`

	// WithLineItems includes line items in the response.
	//
	// Deprecated: use expand="subscription_line_items" instead. Retained for
	// backwards compatibility and for internal callers that need to force-disable
	// line item loading (set to false). The service layer ORs this with the
	// expand check before invoking the repository.
	WithLineItems bool `json:"with_line_items,omitempty" form:"with_line_items"`

	// WithCouponAssociations eager-loads coupon associations and their coupons.
	//
	// Kept separate from WithLineItems because the coupon_associations table has no
	// index leading with subscription_id, so Ent's edge load degrades to a full table
	// scan. Only set it when the response actually surfaces the associations; the
	// service layer back-fills it from expand="coupon_associations".
	WithCouponAssociations bool `json:"with_coupon_associations,omitempty" form:"with_coupon_associations"`
}

// NewSubscriptionFilter creates a new SubscriptionFilter with default values
func NewSubscriptionFilter() *SubscriptionFilter {
	return &SubscriptionFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitSubscriptionFilter creates a new SubscriptionFilter with no pagination limits
func NewNoLimitSubscriptionFilter() *SubscriptionFilter {
	return &SubscriptionFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the subscription filter
func (f SubscriptionFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}

	if f.TimeRangeFilter != nil {
		if err := f.TimeRangeFilter.Validate(); err != nil {
			return err
		}
	}

	// Validate subscription status values
	for _, status := range f.SubscriptionStatus {
		if err := status.Validate(); err != nil {
			return err
		}
	}

	// Validate billing cadence values
	for _, cadence := range f.BillingCadence {
		if err := cadence.Validate(); err != nil {
			return err
		}
	}

	// Validate billing period values
	for _, period := range f.BillingPeriod {
		if err := period.Validate(); err != nil {
			return err
		}
	}

	// Validate subscription type values
	for _, subscriptionType := range f.SubscriptionTypes {
		if err := subscriptionType.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// GetLimit implements BaseFilter interface
func (f *SubscriptionFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *SubscriptionFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort implements BaseFilter interface
func (f *SubscriptionFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *SubscriptionFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// GetStatus implements BaseFilter interface
func (f *SubscriptionFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetExpand implements BaseFilter interface
func (f *SubscriptionFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *SubscriptionFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// SubscriptionChangeType defines the type of subscription change
type SubscriptionChangeType string

const (
	SubscriptionChangeTypeUpgrade   SubscriptionChangeType = "upgrade"
	SubscriptionChangeTypeDowngrade SubscriptionChangeType = "downgrade"
	SubscriptionChangeTypeLateral   SubscriptionChangeType = "lateral"
)

var SubscriptionChangeTypeValues = []SubscriptionChangeType{
	SubscriptionChangeTypeUpgrade,
	SubscriptionChangeTypeDowngrade,
	SubscriptionChangeTypeLateral,
}

func (s SubscriptionChangeType) String() string {
	return string(s)
}

func (s SubscriptionChangeType) Validate() error {
	if s != "" && !lo.Contains(SubscriptionChangeTypeValues, s) {
		return ierr.NewError("invalid subscription change type").
			WithHint("Subscription change type must be upgrade, downgrade, or lateral").
			WithReportableDetails(map[string]any{
				"allowed_values": SubscriptionChangeTypeValues,
				"provided_value": s,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SubscriptionScheduleChangeType represents the type of subscription schedule change
type SubscriptionScheduleChangeType string

const (
	SubscriptionScheduleChangeTypeMarkupChange SubscriptionScheduleChangeType = "markup_change"
	SubscriptionScheduleChangeTypePlanChange   SubscriptionScheduleChangeType = "plan_change"
	SubscriptionScheduleChangeTypeCancellation SubscriptionScheduleChangeType = "cancellation"
)

var SubscriptionScheduleChangeTypeValues = []SubscriptionScheduleChangeType{
	SubscriptionScheduleChangeTypePlanChange,
	SubscriptionScheduleChangeTypeMarkupChange,
	SubscriptionScheduleChangeTypeCancellation,
}

func (s SubscriptionScheduleChangeType) String() string {
	return string(s)
}

func (s SubscriptionScheduleChangeType) Validate() error {
	if s != "" && !lo.Contains(SubscriptionScheduleChangeTypeValues, s) {
		return ierr.NewError("invalid subscription schedule change type").
			WithHint("Subscription schedule change type must be plan_change, markup_change or cancellation").
			WithReportableDetails(map[string]any{
				"allowed_values": SubscriptionScheduleChangeTypeValues,
				"provided_value": s,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ScheduleStatus represents the status of a schedule
type ScheduleStatus string

const (
	ScheduleStatusPending   ScheduleStatus = "pending"
	ScheduleStatusExecuting ScheduleStatus = "executing"
	ScheduleStatusExecuted  ScheduleStatus = "executed"
	ScheduleStatusCancelled ScheduleStatus = "cancelled"
	ScheduleStatusFailed    ScheduleStatus = "failed"
)

var ScheduleStatusValues = []ScheduleStatus{
	ScheduleStatusPending,
	ScheduleStatusExecuting,
	ScheduleStatusExecuted,
	ScheduleStatusCancelled,
	ScheduleStatusFailed,
}

func (s ScheduleStatus) String() string {
	return string(s)
}

func (s ScheduleStatus) Validate() error {
	if s != "" && !lo.Contains(ScheduleStatusValues, s) {
		return ierr.NewError("invalid schedule status").
			WithHint("Schedule status must be pending, executing, executed, cancelled, or failed").
			WithReportableDetails(map[string]any{
				"allowed_values": ScheduleStatusValues,
				"provided_value": s,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ScheduleType determines when subscription changes take effect (change_at parameter)
type ScheduleType string

const (
	ScheduleTypeImmediate ScheduleType = "immediate"
	ScheduleTypePeriodEnd ScheduleType = "end_of_period"
)

var ScheduleTypeValues = []ScheduleType{
	ScheduleTypeImmediate,
	ScheduleTypePeriodEnd,
}

func (ScheduleType) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Enum: enumValues(ScheduleTypeValues)}
}

func (s ScheduleType) String() string {
	return string(s)
}

func (s ScheduleType) Validate() error {
	if s == "" {
		return ierr.NewError("schedule type cannot be empty string").
			WithHint("Schedule type must be 'immediate', 'end_of_period'").
			Mark(ierr.ErrValidation)
	}

	if !lo.Contains(ScheduleTypeValues, s) {
		return ierr.NewError("invalid schedule type").
			WithHint("Schedule type must be 'immediate', 'end_of_period'").
			WithReportableDetails(map[string]any{
				"allowed_values": ScheduleTypeValues,
				"provided_value": s,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SubscriptionScheduleFilter represents filters for querying subscription schedules
type SubscriptionScheduleFilter struct {
	*QueryFilter
	*TimeRangeFilter

	// ScheduleIDs filters by schedule IDs
	ScheduleIDs []string `json:"schedule_ids,omitempty" form:"schedule_ids"`

	// SubscriptionIDs filters by subscription IDs
	SubscriptionIDs []string `json:"subscription_ids,omitempty" form:"subscription_ids"`

	// ScheduleType filters by schedule change type
	ScheduleType []SubscriptionScheduleChangeType `json:"schedule_type,omitempty" form:"schedule_type"`

	// Status filters by schedule status
	ScheduleStatus []ScheduleStatus `json:"schedule_status,omitempty" form:"schedule_status"`

	// ScheduledAtStart filters schedules with scheduled_at after this date
	ScheduledAtStart *time.Time `json:"scheduled_at_start,omitempty" form:"scheduled_at_start"`

	// ScheduledAtEnd filters schedules with scheduled_at before this date
	ScheduledAtEnd *time.Time `json:"scheduled_at_end,omitempty" form:"scheduled_at_end"`

	// PendingOnly filters to only pending schedules
	PendingOnly bool `json:"pending_only,omitempty" form:"pending_only"`
}

// NewSubscriptionScheduleFilter creates a new SubscriptionScheduleFilter with default values
func NewSubscriptionScheduleFilter() *SubscriptionScheduleFilter {
	return &SubscriptionScheduleFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// Validate validates the subscription schedule filter
func (f SubscriptionScheduleFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}

	if f.TimeRangeFilter != nil {
		if err := f.TimeRangeFilter.Validate(); err != nil {
			return err
		}
	}

	// Validate schedule types
	for _, scheduleType := range f.ScheduleType {
		if err := scheduleType.Validate(); err != nil {
			return err
		}
	}

	// Validate schedule statuses
	for _, status := range f.ScheduleStatus {
		if err := status.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// UsageSource indicates the caller context for GetMeterUsageBySubscription.
// When InvoiceCreation, queries use FINAL for correct ReplacingMergeTree deduplication.
// When Analytics or empty, FINAL is omitted for performance.
const (
	UsageSourceInvoiceCreation UsageSource = "invoice_creation"
	UsageSourceAnalytics       UsageSource = "analytics"
	UsageSourcePreview         UsageSource = "preview"
	UsageSourceAPI             UsageSource = "api"
	UsageSourceWallet          UsageSource = "wallet"
)

// UsageSource is the type for usage query source.
type UsageSource string

// UseFinal returns true when the source requires FINAL in ClickHouse feature_usage queries.
func (s UsageSource) UseFinal() bool {
	return s == UsageSourceInvoiceCreation
}

// SubscriptionPricingMode selects the line source for the life of a subscription.
type SubscriptionPricingMode string

const (
	SubscriptionPricingManual SubscriptionPricingMode = "manual"
	SubscriptionPricingLatest SubscriptionPricingMode = "latest"
)

func (m SubscriptionPricingMode) Default() SubscriptionPricingMode {
	if m == "" {
		return SubscriptionPricingManual
	}
	return m
}

func (m SubscriptionPricingMode) Validate() error {
	switch m.Default() {
	case SubscriptionPricingManual, SubscriptionPricingLatest:
		return nil
	default:
		return ierr.NewError("invalid pricing mode").
			WithHint("Choose manual or latest.").
			Mark(ierr.ErrValidation)
	}
}

// ManualPricingFeature identifies a change that needs subscription-owned charges.
type ManualPricingFeature string

const (
	ManualPriceSelection ManualPricingFeature = "selecting specific plan prices or mixing recurring billing periods"
	ManualBackdatedPrice ManualPricingFeature = "backdating plan prices"
	ManualLineChanges    ManualPricingFeature = "line item changes, overrides and seat quantities"
	ManualLineCoupons    ManualPricingFeature = "line item coupons"
	ManualCommitments    ManualPricingFeature = "commitments"
	ManualDrafts         ManualPricingFeature = "creating, editing or activating drafts outside checkout"
	ManualTermCheckout   ManualPricingFeature = "checkout with a future start or fixed end date"
	ManualMonetaryGrants ManualPricingFeature = "subscription-wide monetary entitlement grants"
	ManualTrials         ManualPricingFeature = "trials"
	ManualPhases         ManualPricingFeature = "subscription phases"
	ManualAddons         ManualPricingFeature = "add-ons"
	ManualHierarchy      ManualPricingFeature = "inheritance and grouped invoicing"
	ManualPlanChanges    ManualPricingFeature = "plan changes"
	ManualPause          ManualPricingFeature = "pausing a subscription"
	ManualProration      ManualPricingFeature = "changing proration"
	ManualThresholds     ManualPricingFeature = "automatic invoice thresholds"
)

// Validate limits the pricing error hint to known operations.
func (f ManualPricingFeature) Validate() error {
	switch f {
	case ManualPriceSelection, ManualBackdatedPrice,
		ManualLineChanges, ManualLineCoupons, ManualCommitments, ManualTrials, ManualPhases,
		ManualAddons, ManualHierarchy, ManualPlanChanges, ManualPause, ManualProration, ManualThresholds,
		ManualDrafts, ManualTermCheckout, ManualMonetaryGrants:
		return nil
	default:
		return ierr.NewError("unknown manual pricing feature").Mark(ierr.ErrValidation)
	}
}

// ValidateRequestedStatus checks explicit status changes. Checkout owns its internal draft.
func (m SubscriptionPricingMode) ValidateRequestedStatus(status SubscriptionStatus) error {
	switch status {
	case SubscriptionStatusDraft:
		return m.RequireManual(ManualDrafts)
	case SubscriptionStatusPaused:
		return m.RequireManual(ManualPause)
	case SubscriptionStatusTrialing:
		return m.RequireManual(ManualTrials)
	default:
		return m.Validate()
	}
}

// RequireManual is the pricing policy shared by creation, preview, execution and replay.
func (m SubscriptionPricingMode) RequireManual(feature ManualPricingFeature) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if err := feature.Validate(); err != nil {
		return err
	}
	if m.Default() == SubscriptionPricingManual {
		return nil
	}
	err := ierr.NewError("subscription follows plan prices").
		WithReportableDetails(map[string]any{"feature": feature})
	switch feature {
	case ManualBackdatedPrice:
		return err.WithHint("Latest subscriptions use this rate. Omit the effective date to publish now or schedule a future change.").Mark(ierr.ErrValidation)
	default:
		return err.WithHintf("Use manual pricing for %s.", feature).Mark(ierr.ErrValidation)
	}
}
