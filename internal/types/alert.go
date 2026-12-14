package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Default threshold for wallet alerts
// const WalletBalanceAlertThreshold = 0.5

// AlertState represents the current state of a wallet alert
type AlertState string

const (
	AlertStateOk      AlertState = "ok"
	AlertStateInfo    AlertState = "info"
	AlertStateWarning AlertState = "warning"
	AlertStateInAlarm AlertState = "in_alarm"
)

type AlertType string

const (
	AlertTypeLowOngoingBalance    AlertType = "low_ongoing_balance"
	AlertTypeLowCreditBalance     AlertType = "low_credit_balance"
	AlertTypeFeatureWalletBalance AlertType = "feature_wallet_balance"

	// Subscription spend notification alert types (alert_settings table)
	AlertTypeSubscriptionSpend         AlertType = "subscription_spend"
	AlertTypeSubscriptionLineItemSpend AlertType = "subscription_line_item_spend"
	AlertTypeSubscriptionGroupSpend    AlertType = "subscription_group_spend"

	// Entitlement grant alert types (FLE-959). Fired by the alert workflow
	// against `alert_logs` when a grant crosses a configured threshold or
	// hits exhaustion. See ERD §7.3.
	AlertTypeEntitlementGrantThreshold AlertType = "entitlement_grant_threshold"
	AlertTypeEntitlementGrantExhausted AlertType = "entitlement_grant_exhausted"
)

// AlertEntityType represents the type of entity for alerts
type AlertEntityType string

const (
	AlertEntityTypeWallet  AlertEntityType = "wallet"
	AlertEntityTypeFeature AlertEntityType = "feature"

	// Currently creatable via dto.CreateAlertSettingsRequest.Validate() (alert_settings table); wallet
	// TODO: To add support for feature/wallet alerts in alert_settings table
	AlertEntityTypeSubscription         AlertEntityType = "subscription"
	AlertEntityTypeSubscriptionLineItem AlertEntityType = "subscription_line_item"
	AlertEntityTypeGroup                AlertEntityType = "group"

	// AlertEntityTypeEntitlementGrant identifies alert rows written by the
	// FLE-959 grant lifecycle (threshold + exhaustion transitions). Not
	// creatable via CreateAlertSettingsRequest; the workflow writes these
	// directly. See ERD §7.3.
	AlertEntityTypeEntitlementGrant AlertEntityType = "entitlement_grant"
)

// allAlertEntityTypes lists every value this type can hold, across both alert pipelines
var allAlertEntityTypes = []AlertEntityType{
	AlertEntityTypeWallet,
	AlertEntityTypeFeature,
	AlertEntityTypeSubscription,
	AlertEntityTypeSubscriptionLineItem,
	AlertEntityTypeGroup,
	AlertEntityTypeEntitlementGrant,
}

// SupportsAlertSettings identifies entities that accept spend alert configuration.
func (aet AlertEntityType) SupportsAlertSettings() bool {
	return aet == AlertEntityTypeSubscription || aet == AlertEntityTypeSubscriptionLineItem || aet == AlertEntityTypeGroup
}

