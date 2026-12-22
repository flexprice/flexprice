package subscription

import (
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
)

// SubscriptionLineItem represents a line item in a subscription
type SubscriptionLineItem struct {
	ID                  string                               `db:"id" json:"id"`
	SubscriptionID      string                               `db:"subscription_id" json:"subscription_id"`
	CustomerID          string                               `db:"customer_id" json:"customer_id"`
	EntityID            string                               `db:"entity_id" json:"entity_id,omitempty"`
	EntityType          types.SubscriptionLineItemEntityType `db:"entity_type" json:"entity_type,omitempty"`
	PlanDisplayName     string                               `db:"plan_display_name" json:"plan_display_name,omitempty"`
	PriceID             string                               `db:"price_id" json:"price_id"`
	PriceType           types.PriceType                      `db:"price_type" json:"price_type,omitempty"`
	MeterID             string                               `db:"meter_id" json:"meter_id,omitempty"`
	MeterDisplayName    string                               `db:"meter_display_name" json:"meter_display_name,omitempty"`
	PriceUnitID         *string                              `db:"price_unit_id" json:"price_unit_id"`
	PriceUnit           *string                              `db:"price_unit" json:"price_unit"`
	DisplayName         string                               `db:"display_name" json:"display_name,omitempty"`
	Quantity            decimal.Decimal                      `db:"quantity" json:"quantity" swaggertype:"string"`
	Currency            string                               `db:"currency" json:"currency"`
	BillingPeriod       types.BillingPeriod                  `db:"billing_period" json:"billing_period"`
	BillingPeriodCount  int                                  `db:"billing_period_count" json:"billing_period_count"` // from price at create; default 1
	InvoiceCadence      types.InvoiceCadence                 `db:"invoice_cadence" json:"invoice_cadence"`
	StartDate           time.Time                            `db:"start_date" json:"start_date,omitempty"`
	EndDate             time.Time                            `db:"end_date" json:"end_date,omitempty"`
	SubscriptionPhaseID *string                              `db:"subscription_phase_id" json:"subscription_phase_id,omitempty"`
	AddonAssociationID  *string                              `db:"addon_association_id" json:"addon_association_id,omitempty"`
	Metadata            map[string]string                    `db:"metadata" json:"metadata,omitempty"`
	EnvironmentID       string                               `db:"environment_id" json:"environment_id"`

	// Version lineage, set by the service when a line item is replaced by a new version
	PredecessorLineItemID *string `db:"predecessor_line_item_id" json:"predecessor_line_item_id,omitempty"`
	SuccessorLineItemID   *string `db:"successor_line_item_id" json:"successor_line_item_id,omitempty"`

	// Commitment fields
	CommitmentAmount        *decimal.Decimal       `db:"commitment_amount" json:"commitment_amount,omitempty" swaggertype:"string"`
	CommitmentQuantity      *decimal.Decimal       `db:"commitment_quantity" json:"commitment_quantity,omitempty" swaggertype:"string"`
	CommitmentType          types.CommitmentType   `db:"commitment_type" json:"commitment_type,omitempty"`
	CommitmentOverageFactor *decimal.Decimal       `db:"commitment_overage_factor" json:"commitment_overage_factor,omitempty" swaggertype:"string"`
	CommitmentTrueUpEnabled bool                   `db:"commitment_true_up_enabled" json:"commitment_true_up_enabled"`
	CommitmentWindowed      bool                   `db:"commitment_windowed" json:"commitment_windowed"`
	CommitmentDuration      *types.BillingPeriod   `db:"commitment_duration" json:"commitment_duration,omitempty"`
	CommitmentTimeBuckets   types.TimeOfDayBuckets `db:"commitment_time_buckets" json:"commitment_time_buckets,omitempty"`

	Price *price.Price `json:"price,omitempty"`

	// Meter is populated when the caller adds "meters" to a subscription-scoped
	// expand string alongside "subscription_line_items". Only usage line items
	// (PriceType == USAGE with a non-empty MeterID) will have a non-nil Meter.
	Meter *meter.Meter `json:"meter,omitempty"`

	types.BaseModel
}

func (li *SubscriptionLineItem) GetMeterID() string {
	if li == nil {
		return ""
	}

	return li.MeterID
}

