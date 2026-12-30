package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/invopop/jsonschema"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// BillingModel is the billing model for the price ex FLAT_FEE, PACKAGE, TIERED
type BillingModel string

// BillingPeriod is the billing period for the price ex MONTHLY, ANNUAL, WEEKLY, DAILY
type BillingPeriod string

// BillingCadence is the billing cadence for the price ex RECURRING, ONETIME
type BillingCadence string

// BillingTier when Billing model is TIERED defines how to
// calculate the price for a given quantity
type BillingTier string

// PriceType is the type of the price ex USAGE, FIXED
type PriceType string

// PriceScope indicates whether a price is at the plan level or subscription level
type PriceScope string

// PriceEntityType is the type of the entity that the price is associated with
// i.e. PLAN, SUBSCRIPTION, ADDON, PRICE
// If price is created for plan then it will have PLAN as entity type with entity id as plan id
// If prices is create for subscription then it will have SUBSCRIPTION as entity type with enitiy id as subscription id
// If prices is create for addon then it will have ADDON as entity type with enitiy id as addon id
// If prices is create for price overrides in subscription creation	 then it will have PRICE as entity type with enitiy id as price id
type PriceEntityType string

const (
	PRICE_ENTITY_TYPE_PLAN         PriceEntityType = "PLAN"
	PRICE_ENTITY_TYPE_SUBSCRIPTION PriceEntityType = "SUBSCRIPTION"
	PRICE_ENTITY_TYPE_ADDON        PriceEntityType = "ADDON"
	PRICE_ENTITY_TYPE_PRICE        PriceEntityType = "PRICE"
	PRICE_ENTITY_TYPE_COSTSHEET    PriceEntityType = "COSTSHEET"
)

