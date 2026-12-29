package price

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/meter"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// max active prices per entity is 3000
const MAX_ACTIVE_PRICES = 5000

// DefaultFixedPriceStartDate returns the start date given to fixed prices created without one,
// so they are effective for any backdated subscription start.
func DefaultFixedPriceStartDate() time.Time {
	return time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
}

// JSONB types for complex fields
// JSONBTiers are the tiers for the price when BillingModel is TIERED
type JSONBTiers []PriceTier

// JSONBTransformQuantity is the quantity transformation in case of PACKAGE billing model
type JSONBTransformQuantity TransformQuantity

// JSONBMetadata is a jsonb field for additional information
type JSONBMetadata map[string]string

// JSONBFilters are the filter values for the price in case of usage based pricing
type JSONBFilters map[string][]string

// Price model with JSONB tags
type Price struct {
	// ID uuid identifier for the price
	ID string `db:"id" json:"id"`

	// Amount stored in main currency units (e.g., dollars, not cents)
	// For USD: 12.50 means $12.50
	Amount decimal.Decimal `db:"amount" json:"amount" swaggertype:"string"`

	// DisplayAmount is the formatted amount with currency symbol
	// For USD: $12.50
	DisplayAmount string `db:"display_amount" json:"display_amount"`

	// Currency 3 digit ISO currency code in lowercase ex usd, eur, gbp
	Currency string `db:"currency" json:"currency"`

	// PriceUnitType is the type of the price unit (FIAT, CUSTOM)
	PriceUnitType types.PriceUnitType `db:"price_unit_type" json:"price_unit_type"`

	// PriceUnitID is the id of the price unit (for CUSTOM type)
	PriceUnitID *string `db:"price_unit_id" json:"price_unit_id,omitempty"`

	// PriceUnit is the code of the price unit (e.g., 'btc', 'eth')
	PriceUnit *string `db:"price_unit" json:"price_unit,omitempty"`

	// PriceUnitAmount is the amount of the price unit
	PriceUnitAmount *decimal.Decimal `db:"price_unit_amount" json:"price_unit_amount,omitempty" swaggertype:"string"`

	// DisplayPriceUnitAmount is the formatted amount of the price unit
	DisplayPriceUnitAmount string `db:"display_price_unit_amount" json:"display_price_unit_amount,omitempty"`

	// ConversionRate is the conversion rate of the price unit to the fiat currency
	ConversionRate *decimal.Decimal `db:"conversion_rate" json:"conversion_rate,omitempty" swaggertype:"string"`

	Type types.PriceType `db:"type" json:"type"`

	BillingPeriod types.BillingPeriod `db:"billing_period" json:"billing_period"`

	// BillingPeriodCount is the count of the billing period ex 1, 3, 6, 12
	BillingPeriodCount int `db:"billing_period_count" json:"billing_period_count" default:"1"`

	BillingModel types.BillingModel `db:"billing_model" json:"billing_model"`

	// DisplayName is the name of the price
	DisplayName string `db:"display_name" json:"display_name"`

	// MinQuantity is the minimum quantity of the price
	MinQuantity *decimal.Decimal `db:"min_quantity" json:"min_quantity,omitempty" swaggertype:"string" extensions:"x-nullable"`

	BillingCadence types.BillingCadence `db:"billing_cadence" json:"billing_cadence"`

	InvoiceCadence types.InvoiceCadence `db:"invoice_cadence" json:"invoice_cadence"`

	// TrialPeriodDays is the number of days for the trial period
	// Note: This is only applicable for recurring prices (BILLING_CADENCE_RECURRING)
	TrialPeriodDays int `db:"trial_period_days" json:"trial_period_days"`

	TierMode types.BillingTier `db:"tier_mode" json:"tier_mode,omitempty"`

	// BucketSize windows the meter's aggregation for this price: the meter
	// aggregates within each window and the window results are summed. Empty
	// means unbucketed. Only valid on USAGE prices whose meter aggregates MAX
	// or SUM. Resolved through ResolveBucketSize, never read directly.
	BucketSize types.WindowSize `db:"bucket_size" json:"bucket_size,omitempty"`

	Tiers JSONBTiers `db:"tiers,jsonb" json:"tiers,omitempty"`

	// PriceUnitTiers are the tiers for the price unit when BillingModel is TIERED
	PriceUnitTiers JSONBTiers `db:"price_unit_tiers,jsonb" json:"price_unit_tiers,omitempty"`

	// MeterID is the id of the meter for usage based pricing
	MeterID string `db:"meter_id" json:"meter_id"`

	// LookupKey used for looking up the price in the database
	LookupKey string `db:"lookup_key" json:"lookup_key"`

	// Description of the price
	Description string `db:"description" json:"description"`

	TransformQuantity JSONBTransformQuantity `db:"transform_quantity,jsonb" json:"transform_quantity"`

	Metadata JSONBMetadata `db:"metadata,jsonb" json:"metadata" activity:"drop"`

	// EnvironmentID is the environment identifier for the price
	EnvironmentID string `db:"environment_id" json:"environment_id"`

	// EntityType holds the value of the "entity_type" field.
	EntityType types.PriceEntityType `db:"entity_type" json:"entity_type,omitempty"`

	// EntityID holds the value of the "entity_id" field.
	EntityID string `db:"entity_id" json:"entity_id,omitempty"`

	// ParentPriceID references the root price (always set for price lineage tracking)
	ParentPriceID string `db:"parent_price_id" json:"parent_price_id,omitempty"`

	// OverriddenPriceID is the plan or add-on price version this subscription price's amounts are computed
	// from. Set only when override_source is MARKUP.
	OverriddenPriceID string `db:"overridden_price_id" json:"overridden_price_id,omitempty"`

	// OverrideSource is how this subscription's override of a plan or add-on price was made: MANUAL is pricing
	// set by hand, MARKUP is the plan or add-on price plus the subscription's markup. Empty on plan and add-on
	// prices.
	OverrideSource types.PriceOverrideSource `db:"override_source" json:"override_source,omitempty"`

	// GroupID references the group this price belongs to
	GroupID string `db:"group_id" json:"group_id,omitempty"`

	ProductID string `db:"product_id" json:"product_id,omitempty"`

	// StartDate is the start date of the price
	StartDate *time.Time `db:"start_date" json:"start_date,omitempty"`

	// EndDate is the end date of the price
	EndDate *time.Time `db:"end_date" json:"end_date,omitempty"`

	// Sequence is the monotonic stamp bumped on every state change that
	// subscription line items need to react to. Read by the plan-price sync;
	// set by the database (DEFAULT nextval) on create and by the price
	// repository on termination / compatibility-affecting edits.
	Sequence int64 `db:"sequence" json:"sequence,omitempty" activity:"drop"`

	types.BaseModel
}

