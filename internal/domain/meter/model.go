package meter

import (
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/schema"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type Meter struct {
	// ID is the unique identifier for the meter
	ID string `db:"id" json:"id"`

	// EventName is the unique identifier for the event that this meter is tracking
	// It is a mandatory field in the events table and hence being used as the primary matching field
	// We can have multiple meters tracking the same event but with different filters and aggregation
	EventName string `db:"event_name" json:"event_name"`

	// Name is the display name of the meter
	Name string `db:"name" json:"name"`

	// Aggregation defines the aggregation type and field for the meter
	// It is used to aggregate the events into a single value for calculating the usage
	Aggregation Aggregation `db:"aggregation" json:"aggregation"`

	// Filters define the criteria for the meter to be applied on the events before aggregation
	// It also defines the possible values on which later the charges will be applied
	Filters []Filter `db:"filters" json:"filters"`

	// FilterExpression is an optional CEL expression over the whole event that must be true, on top
	// of the filters, for the event to count. For ex event.hour >= 18, in UTC
	FilterExpression string `db:"filter_expression" json:"filter_expression,omitempty"`

	// ResetUsage defines whether the usage should be reset periodically or not
	// For ex meters tracking total storage used do not get reset but meters tracking
	// total API requests do.
	ResetUsage types.ResetUsage `db:"reset_usage" json:"reset_usage"`

	// EnvironmentID is the environment identifier for the meter
	EnvironmentID string `db:"environment_id" json:"environment_id"`

	// BaseModel is the base model for the meter
	types.BaseModel
}

type Filter struct {
	// Key is the key for the filter from $event.properties
	// Currently we support only first level keys in the properties and not nested keys
	Key string `json:"key"`

	// Values are the possible values for the filter to be considered for the meter
	// For ex "model_name" could have values "o1-mini", "gpt-4o" etc
	Values []string `json:"values"`

	// Exclude skips this meter when the property matches any listed value.
	// Missing properties pass exclusions. By default, every filter must match.
	Exclude bool `json:"exclude,omitempty"`
}

type Aggregation struct {
	Type types.AggregationType `json:"type"`

	// Field is the key in $event.properties on which the aggregation is to be applied
	// For ex if the aggregation type is sum for API usage, the field could be "duration_ms"
	// Ignored when Expression is set.
	Field string `json:"field,omitempty"`

	// Expression is an optional CEL expression to compute per-event quantity from event.properties.
	// When set, it replaces Field-based extraction. Property names are used directly (e.g., token * duration * pixel).
	Expression string `json:"expression,omitempty"`

	// Multiplier is the multiplier for the aggregation
	// For ex if the aggregation type is sum_with_multiplier for API usage, the multiplier could be 1000
	// to scale up by a factor of 1000. If not provided, it will be null.
	Multiplier *decimal.Decimal `json:"multiplier,omitempty" swaggertype:"string"`

	// BucketSize windows the aggregation: the meter aggregates within each window
	// and the window results are summed.
	//
	// Deprecated: configure bucket_size on the price instead. Still read and
	// honoured — meters that carry it keep billing exactly as before, and new
	// meters may still set it — but a price-level bucket_size takes precedence
	// and is the only place new configuration should go. See
	// price.ResolveBucketSize.
	BucketSize types.WindowSize `json:"bucket_size,omitempty" extensions:"x-speakeasy-deprecation-message=Deprecated: set bucket_size on the price instead. Still honoured for existing meters."`

	// GroupBy is the property name in event.properties to group by before aggregating.
	// Requires MAX aggregation. Windowing comes from the price, so this no longer
	// implies a meter-level bucket_size.
	// When set, aggregation is applied per unique value of this property within each bucket,
	// then the per-group results are summed to produce the bucket total.
	GroupBy string `json:"group_by,omitempty"`
}