// IsActive returns true if the line item is active
// to check if the line item is active and is mostly used with clock.Now()
// and in case of event post processing, we pass the event timestamp
func (li *SubscriptionLineItem) IsActive(t time.Time) bool {
	if li.Status != types.StatusPublished {
		return false
	}
	if li.StartDate.IsZero() {
		return false
	}

	if li.StartDate.After(t) {
		return false
	}

	if !li.EndDate.IsZero() && li.EndDate.Equal(t) && ProjectedLineItemOwnerID(li.ID) != "" {
		return false
	}
	if !li.EndDate.IsZero() && li.EndDate.Before(t) {
		return false
	}
	return true
}

func (li *SubscriptionLineItem) IsUsage() bool {
	return li.PriceType == types.PRICE_TYPE_USAGE && li.MeterID != ""
}

// IsOneTime returns true when the line item represents a one-time charge
// (i.e. BillingPeriod == BILLING_PERIOD_ONETIME).
func (li *SubscriptionLineItem) IsOneTime() bool {
	return li.BillingPeriod == types.BILLING_PERIOD_ONETIME
}

// HasCommitmentTimeBuckets returns true when per-bucket commitments are configured.
func (li *SubscriptionLineItem) HasCommitmentTimeBuckets() bool {
	return len(li.CommitmentTimeBuckets) > 0
}

// HasCommitment returns true if the line item has a top-level commitment configured
func (li *SubscriptionLineItem) HasCommitment() bool {
	hasAmountCommitment := li.CommitmentAmount != nil && li.CommitmentAmount.GreaterThan(decimal.Zero)
	hasQuantityCommitment := li.CommitmentQuantity != nil && li.CommitmentQuantity.GreaterThan(decimal.Zero)
	return hasAmountCommitment || hasQuantityCommitment
}

// HasAnyCommitment returns true if the line item has a top-level commitment OR
// per-bucket commitments. Per-bucket commitments bill through the windowed path
// even when there is no top-level commitment (out-of-bucket usage is then billed
// at base rate), so commitment-application gates must use this.
func (li *SubscriptionLineItem) HasAnyCommitment() bool {
	return li.HasCommitment() || li.HasCommitmentTimeBuckets()
}

// GetCommitmentType returns the commitment type for the line item
func (li *SubscriptionLineItem) GetCommitmentType() types.CommitmentType {
	return li.CommitmentType
}

// HasTrueUpEnabled returns true if the line item has true-up enabled at the line item level or
// on any of its commitment time buckets.
func (li *SubscriptionLineItem) HasTrueUpEnabled() bool {
	if li.CommitmentTrueUpEnabled {
		return true
	}
	for _, b := range li.CommitmentTimeBuckets {
		if b.TrueUpEnabled {
			return true
		}
	}
	return false
}

// FromEntList converts a list of Ent SubscriptionLineItems to domain SubscriptionLineItems
func GetLineItemFromEntList(list []*ent.SubscriptionLineItem) []*SubscriptionLineItem {
	if list == nil {
		return nil
	}
	items := make([]*SubscriptionLineItem, len(list))
	for i, item := range list {
		items[i] = SubscriptionLineItemFromEnt(item)
	}
	return items
}