// PriceCloneOverrides holds optional overrides for CopyWith. Nil fields mean "keep existing value".
type PriceCloneOverrides struct {
	ID            *string
	EntityType    *types.PriceEntityType
	EntityID      *string
	LookupKey     *string
	ParentPriceID *string // nil = clear (e.g. for clones); non-nil = set value
	GroupID       *string // nil = keep existing; non-nil = set value
	MeterID       *string // nil = keep existing; non-nil = remap (e.g. cross-env clone)
	EnvironmentID *string // nil = derive from ctx; non-nil = use explicit value
	BaseModel     *types.BaseModel
}

// CopyWith returns a shallow copy of the price with optional overrides applied.
// Pointer fields on the original (StartDate, EndDate, MinQuantity, etc.) are shallow-copied.
// If BaseModel is not in overrides, uses types.GetDefaultBaseModel(ctx).
func (p *Price) CopyWith(ctx context.Context, overrides *PriceCloneOverrides) *Price {
	if p == nil {
		return nil
	}
	out := lo.FromPtr(p)
	if overrides == nil {
		return lo.ToPtr(out)
	}
	if overrides.ID != nil {
		out.ID = lo.FromPtr(overrides.ID)
	}
	if overrides.EntityType != nil {
		out.EntityType = lo.FromPtr(overrides.EntityType)
	}
	if overrides.EntityID != nil {
		out.EntityID = lo.FromPtr(overrides.EntityID)
	}
	if overrides.LookupKey != nil {
		out.LookupKey = lo.FromPtr(overrides.LookupKey)
	}
	if overrides.BaseModel != nil {
		out.BaseModel = lo.FromPtr(overrides.BaseModel)
	} else {
		out.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	// EnvironmentID is NOT part of BaseModel — set explicitly or fall back to context
	if overrides.EnvironmentID != nil {
		out.EnvironmentID = lo.FromPtr(overrides.EnvironmentID)
	} else {
		out.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	if overrides.ParentPriceID != nil {
		out.ParentPriceID = lo.FromPtr(overrides.ParentPriceID)
	} else {
		out.ParentPriceID = "" // clear so cloned prices do not retain source lineage
	}
	out.OverriddenPriceID = ""
	out.OverrideSource = ""
	if overrides.GroupID != nil {
		out.GroupID = lo.FromPtr(overrides.GroupID)
	}
	if overrides.MeterID != nil {
		out.MeterID = lo.FromPtr(overrides.MeterID)
	}

	return lo.ToPtr(out)
}

// LineItemStart returns the start of a line item of this price opening at the period edge from: the price's start when
// it falls in a later second, else from.
func (p *Price) LineItemStart(from time.Time) time.Time {
	if p == nil || p.StartDate == nil || !p.StartDate.Truncate(time.Second).After(from) {
		return from
	}

	return *p.StartDate
}

// IsUsage returns true if the price is a usage based price
func (p *Price) IsUsage() bool {
	return p.Type == types.PRICE_TYPE_USAGE && p.MeterID != ""
}

func (p *Price) IsFixedArrear() bool {
	return p.Type == types.PRICE_TYPE_FIXED && p.InvoiceCadence == types.InvoiceCadenceArrear
}

// GetCurrencySymbol returns the currency symbol for the price
func (p *Price) GetCurrencySymbol() string {
	return types.GetCurrencySymbol(p.Currency)
}

// ValidateAmount checks if amount is within valid range for price definition
func (p *Price) ValidateAmount() error {
	if p.Amount.LessThan(decimal.Zero) {
		return ierr.NewError("amount cannot be negative").
			WithHint("Please provide a non-negative amount value").
			WithReportableDetails(map[string]interface{}{
				"amount": p.Amount.String(),
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// FormatAmountToString formats the amount to string
func (p *Price) FormatAmountToString() string {
	return p.Amount.String()
}

// FormatAmountToStringWithPrecision formats the amount to string
// It rounds off the amount according to currency precision
func (p *Price) FormatAmountToStringWithPrecision() string {
	config := types.GetCurrencyConfig(p.Currency)
	return p.Amount.Round(config.Precision).String()
}

// FormatAmountToFloat64 formats the amount to float64 for API responses.
// Do not use the result as an input to further billing math — keep decimal.Decimal.
func (p *Price) FormatAmountToFloat64() float64 {
	return p.Amount.InexactFloat64()
}

// FormatAmountToFloat64WithPrecision formats the amount to float64 for API responses.
// It rounds to currency precision first. Do not feed the result back into billing math
// via float→decimal conversion; use FormatAmountWithPrecision / decimal throughout.
func (p *Price) FormatAmountToFloat64WithPrecision() float64 {
	return FormatAmountToFloat64WithPrecision(p.Amount, p.Currency)
}

// GetDisplayAmount returns the amount in the currency ex $12.00
func (p *Price) GetDisplayAmount() string {
	amount := p.FormatAmountToString()
	return fmt.Sprintf("%s%s", p.GetCurrencySymbol(), amount)
}

// GetDisplayPriceUnitAmount returns the price unit amount formatted with the price unit symbol
// Example: "₿0.001" for Bitcoin or "£10.00" for GBP
func (p *Price) GetDisplayPriceUnitAmount(priceUnitSymbol string) string {
	if p.PriceUnitAmount == nil {
		return ""
	}
	amount := p.PriceUnitAmount.String()
	return fmt.Sprintf("%s%s", priceUnitSymbol, amount)
}

// CalculateAmount performs calculation
func (p *Price) CalculateAmount(quantity decimal.Decimal) decimal.Decimal {
	// Calculate with full precision
	result := p.Amount.Mul(quantity)
	return result
}

// CalculateTierAmount performs calculation for tier price with flat and fixed ampunt.
// A package tier charges unit_amount per package of divide_by units.
func (pt *PriceTier) CalculateTierAmount(quantity decimal.Decimal, currency string) decimal.Decimal {
	units := quantity
	if tq := pt.TransformQuantity; tq != nil && tq.DivideBy > 0 {
		units = quantity.Div(decimal.NewFromInt(int64(tq.DivideBy)))
		if tq.Round == types.ROUND_DOWN {
			units = units.Floor()
		} else {
			units = units.Ceil()
		}
	}
	tierCost := pt.UnitAmount.Mul(units)
	if pt.FlatAmount != nil {
		tierCost = tierCost.Add(*pt.FlatAmount)
	}
	return tierCost
}

// GetPerUnitCost returns the tier's rate per unit; a package tier spreads unit_amount over divide_by.
func (pt *PriceTier) GetPerUnitCost() decimal.Decimal {
	if tq := pt.TransformQuantity; tq != nil && tq.DivideBy > 0 {
		return pt.UnitAmount.Div(decimal.NewFromInt(int64(tq.DivideBy)))
	}
	return pt.UnitAmount
}

// GetDisplayAmount returns the amount in the currency ex $12.00
func GetDisplayAmountWithPrecision(amount decimal.Decimal, currency string) string {
	val := FormatAmountToStringWithPrecision(amount, currency)
	config := types.GetCurrencyConfig(currency)
	return fmt.Sprintf("%s%s", config.Symbol, val)
}

// FormatAmountToStringWithPrecision formats the amount to string
// It rounds off the amount according to currency precision
func FormatAmountToStringWithPrecision(amount decimal.Decimal, currency string) string {
	config := types.GetCurrencyConfig(currency)
	return amount.Round(config.Precision).String()
}

// FormatAmountWithPrecision rounds amount to the currency's decimal places.
func FormatAmountWithPrecision(amount decimal.Decimal, currency string) decimal.Decimal {
	return amount.Round(types.GetCurrencyPrecision(currency))
}

// FormatAmountToFloat64WithPrecision formats a currency-rounded amount for API/JSON float fields.
// Billing calculations must keep decimal.Decimal end-to-end; converting through float64 can
// change currency rounding at boundaries (e.g. 0.014999… → 0.02 instead of 0.01).
func FormatAmountToFloat64WithPrecision(amount decimal.Decimal, currency string) float64 {
	return FormatAmountWithPrecision(amount, currency).InexactFloat64()
}

// PriceTransform is the quantity transformation in case of PACKAGE billing model
// NOTE: We need to apply this to the quantity before calculating the effective price
type TransformQuantity struct {
	DivideBy int             `json:"divide_by,omitempty"` // Divide quantity by this number
	Round    types.RoundType `json:"round,omitempty"`     // up or down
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

// Additional types needed for JSON fields
type PriceTier struct {
	// up_to is the quantity up to which this tier applies. It is null for the last tier.
	// IMPORTANT: Tier boundaries are INCLUSIVE.
	// - If up_to is 1000, then quantity less than or equal to 1000 belongs to this tier
	// - This behavior is consistent across both VOLUME and SLAB tier modes
	UpTo *uint64 `json:"up_to"`

	// unit_amount is the amount per unit for the given tier
	UnitAmount decimal.Decimal `json:"unit_amount" swaggertype:"string"`

	// flat_amount is the flat amount for the given tier (optional)
	// Applied on top of unit_amount*quantity. Useful for cases like "2.7$ + 5c"
	FlatAmount *decimal.Decimal `json:"flat_amount,omitempty" swaggertype:"string"`

	// transform_quantity bills unit_amount per package of divide_by units; round defaults to up
	TransformQuantity *TransformQuantity `json:"transform_quantity,omitempty"`
}

// TODO : comeup with a better way to handle jsonb fields

// Scanner/Valuer implementations for JSONBTiers
func (j *JSONBTiers) Scan(value interface{}) error {
	if value == nil {
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return ierr.NewError("invalid type for jsonb tiers").
			WithHint("Invalid type for JSONB tiers").
			Mark(ierr.ErrValidation)
	}
	return json.Unmarshal(bytes, j)
}

func (j JSONBTiers) Value() (driver.Value, error) {
	if j == nil {
		return nil, nil
	}
	return json.Marshal(j)
}

// GetTierUpTo returns the up_to value for the tier and treats null case as MaxUint64.
// NOTE: Only to be used for sorting of tiers to avoid any unexpected behaviour
func (t PriceTier) GetTierUpTo() uint64 {
	if t.UpTo != nil {
		return *t.UpTo
	}
	return math.MaxUint64
}

// Scanner/Valuer implementations for JSONBTransform
func (j *JSONBTransformQuantity) Scan(value interface{}) error {
	if value == nil {
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return ierr.NewError("invalid type for jsonb transform").
			WithHint("Invalid type for JSONB transform").
			Mark(ierr.ErrValidation)
	}
	return json.Unmarshal(bytes, j)
}

func (j JSONBTransformQuantity) Value() (driver.Value, error) {
	if j == (JSONBTransformQuantity{}) {
		return nil, nil
	}
	return json.Marshal(j)
}

// Scanner/Valuer implementations for JSONBMetadata
func (j *JSONBMetadata) Scan(value interface{}) error {
	if value == nil {
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return ierr.NewError("invalid type for jsonb metadata").
			WithHint("Invalid type for JSONB metadata").
			Mark(ierr.ErrValidation)
	}
	return json.Unmarshal(bytes, &j)
}

func (j JSONBMetadata) Value() (driver.Value, error) {
	if j == nil {
		return nil, nil
	}
	return json.Marshal(j)
}

func (j *JSONBFilters) Scan(value interface{}) error {
	if value == nil {
		return nil
	}
	bytes, ok := value.([]byte)
	if !ok {
		return ierr.NewError("invalid type for jsonb filters").
			WithHint("Invalid type for JSONB filters").
			Mark(ierr.ErrValidation)
	}
	return json.Unmarshal(bytes, j)
}

func (j JSONBFilters) Value() (driver.Value, error) {
	if j == nil {
		return nil, nil
	}
	return json.Marshal(j)
}

// FromEnt converts an Ent Price to a domain Price
func FromEnt(e *ent.Price) *Price {
	if e == nil {
		return nil
	}

	// Convert tiers from ent model to price tiers
	var tiers JSONBTiers
	if len(e.Tiers) > 0 {
		tiers = make(JSONBTiers, len(e.Tiers))
		for i, tier := range e.Tiers {
			tiers[i] = PriceTier{
				UpTo:              tier.UpTo,
				UnitAmount:        tier.UnitAmount,
				TransformQuantity: (*TransformQuantity)(tier.TransformQuantity),
			}
			if tier.FlatAmount != nil {
				flatAmount := tier.FlatAmount
				tiers[i].FlatAmount = flatAmount
			}
		}
	}

	// Convert price unit tiers from ent model to price tiers
	var priceUnitTiers JSONBTiers
	if len(e.PriceUnitTiers) > 0 {
		priceUnitTiers = make(JSONBTiers, len(e.PriceUnitTiers))
		for i, tier := range e.PriceUnitTiers {
			priceUnitTiers[i] = PriceTier{
				UpTo:              tier.UpTo,
				UnitAmount:        tier.UnitAmount,
				TransformQuantity: (*TransformQuantity)(tier.TransformQuantity),
			}
			if tier.FlatAmount != nil {
				flatAmount := tier.FlatAmount
				priceUnitTiers[i].FlatAmount = flatAmount
			}
		}
	}

	return &Price{
		ID:                     e.ID,
		Amount:                 e.Amount,
		Currency:               e.Currency,
		DisplayAmount:          e.DisplayAmount,
		PriceUnitType:          e.PriceUnitType,
		Type:                   e.Type,
		BillingPeriod:          e.BillingPeriod,
		BillingPeriodCount:     e.BillingPeriodCount,
		BillingModel:           e.BillingModel,
		DisplayName:            e.DisplayName,
		BillingCadence:         e.BillingCadence,
		InvoiceCadence:         e.InvoiceCadence,
		TrialPeriodDays:        e.TrialPeriodDays,
		TierMode:               lo.FromPtr(e.TierMode),
		BucketSize:             e.BucketSize,
		Tiers:                  tiers,
		PriceUnitTiers:         priceUnitTiers,
		MeterID:                lo.FromPtr(e.MeterID),
		LookupKey:              e.LookupKey,
		Description:            e.Description,
		TransformQuantity:      JSONBTransformQuantity(e.TransformQuantity),
		Metadata:               JSONBMetadata(e.Metadata),
		EnvironmentID:          e.EnvironmentID,
		PriceUnitID:            e.PriceUnitID,
		PriceUnit:              e.PriceUnit,
		PriceUnitAmount:        e.PriceUnitAmount,
		DisplayPriceUnitAmount: e.DisplayPriceUnitAmount,
		ConversionRate:         e.ConversionRate,
		EntityType:             e.EntityType,
		EntityID:               e.EntityID,
		ParentPriceID:          lo.FromPtr(e.ParentPriceID),
		OverriddenPriceID:      lo.FromPtr(e.OverriddenPriceID),
		OverrideSource:         lo.FromPtr(e.OverrideSource),
		GroupID:                lo.FromPtr(e.GroupID),
		ProductID:              lo.FromPtr(e.ProductID),
		StartDate:              e.StartDate,
		EndDate:                e.EndDate,
		Sequence:               e.Sequence,
		MinQuantity:            e.MinQuantity,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// FromEntList converts a list of Ent Prices to domain Prices
func FromEntList(list []*ent.Price) []*Price {
	if list == nil {
		return nil
	}
	prices := make([]*Price, len(list))
	for i, item := range list {
		prices[i] = FromEnt(item)
	}
	return prices
}

// ToEntTiersFromJSONB converts JSONBTiers to ent tiers (reusable for both Tiers and PriceUnitTiers)
func ToEntTiersFromJSONB(jsonbTiers JSONBTiers) []*types.PriceTier {
	if len(jsonbTiers) == 0 {
		return nil
	}

	tiers := make([]*types.PriceTier, len(jsonbTiers))
	for i, tier := range jsonbTiers {
		tiers[i] = &types.PriceTier{
			UpTo:              tier.UpTo,
			UnitAmount:        tier.UnitAmount,
			FlatAmount:        tier.FlatAmount,
			TransformQuantity: (*types.TransformQuantity)(tier.TransformQuantity),
		}
	}
	return tiers
}

// ToEntTiers converts domain tiers to ent tiers
func (p *Price) ToEntTiers() []*types.PriceTier {
	return ToEntTiersFromJSONB(p.Tiers)
}

// ValidateTrialPeriodDays checks if trial period days is valid
func (p *Price) ValidateTrialPeriodDays() error {
	// Trial period should be non-negative
	if p.TrialPeriodDays < 0 {
		return ierr.NewError("trial_period_days must be non-negative").
			WithHint("trial_period_days must be non-negative").
			Mark(ierr.ErrValidation)
	}

	// Trial period should only be set for recurring fixed prices
	if p.TrialPeriodDays > 0 &&
		(p.BillingCadence != types.BILLING_CADENCE_RECURRING || p.Type != types.PRICE_TYPE_FIXED) {
		return ierr.NewError("trial_period_days can only be set for recurring fixed prices").
			WithHint("trial_period_days can only be set for recurring fixed prices").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// ValidateInvoiceCadence checks if invoice cadence is valid
func (p *Price) ValidateInvoiceCadence() error {
	if err := p.InvoiceCadence.Validate(); err != nil {
		return err
	}
	if p.Type == types.PRICE_TYPE_USAGE && p.InvoiceCadence == types.InvoiceCadenceAdvance {
		return ierr.NewError("ADVANCE invoice cadence is not supported for USAGE price type").
			WithHint("Please use ARREAR invoice cadence for USAGE price type").
			WithReportableDetails(map[string]any{
				"price_type":      p.Type,
				"invoice_cadence": p.InvoiceCadence,
				"allowed":         []types.InvoiceCadence{types.InvoiceCadenceArrear},
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ValidateEntityType checks if entity type is valid
func (p *Price) ValidateEntityType() error {
	return p.EntityType.Validate()
}

// ValidateMinQuantity checks that min_quantity, when set, is non-negative
func (p *Price) ValidateMinQuantity() error {
	if p.MinQuantity != nil && p.MinQuantity.IsNegative() {
		return ierr.NewError("min_quantity must be non-negative").
			WithHint("min_quantity cannot be negative").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// Validate performs all validations on the price
func (p *Price) Validate() error {
	if err := p.ValidateAmount(); err != nil {
		return err
	}

	if err := p.ValidateTrialPeriodDays(); err != nil {
		return err
	}

	if err := p.ValidateInvoiceCadence(); err != nil {
		return err
	}

	if err := p.ValidateEntityType(); err != nil {
		return err
	}

	if err := p.ValidateMinQuantity(); err != nil {
		return err
	}

	return nil
}

// GetDefaultQuantity returns the default quantity for a price
// - Usage prices: 0 (since usage is tracked separately)
// - Fixed prices: 1 (one unit by default)
func (p *Price) GetDefaultQuantity() decimal.Decimal {
	if p.Type == types.PRICE_TYPE_USAGE && p.MeterID != "" {
		return decimal.Zero
	}
	return decimal.NewFromInt(1)
}

// ValidateQuantityNonNegative rejects a negative quantity. nil (omitted) is allowed.
func ValidateQuantityNonNegative(qty *decimal.Decimal) error {
	if qty == nil || !qty.IsNegative() {
		return nil
	}
	return ierr.NewError("quantity must be non-negative").
		WithHint("Quantity cannot be negative").
		Mark(ierr.ErrValidation)
}

// ApplyQuantityDefault resolves the effective quantity: non-zero values are returned as-is;
// zero is replaced by MinQuantity when set and non-zero, or by the price's default quantity.
func ApplyQuantityDefault(qty decimal.Decimal, p *Price) decimal.Decimal {
	if !qty.IsZero() {
		return qty
	}
	if p != nil && p.MinQuantity != nil {
		return lo.FromPtr(p.MinQuantity)
	}
	if p != nil {
		return p.GetDefaultQuantity()
	}
	return decimal.NewFromInt(1)
}

// GetDisplayName returns the display name for a price
// - Usage prices: Use meter name if available
// - Fixed prices: Use entity name (plan/addon name)
// - Falls back to entity name if meter name is not available
func (p *Price) GetDisplayName(entityName string, meterName string) string {
	if p.Type == types.PRICE_TYPE_USAGE && p.MeterID != "" && meterName != "" {
		return meterName
	}
	return entityName
}

// IsEligibleForSubscription checks if this price is compatible with a subscription
// based on currency and billing period matching
func (p *Price) IsEligibleForSubscription(subscriptionCurrency string, subscriptionBillingPeriod types.BillingPeriod, subscriptionBillingPeriodCount int) bool {
	return types.IsMatchingCurrency(p.Currency, subscriptionCurrency) &&
		p.BillingPeriod == subscriptionBillingPeriod &&
		p.BillingPeriodCount == subscriptionBillingPeriodCount
}

// IsPlanScoped checks if this price is scoped to a plan
func (p *Price) IsPlanScoped() bool {
	return p.EntityType == types.PRICE_ENTITY_TYPE_PLAN
}

// IsAddonScoped checks if this price is scoped to an addon
func (p *Price) IsAddonScoped() bool {
	return p.EntityType == types.PRICE_ENTITY_TYPE_ADDON
}

// HasParentPrice checks if this price has a parent price (for overrides)
func (p *Price) HasParentPrice() bool {
	return p.ParentPriceID != ""
}

// IsMarkedUp reports whether this is a subscription's marked-up price, which price sync replaces.
func (p *Price) IsMarkedUp() bool {
	return p.OverrideSource == types.PriceOverrideSourceMarkup
}

// GetRootPriceID returns the root price ID for this price
// ParentPriceID always points to the original plan price (root)
// If ParentPriceID is set, returns it; otherwise returns the price ID itself
func (p *Price) GetRootPriceID() string {
	if p.ParentPriceID != "" {
		return p.ParentPriceID
	}
	return p.ID
}

// IsActive checks if the price is currently active based on status and dates
func (p *Price) IsActive(currentTime *time.Time) bool {
	if currentTime == nil {
		currentTime = lo.ToPtr(clock.Now())
	}

	// Check if price is published
	if p.Status != types.StatusPublished {
		return false
	}

	// Check start date
	if p.StartDate != nil && currentTime.Before(*p.StartDate) {
		return false
	}

	// Check end date
	if p.EndDate != nil && currentTime.After(*p.EndDate) {
		return false
	}

	return true
}

// Bucketing lives in two places while legacy meters exist: on the meter
// (original home, frozen — no new meter may set it) and on the price (new
// home). These helpers are the only place that precedence is expressed; no
// other code may read either field directly.
//
// Precedence is decided by who is asking. Callers holding a price get the
// price's value with the meter as fallback, so a legacy meter keeps billing
// exactly as before. Callers with no price in scope pass nil and see only the
// meter's value — which keeps every meter-scoped surface (admin analytics, the
// raw usage endpoint, entitlement checks, costsheet) behaving as it does today
// for existing meters, and reporting raw measurement for price-level configs.

// ResolveBucketSize returns the effective bucket size for a (price, meter)
// pair. A nil price means the caller has no pricing context.
func ResolveBucketSize(p *Price, m *meter.Meter) types.WindowSize {
	if p != nil && p.BucketSize != "" {
		return p.BucketSize
	}
	if m != nil {
		return m.Aggregation.BucketSize
	}
	return ""
}

// IsBucketed reports whether usage for this pair is windowed.
func IsBucketed(p *Price, m *meter.Meter) bool {
	return ResolveBucketSize(p, m) != ""
}

// IsBucketedMax reports whether this pair is a windowed MAX aggregation.
// Replaces meter.IsBucketedMaxMeter at call sites that have a price.
func IsBucketedMax(p *Price, m *meter.Meter) bool {
	return m != nil && m.Aggregation.Type == types.AggregationMax && IsBucketed(p, m)
}

// IsBucketedSum reports whether this pair is a windowed SUM aggregation.
// Replaces meter.IsBucketedSumMeter at call sites that have a price.
func IsBucketedSum(p *Price, m *meter.Meter) bool {
	return m != nil && m.Aggregation.Type == types.AggregationSum && IsBucketed(p, m)
}

// BucketedGroupBy returns the meter's group_by property when it applies to this
// pair. group_by stays on the meter — it defines what is measured — and is only
// meaningful for a windowed MAX aggregation.
func BucketedGroupBy(p *Price, m *meter.Meter) string {
	if !IsBucketedMax(p, m) {
		return ""
	}
	return m.Aggregation.GroupBy
}

func (p *Price) BillsIdenticallyTo(other *Price) bool {
	if p == nil || other == nil {
		return false
	}

	if p.IsUsage() || other.IsUsage() {
		return false
	}

	if len(p.Tiers) > 0 || len(other.Tiers) > 0 {
		return false
	}

	// PACKAGE prices at the same amount still differ if they bundle a different
	// quantity per package.
	if p.TransformQuantity != other.TransformQuantity {
		return false
	}

	// The same number in two pricing units is not the same money.
	if lo.FromPtr(p.PriceUnitID) != lo.FromPtr(other.PriceUnitID) {
		return false
	}

	return p.Amount.Equal(other.Amount) &&
		p.Currency == other.Currency &&
		p.Type == other.Type &&
		p.MeterID == other.MeterID &&
		p.BillingModel == other.BillingModel &&
		p.BillingCadence == other.BillingCadence &&
		p.InvoiceCadence == other.InvoiceCadence &&
		p.BillingPeriod == other.BillingPeriod &&
		p.BillingPeriodCount == other.BillingPeriodCount
}