// FromEnt converts an Ent Meter to a domain Meter
func FromEnt(e *ent.Meter) *Meter {
	if e == nil {
		return nil
	}

	// Convert filters from schema to domain model
	filters := make([]Filter, len(e.Filters))
	for i, f := range e.Filters {
		filters[i] = Filter{
			Key:     f.Key,
			Values:  f.Values,
			Exclude: f.Exclude,
		}
	}

	return &Meter{
		ID:        e.ID,
		EventName: e.EventName,
		Name:      e.Name,
		Aggregation: Aggregation{
			Type:       e.Aggregation.Type,
			Field:      e.Aggregation.Field,
			Expression: e.Aggregation.Expression,
			Multiplier: e.Aggregation.Multiplier,
			BucketSize: e.Aggregation.BucketSize,
			GroupBy:    e.Aggregation.GroupBy,
		},
		Filters:          filters,
		FilterExpression: e.FilterExpression,
		ResetUsage:       types.ResetUsage(e.ResetUsage),
		EnvironmentID:    e.EnvironmentID,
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

// FromEntList converts a list of Ent Meters to domain Meters
func FromEntList(list []*ent.Meter) []*Meter {
	if list == nil {
		return nil
	}
	meters := make([]*Meter, len(list))
	for i, item := range list {
		meters[i] = FromEnt(item)
	}
	return meters
}

// ToEntFilters converts domain Filters to Ent Filters
func (m *Meter) ToEntFilters() []schema.MeterFilter {
	if len(m.Filters) == 0 {
		return nil
	}
	filters := make([]schema.MeterFilter, len(m.Filters))
	for i, f := range m.Filters {
		filters[i] = schema.MeterFilter{
			Key:     f.Key,
			Values:  f.Values,
			Exclude: f.Exclude,
		}
	}
	return filters
}

// ToEntAggregation converts domain Aggregation to Ent Aggregation
func (m *Meter) ToEntAggregation() schema.MeterAggregation {
	return schema.MeterAggregation{
		Type:       m.Aggregation.Type,
		Field:      m.Aggregation.Field,
		Expression: m.Aggregation.Expression,
		Multiplier: m.Aggregation.Multiplier,
		BucketSize: m.Aggregation.BucketSize,
		GroupBy:    m.Aggregation.GroupBy,
	}
}

// Validate validates the meter configuration
func (m *Meter) Validate() error {
	if m.ID == "" {
		return ierr.NewError("id is required").
			WithHint("Please provide a valid meter ID").
			Mark(ierr.ErrValidation)
	}
	if m.Name == "" {
		return ierr.NewError("name is required").
			WithHint("Please provide a name for the meter").
			Mark(ierr.ErrValidation)
	}
	if m.EventName == "" {
		return ierr.NewError("event_name is required").
			WithHint("Please specify the event name to track").
			Mark(ierr.ErrValidation)
	}
	if !m.Aggregation.Type.Validate() {
		return ierr.NewError("invalid aggregation type").
			WithHint("Please provide a valid aggregation type").
			WithReportableDetails(map[string]interface{}{
				"aggregation_type": m.Aggregation.Type,
			}).
			Mark(ierr.ErrValidation)
	}
	// For types that require a value: either Field OR Expression must be set
	if m.Aggregation.Type.RequiresField() && m.Aggregation.Field == "" && m.Aggregation.Expression == "" {
		return ierr.NewError("field or expression is required for aggregation type").
			WithHint("Please specify a field or expression for this aggregation type").
			WithReportableDetails(map[string]interface{}{
				"aggregation_type": m.Aggregation.Type,
			}).
			Mark(ierr.ErrValidation)
	}
	// CEL expression is only meaningful on aggregations that compute a numeric
	// per-event qty and then aggregate over a window. Reject combinations that
	// either ignore the qty (COUNT), need a discriminator string
	// (COUNT_UNIQUE), or carry their own multi-field semantics
	// (SUM_WITH_MULTIPLIER, WEIGHTED_SUM).
	if m.Aggregation.Expression != "" {
		if !m.Aggregation.Type.SupportsExpression() {
			return ierr.NewError("aggregation type does not support expression").
				WithHint("Use SUM, AVG, MAX or LATEST when providing an expression").
				WithReportableDetails(map[string]interface{}{
					"aggregation_type": m.Aggregation.Type,
				}).
				Mark(ierr.ErrValidation)
		}
		if m.Aggregation.Field != "" {
			return ierr.NewError("field and expression are mutually exclusive").
				WithHint("Provide either field or expression, not both").
				Mark(ierr.ErrValidation)
		}
	}
	if m.Aggregation.Type == types.AggregationSumWithMultiplier {
		if m.Aggregation.Multiplier == nil {
			return ierr.NewError("multiplier is required for SUM_WITH_MULTIPLIER").
				WithHint("Please provide a multiplier value").
				Mark(ierr.ErrValidation)
		}
		if m.Aggregation.Multiplier.LessThanOrEqual(decimal.NewFromFloat(0)) {
			return ierr.NewError("invalid multiplier value").
				WithHint("Multiplier must be greater than zero").
				WithReportableDetails(map[string]interface{}{
					"multiplier": m.Aggregation.Multiplier,
				}).
				Mark(ierr.ErrValidation)
		}
	}
	// Validate bucket_size is only used with MAX or SUM aggregation
	if m.Aggregation.BucketSize != "" && m.Aggregation.Type != types.AggregationMax && m.Aggregation.Type != types.AggregationSum {
		return ierr.NewError("bucket_size can only be used with MAX or SUM aggregation").
			WithHint("BucketSize is only valid for MAX or SUM aggregation type").
			WithReportableDetails(map[string]interface{}{
				"aggregation_type": m.Aggregation.Type,
				"bucket_size":      m.Aggregation.BucketSize,
			}).
			Mark(ierr.ErrValidation)
	}
	// If bucket_size is provided for MAX or SUM aggregation, validate it's a valid window size
	if m.IsBucketedMaxMeter() || m.IsBucketedSumMeter() {
		if err := m.Aggregation.BucketSize.Validate(); err != nil {
			return ierr.NewError("invalid bucket_size").
				WithHint("Please provide a valid window size for bucket_size").
				WithReportableDetails(map[string]interface{}{
					"bucket_size": m.Aggregation.BucketSize,
				}).
				Mark(ierr.ErrValidation)
		}
	}
	// group_by is a measurement dimension: aggregate per unique value, then sum
	// the per-group results. It requires MAX, but no longer requires a
	// meter-level bucket_size — bucketing now lives on the price, and new meters
	// cannot set one at all. Coupling the two here would make per-group pricing
	// unconfigurable for every meter created from now on.
	if m.Aggregation.GroupBy != "" && m.Aggregation.Type != types.AggregationMax {
		return ierr.NewError("group_by can only be used with MAX aggregation").
			WithHint("GroupBy is only valid for MAX aggregation type").
			WithReportableDetails(map[string]interface{}{
				"aggregation_type": m.Aggregation.Type,
				"group_by":         m.Aggregation.GroupBy,
			}).
			Mark(ierr.ErrValidation)
	}

	for _, filter := range m.Filters {
		if err := filter.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks that a meter filter specifies a property and at least one value.
func (filter Filter) Validate() error {
	if filter.Key == "" {
		return ierr.NewError("filter key cannot be empty").
			WithHint("Please provide a key for each filter").
			Mark(ierr.ErrValidation)
	}
	if len(filter.Values) == 0 {
		return ierr.NewError("filter values cannot be empty").
			WithHint("Please provide at least one value for each filter").
			WithReportableDetails(map[string]interface{}{
				"filter_key": filter.Key,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// IsBucketedMaxMeter returns true if this is a max aggregation meter with bucket size
func (m *Meter) IsBucketedMaxMeter() bool {
	return m.Aggregation.Type == types.AggregationMax && m.Aggregation.BucketSize != ""
}

// IsBucketedSumMeter returns true if this is a sum aggregation meter with bucket size
func (m *Meter) IsBucketedSumMeter() bool {
	return m.Aggregation.Type == types.AggregationSum && m.Aggregation.BucketSize != ""
}

// HasBucketSize returns true if this meter has a bucket size configured
func (m *Meter) HasBucketSize() bool {
	return m.Aggregation.BucketSize != ""
}

// HasGroupBy returns true if this meter has a group_by property configured
func (m *Meter) HasGroupBy() bool {
	return m.Aggregation.GroupBy != ""
}

// Constructor for creating new meters with defaults
func NewMeter(name string, tenantID, createdBy string) *Meter {
	now := clock.Now()
	return &Meter{
		ID:   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name: name,
		BaseModel: types.BaseModel{
			TenantID:  tenantID,
			CreatedAt: now,
			UpdatedAt: now,
			CreatedBy: createdBy,
			UpdatedBy: createdBy,
			Status:    types.StatusPublished,
		},
		Filters:    []Filter{},
		ResetUsage: types.ResetUsageBillingPeriod,
	}
}

// InclusionFilters returns the positive property constraints for raw usage queries.
func (m *Meter) InclusionFilters() map[string][]string {
	var included map[string][]string
	for _, f := range m.Filters {
		if f.Exclude {
			continue
		}
		if included == nil {
			included = make(map[string][]string)
		}
		included[f.Key] = f.Values
	}
	return included
}

// UsageQueryFilters returns the property filters that a query for this meter's usage has to apply.
// A meter with an expression has none: its usage passed the filters when each event was counted, and
// applying them again would drop usage from before a filter was added.
func (m *Meter) UsageQueryFilters() map[string][]string {
	if m.UsesExpression() {
		return nil
	}
	return m.InclusionFilters()
}

// UsesExpression reports whether metering this meter runs CEL, which a query over raw events cannot do.
func (m *Meter) UsesExpression() bool {
	return m.FilterExpression != "" || m.Aggregation.Expression != ""
}

// ExclusionFilters combines values because one exclusion match is sufficient.
func (m *Meter) ExclusionFilters() map[string][]string {
	var excluded map[string][]string
	for _, f := range m.Filters {
		if !f.Exclude {
			continue
		}
		if excluded == nil {
			excluded = make(map[string][]string)
		}
		excluded[f.Key] = append(excluded[f.Key], f.Values...)
	}
	return excluded
}