// SubscriptionLineItemFromEnt converts an ent.SubscriptionLineItem to domain SubscriptionLineItem
func SubscriptionLineItemFromEnt(e *ent.SubscriptionLineItem) *SubscriptionLineItem {
	if e == nil {
		return nil
	}

	var meterID, meterDisplayName, displayName string
	var startDate, endDate time.Time
	var subscriptionPhaseID *string
	var addonAssociationID *string

	priceType := lo.FromPtr(e.PriceType)
	if e.MeterID != nil {
		meterID = *e.MeterID
	}
	if e.MeterDisplayName != nil {
		meterDisplayName = *e.MeterDisplayName
	}

	if e.DisplayName != nil {
		displayName = *e.DisplayName
	}
	if e.StartDate != nil {
		startDate = *e.StartDate
	}
	if e.EndDate != nil {
		endDate = *e.EndDate
	}
	if e.SubscriptionPhaseID != nil {
		subscriptionPhaseID = e.SubscriptionPhaseID
	}
	if e.AddonAssociationID != nil {
		addonAssociationID = e.AddonAssociationID
	}

	// Handle commitment fields
	var commitmentType types.CommitmentType
	if e.CommitmentType != nil {
		commitmentType = types.CommitmentType(*e.CommitmentType)
	}

	var commitmentDuration *types.BillingPeriod
	if e.CommitmentDuration != nil {
		cd := types.BillingPeriod(*e.CommitmentDuration)
		commitmentDuration = &cd
	}

	billingPeriodCount := e.BillingPeriodCount
	if billingPeriodCount <= 0 {
		billingPeriodCount = 1
	}
	return &SubscriptionLineItem{
		ID:                      e.ID,
		SubscriptionID:          e.SubscriptionID,
		CustomerID:              e.CustomerID,
		EntityID:                lo.FromPtr(e.EntityID),
		EntityType:              types.SubscriptionLineItemEntityType(e.EntityType),
		PlanDisplayName:         lo.FromPtr(e.PlanDisplayName),
		PriceID:                 e.PriceID,
		PriceType:               priceType,
		MeterID:                 meterID,
		MeterDisplayName:        meterDisplayName,
		PriceUnitID:             nilIfEmpty(e.PriceUnitID),
		PriceUnit:               nilIfEmpty(e.PriceUnit),
		DisplayName:             displayName,
		Quantity:                e.Quantity,
		Currency:                e.Currency,
		BillingPeriod:           e.BillingPeriod,
		BillingPeriodCount:      billingPeriodCount,
		InvoiceCadence:          e.InvoiceCadence,
		StartDate:               startDate,
		EndDate:                 endDate,
		SubscriptionPhaseID:     subscriptionPhaseID,
		AddonAssociationID:      addonAssociationID,
		PredecessorLineItemID:   e.PredecessorLineItemID,
		SuccessorLineItemID:     e.SuccessorLineItemID,
		Metadata:                e.Metadata,
		EnvironmentID:           e.EnvironmentID,
		CommitmentAmount:        e.CommitmentAmount,
		CommitmentQuantity:      e.CommitmentQuantity,
		CommitmentType:          commitmentType,
		CommitmentOverageFactor: e.CommitmentOverageFactor,
		CommitmentTrueUpEnabled: e.CommitmentTrueUpEnabled,
		CommitmentWindowed:      e.CommitmentWindowed,
		CommitmentDuration:      commitmentDuration,
		CommitmentTimeBuckets:   e.CommitmentTimeBuckets,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
		},
	}
}

// GetPeriod returns period start and end dates based on line item dates
func (li *SubscriptionLineItem) GetPeriod(defaultPeriodStart, defaultPeriodEnd time.Time) (time.Time, time.Time) {
	return li.GetPeriodStart(defaultPeriodStart), li.GetPeriodEnd(defaultPeriodEnd)
}

// GetPeriodStart returns the effective billing start for this line item within the given billing period.
// It clips the line item's StartDate against the period boundary: returns max(StartDate, defaultPeriodStart).
// Used to prevent double-billing when a line item was created mid-period.
func (li *SubscriptionLineItem) GetPeriodStart(defaultPeriodStart time.Time) time.Time {
	// If line item has a start date after default period start, use line item start date
	if !li.StartDate.IsZero() && (li.StartDate.After(defaultPeriodStart) || li.StartDate.Equal(defaultPeriodStart)) {
		return li.StartDate
	}
	return defaultPeriodStart
}

// GetPeriodEnd returns the effective billing end for this line item within the given billing period.
// It clips the line item's EndDate against the period boundary: returns min(EndDate, defaultPeriodEnd).
// If EndDate is zero (line item is still active), defaultPeriodEnd is returned.
func (li *SubscriptionLineItem) GetPeriodEnd(defaultPeriodEnd time.Time) time.Time {
	// If line item has an end date before default period end, use line item end date
	if !li.EndDate.IsZero() && (li.EndDate.Before(defaultPeriodEnd) || li.EndDate.Equal(defaultPeriodEnd)) {
		return li.EndDate
	}
	return defaultPeriodEnd
}

func nilIfEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}