func (aet AlertEntityType) Validate() error {
	if !lo.Contains(allAlertEntityTypes, aet) {
		return ierr.NewError("invalid alert entity type").
			WithHint("Please provide a valid alert entity type").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// IsSubscriptionRootedAlert reports whether the row hangs off a subscription — either directly or
// via its parent. The "above only" threshold rule applies to these rows; wallet/feature rows added
// later won't match, so they keep their own conditions without any change here.
func IsSubscriptionRootedAlert(entityType, parentEntityType AlertEntityType) bool {
	return entityType == AlertEntityTypeSubscription || parentEntityType == AlertEntityTypeSubscription
}

// Values lets the ent schema bind entity_type/parent_entity_type to this type via GoType. It
// returns the full value set on purpose: the DB enum stays wide so adding wallet/entitlement alerts
// later needs no migration, while the CRUD narrows what's actually creatable.
func (AlertEntityType) Values() []string {
	values := make([]string, len(allAlertEntityTypes))
	for i, v := range allAlertEntityTypes {
		values[i] = string(v)
	}
	return values
}

func (at AlertType) Validate() error {
	allowedTypes := []AlertType{
		AlertTypeLowOngoingBalance,
		AlertTypeLowCreditBalance,
		AlertTypeFeatureWalletBalance,
		AlertTypeSubscriptionSpend,
		AlertTypeSubscriptionLineItemSpend,
		AlertTypeSubscriptionGroupSpend,
		AlertTypeEntitlementGrantThreshold,
		AlertTypeEntitlementGrantExhausted,
	}
	if !lo.Contains(allowedTypes, at) {
		return ierr.NewError("invalid alert type").
			WithHint("Please provide a valid alert type").
			Mark(ierr.ErrValidation)
	}
	return nil
}

type AlertInfo struct {
	AlertSettings *AlertSettings  `json:"alert_settings,omitempty"`
	ValueAtTime   decimal.Decimal `json:"value_at_time" swaggertype:"string"`
	Timestamp     time.Time       `json:"timestamp"`
}

// AlertLogFilter represents filters for alert log queries
type AlertLogFilter struct {
	*QueryFilter
	*TimeRangeFilter

	// filters allows complex filtering based on multiple fields
	Filters     []*FilterCondition `json:"filters,omitempty" form:"filters" validate:"omitempty"`
	Sort        []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`
	EntityType  AlertEntityType    `json:"entity_type,omitempty" form:"entity_type" validate:"omitempty"`
	EntityID    string             `json:"entity_id,omitempty" form:"entity_id" validate:"omitempty"`
	AlertType   AlertType          `json:"alert_type,omitempty" form:"alert_type" validate:"omitempty"`
	AlertStatus AlertState         `json:"alert_status,omitempty" form:"alert_status" validate:"omitempty"`
	CustomerID  string             `json:"customer_id,omitempty" form:"customer_id" validate:"omitempty"`
	Expand      *string            `json:"expand,omitempty" form:"expand" validate:"omitempty"`
}

// NewDefaultAlertLogFilter creates a new AlertLogFilter with default values
func NewDefaultAlertLogFilter() *AlertLogFilter {
	return &AlertLogFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitAlertLogFilter creates a new AlertLogFilter with no pagination limits
func NewNoLimitAlertLogFilter() *AlertLogFilter {
	return &AlertLogFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the alert log filter
func (f *AlertLogFilter) Validate() error {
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

	if f.AlertType != "" {
		if err := f.AlertType.Validate(); err != nil {
			return err
		}
	}

	if f.EntityType != "" {
		if err := f.EntityType.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// GetLimit implements BaseFilter interface
func (f *AlertLogFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *AlertLogFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetExpand returns the Expand for the filter
func (f *AlertLogFilter) GetExpand() Expand {
	if f.Expand == nil || *f.Expand == "" {
		return NewExpand("")
	}
	return NewExpand(*f.Expand)
}

// AlertSettingsFilter represents filters for querying the alert_settings table
// (subscription / subscription_line_item / group spend alert configurations).
type AlertSettingsFilter struct {
	*QueryFilter
	*TimeRangeFilter

	// filters allows complex filtering based on multiple fields
	Filters []*FilterCondition `json:"filters,omitempty" form:"filters" validate:"omitempty"`
	Sort    []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`

	EntityType       AlertEntityType `json:"entity_type,omitempty" form:"entity_type" validate:"omitempty"`
	EntityID         string          `json:"entity_id,omitempty" form:"entity_id" validate:"omitempty"`
	EntityIDs        []string        `json:"entity_ids,omitempty" form:"entity_ids" validate:"omitempty"`
	ParentEntityType AlertEntityType `json:"parent_entity_type,omitempty" form:"parent_entity_type" validate:"omitempty"`
	ParentEntityID   string          `json:"parent_entity_id,omitempty" form:"parent_entity_id" validate:"omitempty"`
	ParentEntityIDs  []string        `json:"parent_entity_ids,omitempty" form:"parent_entity_ids" validate:"omitempty"`
	Enabled          *bool           `json:"enabled,omitempty" form:"enabled" validate:"omitempty"`
	Expand           *string         `json:"expand,omitempty" form:"expand" validate:"omitempty"`
}

// NewDefaultAlertSettingsFilter creates a new AlertSettingsFilter with default pagination
func NewDefaultAlertSettingsFilter() *AlertSettingsFilter {
	return &AlertSettingsFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitAlertSettingsFilter creates a new AlertSettingsFilter with no pagination limits
func NewNoLimitAlertSettingsFilter() *AlertSettingsFilter {
	return &AlertSettingsFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the alert settings filter
func (f *AlertSettingsFilter) Validate() error {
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

	if f.EntityType != "" {
		if err := f.EntityType.Validate(); err != nil {
			return err
		}
	}

	if f.ParentEntityType != "" {
		if err := f.ParentEntityType.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// GetLimit implements BaseFilter interface
func (f *AlertSettingsFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *AlertSettingsFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetStatus implements BaseFilter interface
func (f *AlertSettingsFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetSort implements BaseFilter interface
func (f *AlertSettingsFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *AlertSettingsFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// IsUnlimited implements BaseFilter interface
func (f *AlertSettingsFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// GetExpand returns the Expand for the filter
func (f *AlertSettingsFilter) GetExpand() Expand {
	if f.Expand == nil || *f.Expand == "" {
		return NewExpand("")
	}
	return NewExpand(*f.Expand)
}

type AlertSettings struct {
	Critical           *AlertThreshold    `json:"critical"`
	Warning            *AlertThreshold    `json:"warning"`
	Info               *AlertThreshold    `json:"info"`
	AlertEnabled       *bool              `json:"alert_enabled"`
	AlertThresholdType AlertThresholdType `json:"alert_threshold_type,omitempty"`
}

func (at *AlertSettings) Validate() error {
	// Unset type defaults to and is persisted as absolute — pre-existing wallet/tenant
	// configs have no type stored and must keep evaluating as absolute without a migration.
	if at.AlertThresholdType == "" {
		at.AlertThresholdType = AlertThresholdTypeAbsolute
	}
	if at.AlertThresholdType != AlertThresholdTypeAbsolute && at.AlertThresholdType != AlertThresholdTypePercentage {
		return ierr.NewError("invalid threshold type").
			WithHint("Please provide a valid threshold type: absolute or percentage").
			Mark(ierr.ErrValidation)
	}
	// If alert_enabled is true, at least one threshold must be provided
	if at.AlertEnabled != nil && *at.AlertEnabled {
		if at.Critical == nil && at.Warning == nil && at.Info == nil {
			return ierr.NewError("at least one threshold (critical, warning, or info) is required when alert_enabled is true").
				WithHint("Please provide at least one threshold configuration").
				Mark(ierr.ErrValidation)
		}
	}

	if at.AlertThresholdType == AlertThresholdTypePercentage {
		if at.Critical != nil && (at.Critical.Threshold.LessThan(decimal.Zero) || at.Critical.Threshold.GreaterThan(decimal.NewFromInt(100))) {
			return ierr.NewError("critical percentage threshold must be between 0 and 100").
				WithHint("Please provide a critical percentage threshold between 0 and 100").
				Mark(ierr.ErrValidation)
		}
		if at.Warning != nil && (at.Warning.Threshold.LessThan(decimal.Zero) || at.Warning.Threshold.GreaterThan(decimal.NewFromInt(100))) {
			return ierr.NewError("warning percentage threshold must be between 0 and 100").
				WithHint("Please provide a warning percentage threshold between 0 and 100").
				Mark(ierr.ErrValidation)
		}
		if at.Info != nil && (at.Info.Threshold.LessThan(decimal.Zero) || at.Info.Threshold.GreaterThan(decimal.NewFromInt(100))) {
			return ierr.NewError("info percentage threshold must be between 0 and 100").
				WithHint("Please provide an info percentage threshold between 0 and 100").
				Mark(ierr.ErrValidation)
		}
	}

	// Validate critical threshold if provided
	if at.Critical != nil {
		// critical condition must be provided either above or below
		if at.Critical.Condition != AlertConditionAbove && at.Critical.Condition != AlertConditionBelow {
			return ierr.NewError("critical threshold condition must be either above or below").
				WithHint("Please provide a valid critical threshold condition").
				Mark(ierr.ErrValidation)
		}
	}

	// Validate warning threshold if provided
	if at.Warning != nil {
		// If warning is provided, critical must also be provided for validation
		if at.Critical == nil {
			return ierr.NewError("critical threshold is required when warning threshold is provided").
				WithHint("Please provide a critical threshold").
				Mark(ierr.ErrValidation)
		}
		switch at.Critical.Condition {
		case AlertConditionAbove:
			// warning threshold must be less than critical threshold
			if at.Warning.Threshold.GreaterThan(at.Critical.Threshold) {
				return ierr.NewError("warning threshold must be less than critical threshold").
					WithHint("Please provide a valid warning threshold").
					Mark(ierr.ErrValidation)
			}
			// warning condition must be same as critical condition
			if at.Warning.Condition != at.Critical.Condition {
				return ierr.NewError("warning condition must be same as critical condition").
					WithHint("Please provide a valid warning condition").
					Mark(ierr.ErrValidation)
			}
		case AlertConditionBelow:
			// warning threshold must be greater than critical threshold
			if at.Warning.Threshold.LessThan(at.Critical.Threshold) {
				return ierr.NewError("warning threshold must be greater than critical threshold").
					WithHint("Please provide a valid warning threshold").
					Mark(ierr.ErrValidation)
			}
			// warning condition must be same as critical condition
			if at.Warning.Condition != at.Critical.Condition {
				return ierr.NewError("warning condition must be same as critical condition").
					WithHint("Please provide a valid warning condition").
					Mark(ierr.ErrValidation)
			}
		}
	}

	// Validate info threshold if provided - Info can stand alone!
	if at.Info != nil {
		// Info condition must be valid
		if at.Info.Condition != AlertConditionAbove && at.Info.Condition != AlertConditionBelow {
			return ierr.NewError("info threshold condition must be either above or below").
				WithHint("Please provide a valid info threshold condition").
				Mark(ierr.ErrValidation)
		}

		// If warning exists, validate info against warning
		if at.Warning != nil {
			// Both must use the same condition
			if at.Info.Condition != at.Warning.Condition {
				return ierr.NewError("info condition must be same as warning condition").
					WithHint("Please provide a valid info condition").
					Mark(ierr.ErrValidation)
			}

			switch at.Warning.Condition {
			case AlertConditionAbove:
				// info threshold must be less than warning threshold
				if at.Info.Threshold.GreaterThan(at.Warning.Threshold) {
					return ierr.NewError("info threshold must be less than warning threshold").
						WithHint("Please provide a valid info threshold").
						Mark(ierr.ErrValidation)
				}
			case AlertConditionBelow:
				// info threshold must be greater than warning threshold
				if at.Info.Threshold.LessThan(at.Warning.Threshold) {
					return ierr.NewError("info threshold must be greater than warning threshold").
						WithHint("Please provide a valid info threshold").
						Mark(ierr.ErrValidation)
				}
			}
		} else if at.Critical != nil {
			// If critical exists but no warning, validate info against critical
			if at.Info.Condition != at.Critical.Condition {
				return ierr.NewError("info condition must be same as critical condition").
					WithHint("Please provide a valid info condition").
					Mark(ierr.ErrValidation)
			}

			switch at.Critical.Condition {
			case AlertConditionAbove:
				// info threshold must be less than critical threshold
				if at.Info.Threshold.GreaterThan(at.Critical.Threshold) {
					return ierr.NewError("info threshold must be less than critical threshold").
						WithHint("Please provide a valid info threshold").
						Mark(ierr.ErrValidation)
				}
			case AlertConditionBelow:
				// info threshold must be greater than critical threshold
				if at.Info.Threshold.LessThan(at.Critical.Threshold) {
					return ierr.NewError("info threshold must be greater than critical threshold").
						WithHint("Please provide a valid info threshold").
						Mark(ierr.ErrValidation)
				}
			}
		}
		// If neither critical nor warning exist, info can stand alone - no validation needed
	}

	return nil
}

type AlertThreshold struct {
	Threshold decimal.Decimal `json:"threshold" swaggertype:"string"`
	Condition AlertCondition  `json:"condition"`
}

func (at *AlertThreshold) Validate() error {
	if at.Condition == "" {
		return ierr.NewError("alert threshold condition is required").
			WithHint("Please provide a valid alert threshold condition").
			Mark(ierr.ErrValidation)
	}
	if at.Condition != AlertConditionAbove && at.Condition != AlertConditionBelow {
		return ierr.NewError("alert threshold condition must be either above or below").
			WithHint("Please provide a valid alert threshold condition").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// AlertThresholdType distinguishes a threshold expressed as an absolute
// credit amount from one expressed as a percentage of topped up credits.
// Empty value is treated as AlertThresholdTypeAbsolute.
type AlertThresholdType string

const (
	AlertThresholdTypeAbsolute   AlertThresholdType = "absolute"
	AlertThresholdTypePercentage AlertThresholdType = "percentage"
)

type AlertCondition string

const (
	AlertConditionAbove AlertCondition = "above"
	AlertConditionBelow AlertCondition = "below"
)

func (ac AlertCondition) Validate() error {
	allowedConditions := []AlertCondition{
		AlertConditionAbove,
		AlertConditionBelow,
	}
	if !lo.Contains(allowedConditions, ac) {
		return ierr.NewError("invalid alert condition").
			WithHint("Please provide a valid alert condition").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// AlertStatus determines the alert status based on ongoing balance vs alert settings
func (At *AlertSettings) AlertState(ongoingBalance decimal.Decimal) (AlertState, error) {
	// Determine which condition to use (check critical first, then warning, then info)
	var condition AlertCondition
	if At.Critical != nil {
		condition = At.Critical.Condition
	} else if At.Warning != nil {
		condition = At.Warning.Condition
	} else if At.Info != nil {
		condition = At.Info.Condition
	} else {
		return "", ierr.NewError("Alert State determination failed - no thresholds configured").
			WithHint("Please provide at least one threshold").
			Mark(ierr.ErrValidation)
	}

	switch condition {
	case AlertConditionAbove:
		// Check in order of severity: critical > warning > info > ok
		if At.Critical != nil && ongoingBalance.GreaterThanOrEqual(At.Critical.Threshold) {
			return AlertStateInAlarm, nil
		}
		if At.Warning != nil && ongoingBalance.GreaterThanOrEqual(At.Warning.Threshold) {
			return AlertStateWarning, nil
		}
		if At.Info != nil && ongoingBalance.GreaterThanOrEqual(At.Info.Threshold) {
			return AlertStateInfo, nil
		}
		return AlertStateOk, nil

	case AlertConditionBelow:
		// Check in order of severity: critical > warning > info > ok
		if At.Critical != nil && ongoingBalance.LessThanOrEqual(At.Critical.Threshold) {
			return AlertStateInAlarm, nil
		}
		if At.Warning != nil && ongoingBalance.LessThanOrEqual(At.Warning.Threshold) {
			return AlertStateWarning, nil
		}
		if At.Info != nil && ongoingBalance.LessThanOrEqual(At.Info.Threshold) {
			return AlertStateInfo, nil
		}
		return AlertStateOk, nil
	}

	return "", ierr.NewError("Alert State determination failed").
		WithHint("Please provide a valid alert settings").
		Mark(ierr.ErrValidation)
}

func (at *AlertSettings) IsAlertEnabled() bool {
	return at.AlertEnabled != nil && *at.AlertEnabled
}

// AlertToggleConfig is the tenant-wide on/off used by settings that have no
// tenant-level thresholds (subscription spend and entitlement grant alerts —
// thresholds for those live per-row in alert_settings or per-grant).
type AlertToggleConfig struct {
	AlertEnabled *bool `json:"alert_enabled"`
}

func (c AlertToggleConfig) Validate() error { return nil }

func (c *AlertToggleConfig) IsAlertEnabled() bool {
	return c != nil && c.AlertEnabled != nil && *c.AlertEnabled
}