func (p PriceEntityType) Validate() error {
	allowed := []PriceEntityType{
		PRICE_ENTITY_TYPE_PLAN,
		PRICE_ENTITY_TYPE_SUBSCRIPTION,
		PRICE_ENTITY_TYPE_ADDON,
		PRICE_ENTITY_TYPE_PRICE,
		PRICE_ENTITY_TYPE_COSTSHEET,
	}
	if p != "" && !lo.Contains(allowed, p) {
		return ierr.NewError("invalid price entity type").
			WithHint("Invalid price entity type").
			WithReportableDetails(map[string]interface{}{
				"price_entity_type": p,
				"allowed":           allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PriceUnitType is the type of the price unit ex FIAT, CUSTOM
type PriceUnitType string

const (
	PRICE_UNIT_TYPE_FIAT   PriceUnitType = "FIAT"
	PRICE_UNIT_TYPE_CUSTOM PriceUnitType = "CUSTOM"
)

func (p PriceUnitType) Validate() error {
	allowed := []PriceUnitType{
		PRICE_UNIT_TYPE_FIAT,
		PRICE_UNIT_TYPE_CUSTOM,
	}
	if !lo.Contains(allowed, p) {
		return ierr.NewError("invalid price unit type").
			WithHint("Invalid price unit type").
			WithReportableDetails(map[string]interface{}{
				"price_unit_type": p,
				"allowed":         allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (p PriceUnitType) String() string {
	return string(p)
}

// Additional types needed for JSON fields
type PriceTier struct {
	// up_to is the quantity up to which this tier applies. It is null for the last tier.
	// IMPORTANT: Tier boundaries are INCLUSIVE.
	// - If up_to is 1000, then quantity less than or equal to 1000 belongs to this tier
	// - This behavior is consistent across both VOLUME and SLAB tier modes
	UpTo *uint64 `json:"up_to"`

	// unit_amount is the amount per unit for the given tier
	UnitAmount decimal.Decimal `json:"unit_amount"`

	// flat_amount is the flat amount for the given tier (optional)
	// Applied on top of unit_amount*quantity. Useful for cases like "2.7$ + 5c"
	FlatAmount *decimal.Decimal `json:"flat_amount,omitempty"`

	// transform_quantity bills unit_amount per package of divide_by units; round defaults to up
	TransformQuantity *TransformQuantity `json:"transform_quantity,omitempty"`
}

type TransformQuantity struct {
	DivideBy int       `json:"divide_by,omitempty"`
	Round    RoundType `json:"round,omitempty"`
}

func (t *TransformQuantity) Validate() error {
	if t == nil {
		return nil
	}

	if t.DivideBy < 1 {
		return ierr.NewError("transform_quantity.divide_by must be greater than or equal to 1").
			WithHint("Transform quantity divide by must be greater than or equal to 1").
			WithReportableDetails(map[string]interface{}{
				"divide_by": t.DivideBy,
			}).
			Mark(ierr.ErrValidation)
	}
	if err := t.Round.Validate(); err != nil {
		return err
	}
	return nil
}

type RoundType string

const (
	// ROUND_UP rounds to the ceiling value ex 1.99 -> 2.00
	ROUND_UP RoundType = "up"
	// ROUND_DOWN rounds to the floor value ex 1.99 -> 1.00
	ROUND_DOWN RoundType = "down"
)

func (r RoundType) Validate() error {
	allowed := []RoundType{
		ROUND_UP,
		ROUND_DOWN,
	}
	if r != "" && !lo.Contains(allowed, r) {
		return ierr.NewError("invalid rounding type").
			WithHint("Invalid rounding type").
			WithReportableDetails(map[string]interface{}{
				"round_type": r,
				"allowed":    allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

const (
	PRICE_TYPE_USAGE PriceType = "USAGE"
	PRICE_TYPE_FIXED PriceType = "FIXED"

	// Price scope constants
	PRICE_SCOPE_PLAN         PriceScope = "PLAN"
	PRICE_SCOPE_SUBSCRIPTION PriceScope = "SUBSCRIPTION"

	// Billing model for a flat fee per unit
	BILLING_MODEL_FLAT_FEE BillingModel = "FLAT_FEE"

	// Billing model for a package of units ex 1000 emails for $100
	BILLING_MODEL_PACKAGE BillingModel = "PACKAGE"

	// Billing model for a tiered pricing model
	// ex 1-100 emails for $100, 101-1000 emails for $90
	BILLING_MODEL_TIERED BillingModel = "TIERED"

	BILLING_PERIOD_MONTHLY   BillingPeriod = "MONTHLY"
	BILLING_PERIOD_ANNUAL    BillingPeriod = "ANNUAL"
	BILLING_PERIOD_WEEKLY    BillingPeriod = "WEEKLY"
	BILLING_PERIOD_DAILY     BillingPeriod = "DAILY"
	BILLING_PERIOD_QUARTER   BillingPeriod = "QUARTERLY"
	BILLING_PERIOD_HALF_YEAR BillingPeriod = "HALF_YEARLY"
	BILLING_PERIOD_ONETIME   BillingPeriod = "ONETIME"

	BILLING_CADENCE_RECURRING BillingCadence = "RECURRING"
	// BILLING_CADENCE_ONETIME was removed — use BILLING_PERIOD_ONETIME instead

	// BILLING_TIER_VOLUME means all units price based on final tier reached.
	// Tier boundaries are INCLUSIVE: if up_to is 1000, quantity 1000 belongs to this tier
	BILLING_TIER_VOLUME BillingTier = "VOLUME"

	// BILLING_TIER_SLAB means Tiers apply progressively as quantity increases
	// Tier boundaries are INCLUSIVE: if up_to is 1000, quantity 1000 belongs to this tier
	BILLING_TIER_SLAB BillingTier = "SLAB"

	// MAX_BILLING_AMOUNT is the maximum allowed billing amount (as a safeguard)
	MAX_BILLING_AMOUNT = 1000000000000 // 1 trillion

	// DEFAULT_FLOATING_PRECISION is the default floating point precision
	DEFAULT_FLOATING_PRECISION = 2

	// DEFAULT_BATCH_SIZE is the default batch size for fetching subscriptions
	DEFAULT_BATCH_SIZE = 100

	daysPerYear      = 365
	weeksPerYear     = 52
	monthsPerYear    = 12
	quartersPerYear  = 4
	halfYearsPerYear = 2
)

func (b BillingModel) Validate() error {
	allowed := []BillingModel{
		BILLING_MODEL_FLAT_FEE,
		BILLING_MODEL_PACKAGE,
		BILLING_MODEL_TIERED,
	}
	if b != "" && !lo.Contains(allowed, b) {
		return ierr.NewError("invalid billing model").
			WithHint("Invalid billing model").
			WithReportableDetails(map[string]interface{}{
				"billing_model": b,
				"allowed":       allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (b BillingCadence) Validate() error {
	allowed := []BillingCadence{
		BILLING_CADENCE_RECURRING,
	}
	if b != "" && !lo.Contains(allowed, b) {
		return ierr.NewError("invalid billing cadence").
			WithHint("Invalid billing cadence — only RECURRING is supported").
			WithReportableDetails(map[string]interface{}{
				"billing_cadence": b,
				"allowed":         allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

var BillingPeriodValues = []BillingPeriod{
	BILLING_PERIOD_MONTHLY,
	BILLING_PERIOD_ANNUAL,
	BILLING_PERIOD_WEEKLY,
	BILLING_PERIOD_DAILY,
	BILLING_PERIOD_QUARTER,
	BILLING_PERIOD_HALF_YEAR,
	BILLING_PERIOD_ONETIME,
}

// SubscriptionBillingPeriodValues leaves out ONETIME, which a subscription can't use.
var SubscriptionBillingPeriodValues = lo.Without(BillingPeriodValues, BILLING_PERIOD_ONETIME)

func (BillingPeriod) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Enum: enumValues(BillingPeriodValues)}
}

func (b BillingPeriod) Validate() error {
	if b == "" {
		return nil
	}

	if !lo.Contains(BillingPeriodValues, b) {
		return ierr.NewError("invalid billing period").
			WithHint("Invalid billing period").
			WithReportableDetails(map[string]interface{}{
				"billing_period": b,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (b BillingPeriod) String() string {
	return string(b)
}

// PeriodsPerYear returns the number of billing periods in a year, or 0 for one-time/unknown periods.
// e.g. MONTHLY → 12, QUARTERLY → 4, DAILY → 365, ONETIME → 0.
func (b BillingPeriod) PeriodsPerYear() decimal.Decimal {
	switch b {
	case BILLING_PERIOD_DAILY:
		return decimal.NewFromInt(daysPerYear)
	case BILLING_PERIOD_WEEKLY:
		return decimal.NewFromInt(weeksPerYear)
	case BILLING_PERIOD_MONTHLY:
		return decimal.NewFromInt(monthsPerYear)
	case BILLING_PERIOD_QUARTER:
		return decimal.NewFromInt(quartersPerYear)
	case BILLING_PERIOD_HALF_YEAR:
		return decimal.NewFromInt(halfYearsPerYear)
	case BILLING_PERIOD_ANNUAL:
		return decimal.NewFromInt(1)
	default:
		return decimal.Zero
	}
}

// Annualize converts a per-cadence amount into an annualized rate using period and count.
// e.g. Annualize(100, MONTHLY, 1) → 1200; Annualize(300, MONTHLY, 3) → 1200.
func Annualize(amount decimal.Decimal, period BillingPeriod, count int) decimal.Decimal {
	periods := period.PeriodsPerYear()
	if periods.IsZero() || amount.IsZero() {
		return decimal.Zero
	}
	annual := amount.Mul(periods)
	if count > 1 {
		return annual.Div(decimal.NewFromInt(int64(count)))
	}
	return annual
}

// BillingPeriodOrder returns a numeric ordering for BillingPeriod (smaller = shorter cadence).
// DAILY=1, WEEKLY=2, MONTHLY=3, QUARTERLY=4, HALF_YEARLY=5, ANNUAL=6. Unknown/empty returns 0.
func BillingPeriodOrder(b BillingPeriod) int {
	switch b {
	case BILLING_PERIOD_DAILY:
		return 1
	case BILLING_PERIOD_WEEKLY:
		return 2
	case BILLING_PERIOD_MONTHLY:
		return 3
	case BILLING_PERIOD_QUARTER:
		return 4
	case BILLING_PERIOD_HALF_YEAR:
		return 5
	case BILLING_PERIOD_ANNUAL:
		return 6
	case BILLING_PERIOD_ONETIME:
		return -1
	default:
		return 0
	}
}

// IsLongerCadence reports whether the item cadence is longer than the subscription's. Month-based
// cadences compare effective months; daily and weekly fall back to the period order.
// e.g. MONTHLY×3 on MONTHLY → true (3 > 1); QUARTERLY on MONTHLY×3 → false (3 = 3).
func IsLongerCadence(itemPeriod BillingPeriod, itemCount int, subPeriod BillingPeriod, subCount int) bool {
	if itemPeriod == BILLING_PERIOD_ONETIME || subPeriod == BILLING_PERIOD_ONETIME {
		return false
	}
	itemMonths, subMonths := EffectiveMonths(itemPeriod, itemCount), EffectiveMonths(subPeriod, subCount)
	if itemMonths > 0 && subMonths > 0 {
		return itemMonths > subMonths
	}
	return BillingPeriodOrder(itemPeriod) > BillingPeriodOrder(subPeriod)
}

// BillingPeriodToMonths converts a BillingPeriod to its month-equivalent.
// Sub-month periods (DAILY, WEEKLY) return 0 because they cannot participate
// in month-based alignment checks.
func BillingPeriodToMonths(b BillingPeriod) int {
	switch b {
	case BILLING_PERIOD_MONTHLY:
		return 1
	case BILLING_PERIOD_QUARTER:
		return 3
	case BILLING_PERIOD_HALF_YEAR:
		return 6
	case BILLING_PERIOD_ANNUAL:
		return 12
	default:
		return 0
	}
}

// EffectiveMonths returns the effective number of months a
// (billing_period, billing_period_count) pair represents.
// A count ≤ 0 is normalized to 1 (matches the service-layer default).
// Returns 0 for ONETIME and sub-month periods (DAILY/WEEKLY) since they
// cannot participate in month-based alignment checks — callers must
// treat 0 as "not comparable" rather than a valid month count.
func EffectiveMonths(period BillingPeriod, count int) int {
	if count <= 0 {
		count = 1
	}
	return BillingPeriodToMonths(period) * count
}

// CompatibleBillingPeriodsFor returns the discrete BillingPeriod values whose
// effective months could equal or divide (subPeriod × subCount) months —
// enough to be a candidate for a multi-cadence subscription's plan-price
// prefetch. ONETIME is always included since it's not tied to a cadence.
//
// This is a SUPERSET filter for DB queries: it returns every candidate
// period type, ignoring count. The in-memory IsCadenceCompatible check
// still applies the exact count-aware filter after prices are loaded.
//
// Sub-month sub periods (DAILY/WEEKLY) return only themselves + ONETIME —
// month math doesn't apply.
func CompatibleBillingPeriodsFor(subPeriod BillingPeriod, subCount int) []BillingPeriod {
	if subPeriod == BILLING_PERIOD_ONETIME {
		return []BillingPeriod{BILLING_PERIOD_ONETIME}
	}
	if subCount <= 0 {
		subCount = 1
	}
	if subPeriod == BILLING_PERIOD_DAILY || subPeriod == BILLING_PERIOD_WEEKLY {
		return []BillingPeriod{subPeriod, BILLING_PERIOD_ONETIME}
	}
	subMonths := BillingPeriodToMonths(subPeriod) * subCount
	out := make([]BillingPeriod, 0, 5)
	for _, c := range []BillingPeriod{
		BILLING_PERIOD_MONTHLY,
		BILLING_PERIOD_QUARTER,
		BILLING_PERIOD_HALF_YEAR,
		BILLING_PERIOD_ANNUAL,
	} {
		m := BillingPeriodToMonths(c)
		if m > 0 && subMonths%m == 0 {
			out = append(out, c)
		}
	}
	out = append(out, BILLING_PERIOD_ONETIME)
	return out
}

// IsCadenceCompatible reports whether a line-item cadence
// (itemPeriod × itemCount) equals or strictly divides a subscription
// cadence (subPeriod × subCount).
//
// Rules:
//   - Same period AND same count is always compatible (covers DAILY×N and
//     WEEKLY×N where month-math doesn't apply).
//   - Otherwise both sides must reduce to positive months and sub % item == 0.
//   - Returns false for ONETIME on either side and for sub-month periods
//     that don't match by exact (period, count).
func IsCadenceCompatible(subPeriod BillingPeriod, subCount int, itemPeriod BillingPeriod, itemCount int) bool {
	if subCount <= 0 {
		subCount = 1
	}
	if itemCount <= 0 {
		itemCount = 1
	}
	if subPeriod == BILLING_PERIOD_ONETIME || itemPeriod == BILLING_PERIOD_ONETIME {
		return false
	}
	if subPeriod == itemPeriod && subCount == itemCount {
		return true
	}
	subMonths := EffectiveMonths(subPeriod, subCount)
	itemMonths := EffectiveMonths(itemPeriod, itemCount)
	if subMonths == 0 || itemMonths == 0 {
		return false
	}
	return subMonths%itemMonths == 0
}

// IsCadenceAllowed reports whether an item cadence can run on a subscription: equal to it, dividing
// it, or a whole multiple of it.
// e.g. on QUARTERLY: MONTHLY and ANNUAL are allowed; MONTHLY×2 and WEEKLY are not.
func IsCadenceAllowed(subPeriod BillingPeriod, subCount int, itemPeriod BillingPeriod, itemCount int) bool {
	return IsCadenceCompatible(subPeriod, subCount, itemPeriod, itemCount) ||
		IsCadenceCompatible(itemPeriod, itemCount, subPeriod, subCount)
}

// IsBillingPeriodMultiple returns true when longer is an exact multiple of shorter
// (e.g. QUARTERLY is 3× MONTHLY). Both periods must be month-based; sub-month
// periods always return false when compared with month-based periods.
// Returns false if either period is ONETIME, as it is not on the recurring cadence scale.
func IsBillingPeriodMultiple(longer, shorter BillingPeriod) bool {
	if longer == BILLING_PERIOD_ONETIME || shorter == BILLING_PERIOD_ONETIME {
		return false
	}
	lm := BillingPeriodToMonths(longer)
	sm := BillingPeriodToMonths(shorter)
	if lm == 0 || sm == 0 {
		return longer == shorter
	}
	return lm%sm == 0
}

func (b BillingTier) Validate() error {
	allowed := []BillingTier{
		BILLING_TIER_VOLUME,
		BILLING_TIER_SLAB,
	}
	if b != "" && !lo.Contains(allowed, b) {
		return ierr.NewError("invalid billing tier").
			WithHint("Invalid billing tier").
			WithReportableDetails(map[string]interface{}{
				"billing_tier": b,
				"allowed":      allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (p PriceType) Validate() error {
	allowed := []PriceType{
		PRICE_TYPE_USAGE,
		PRICE_TYPE_FIXED,
	}

	if p != "" && !lo.Contains(allowed, p) {
		return ierr.NewError("invalid price type").
			WithHint("Invalid price type").
			WithReportableDetails(map[string]interface{}{
				"price_type": p,
				"allowed":    allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (p PriceScope) Validate() error {
	allowed := []PriceScope{
		PRICE_SCOPE_PLAN,
		PRICE_SCOPE_SUBSCRIPTION,
	}

	if p != "" && !lo.Contains(allowed, p) {
		return ierr.NewError("invalid price scope").
			WithHint("Invalid price scope").
			WithReportableDetails(map[string]interface{}{
				"price_scope": p,
				"allowed":     allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PriceFilter represents filters for price queries
type PriceFilter struct {
	*QueryFilter
	*TimeRangeFilter
	PriceIDs       []string        `json:"price_ids,omitempty" form:"price_ids"`
	BillingPeriods []BillingPeriod `json:"billing_periods,omitempty" form:"billing_periods"`
	// Price override filtering fields
	PlanIDs            []string         `json:"plan_ids,omitempty" form:"plan_ids"`
	EntityType         *PriceEntityType `json:"entity_type,omitempty" form:"entity_type"`
	EntityIDs          []string         `json:"entity_ids,omitempty" form:"entity_ids"`
	SubscriptionID     *string          `json:"subscription_id,omitempty" form:"subscription_id"`
	ParentPriceID      *string          `json:"parent_price_id,omitempty" form:"parent_price_id"`
	ParentPriceIDs     []string         `json:"-" form:"-"`
	MeterIDs           []string         `json:"meter_ids,omitempty" form:"meter_ids"`
	ProductIDs         []string         `json:"product_ids,omitempty" form:"product_ids"`
	AllowExpiredPrices bool             `json:"allow_expired_prices,omitempty" form:"allow_expired_prices" default:"false"`

	// NoProduct matches prices with no product. It can not be combined with product_ids.
	NoProduct bool `json:"no_product,omitempty" form:"no_product"`
	// ExcludeOverrides leaves out subscription prices that override a plan or add-on price.
	ExcludeOverrides bool `json:"exclude_overrides,omitempty" form:"exclude_overrides"`
	// ExcludeContractCharges leaves out prices of a subscription that belongs to a contract.
	ExcludeContractCharges bool `json:"exclude_contract_charges,omitempty" form:"exclude_contract_charges"`

	// ExcludeCostsheets leaves out what usage costs the tenant, which is never billed to a customer.
	ExcludeCostsheets bool `json:"-" form:"-"`

	StartDateLT *time.Time `json:"start_date_lt,omitempty" form:"start_date_lt"`

	// UpdatedAfter matches prices edited since the given time. TimeRangeFilter
	// above filters on created_at, so it cannot see an edit to an existing
	// price.
	UpdatedAfter *time.Time `json:"updated_after,omitempty" form:"updated_after"`

	// DSL filters
	Filters []*FilterCondition `json:"filters,omitempty" form:"filters"`
}

// NewPriceFilter creates a new PriceFilter with default values
func NewPriceFilter() *PriceFilter {
	return &PriceFilter{
		QueryFilter:        NewDefaultQueryFilter(),
		AllowExpiredPrices: false,
	}
}

// NewNoLimitPriceFilter creates a new PriceFilter with no pagination limits
func NewNoLimitPriceFilter() *PriceFilter {
	return &PriceFilter{
		QueryFilter:        NewNoLimitQueryFilter(),
		AllowExpiredPrices: false,
	}
}

func (f PriceFilter) Validate() error {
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

	if f.NoProduct && len(f.ProductIDs) > 0 {
		return ierr.NewError("no_product and product_ids can not be used together").
			WithHint("Use either no_product or product_ids, not both").
			Mark(ierr.ErrValidation)
	}

	for _, priceID := range f.PriceIDs {
		if priceID == "" {
			return ierr.NewError("price id can not be empty").
				WithHint("Price ID cannot be empty").
				Mark(ierr.ErrValidation)
		}
	}

	for _, planID := range f.PlanIDs {
		if planID == "" {
			return ierr.NewError("plan id can not be empty").
				WithHint("Plan ID cannot be empty").
				Mark(ierr.ErrValidation)
		}
	}

	// Validate entity type if provided
	if f.EntityType != nil {
		if err := f.EntityType.Validate(); err != nil {
			return err
		}
	}

	// Validate subscription ID if provided
	if f.SubscriptionID != nil && *f.SubscriptionID == "" {
		return ierr.NewError("subscription ID can not be empty").
			WithHint("Subscription ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	// Validate parent price ID if provided
	if f.ParentPriceID != nil && *f.ParentPriceID == "" {
		return ierr.NewError("parent price ID can not be empty").
			WithHint("Parent price ID cannot be empty").
			Mark(ierr.ErrValidation)
	}

	// Validate entity IDs if provided
	if len(f.EntityIDs) > 0 {
		for _, entityID := range f.EntityIDs {
			if entityID == "" {
				return ierr.NewError("entity ID can not be empty").
					WithHint("Entity ID cannot be empty").
					Mark(ierr.ErrValidation)
			}
		}
	}

	// Validate meter IDs if provided
	if len(f.MeterIDs) > 0 {
		for _, meterID := range f.MeterIDs {
			if meterID == "" {
				return ierr.NewError("meter ID can not be empty").
					WithHint("Meter ID cannot be empty").
					Mark(ierr.ErrValidation)
			}
		}
	}
	return nil
}

// WithPriceIDs adds price IDs to the filter
func (f *PriceFilter) WithPriceIDs(priceIDs []string) *PriceFilter {
	f.PriceIDs = priceIDs
	return f
}

// WithStatus sets the status on the filter
func (f *PriceFilter) WithStatus(status Status) *PriceFilter {
	f.Status = &status
	return f
}

// WithAllowExpiredPrices sets the allow expired prices flag on the filter
func (f *PriceFilter) WithAllowExpiredPrices(allowExpiredPrices bool) *PriceFilter {
	f.AllowExpiredPrices = allowExpiredPrices
	return f
}

// WithEntityType sets the entity type on the filter
func (f *PriceFilter) WithEntityType(entityType PriceEntityType) *PriceFilter {
	f.EntityType = &entityType
	return f
}

// WithEntityIDs adds entity IDs to the filter
func (f *PriceFilter) WithEntityIDs(entityIDs []string) *PriceFilter {
	f.EntityIDs = entityIDs
	return f
}

// WithBillingPeriods adds billing periods to the filter
func (f *PriceFilter) WithBillingPeriods(billingPeriods []BillingPeriod) *PriceFilter {
	f.BillingPeriods = billingPeriods
	return f
}

// WithExpand sets the expand field on the filter
func (f *PriceFilter) WithExpand(expand string) *PriceFilter {
	f.Expand = &expand
	return f
}

// WithSubscriptionID sets the subscription ID filter
func (f *PriceFilter) WithSubscriptionID(subscriptionID string) *PriceFilter {
	f.SubscriptionID = &subscriptionID
	return f
}

// WithParentPriceID sets the parent price ID filter
func (f *PriceFilter) WithParentPriceID(parentPriceID string) *PriceFilter {
	f.ParentPriceID = &parentPriceID
	return f
}

// GetLimit implements BaseFilter interface
func (f *PriceFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *PriceFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort implements BaseFilter interface
func (f *PriceFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *PriceFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// GetStatus implements BaseFilter interface
func (f *PriceFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetExpand implements BaseFilter interface
func (f *PriceFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *PriceFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// PriceOverrideSource says how a subscription's override of a plan or add-on price was made. Empty on plan and
// add-on prices, and on overrides made before the source was recorded.
type PriceOverrideSource string

const (
	// PriceOverrideSourceManual is an override whose pricing was set by hand. It is not derived from a price
	// version, so it has no overridden_price_id.
	PriceOverrideSourceManual PriceOverrideSource = "MANUAL"
	// PriceOverrideSourceMarkup is a copy of a plan or add-on price with every amount raised by the
	// subscription's markup_percent; overridden_price_id is the version it was computed from.
	PriceOverrideSourceMarkup PriceOverrideSource = "MARKUP"
)

func (t PriceOverrideSource) Validate() error {
	allowed := []PriceOverrideSource{PriceOverrideSourceManual, PriceOverrideSourceMarkup}
	if t != "" && !lo.Contains(allowed, t) {
		return ierr.NewError("invalid price override source").
			WithHint("Invalid price override source").
			WithReportableDetails(map[string]any{
				"override_source": t,
				"allowed":         allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}
