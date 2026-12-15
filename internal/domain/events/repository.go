package events

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

type Repository interface {
	InsertEvent(ctx context.Context, event *Event) error
	BulkInsertEvents(ctx context.Context, events []*Event) error
	GetUsage(ctx context.Context, params *UsageParams) (*AggregationResult, error)
	GetEvents(ctx context.Context, params *GetEventsParams) ([]*Event, uint64, error)
	// ListEventsByID returns unmerged events-table rows for the customer's event id with timestamp in window, newest ingested_at first.
	ListEventsByID(ctx context.Context, externalCustomerID, eventID string, window TimeRange, limit int) ([]*Event, error)

	// Monitoring methods
	GetTotalEventCount(ctx context.Context, startTime, endTime time.Time, windowSize types.WindowSize) (*EventCountResult, error)
}

// RawEventRepository defines operations for raw events
type RawEventRepository interface {
	// FindRawEvents finds raw events with filtering and keyset pagination
	FindRawEvents(ctx context.Context, params *FindRawEventsParams) ([]*RawEvent, error)

	// FindUnprocessedRawEvents finds raw events that haven't been processed yet
	// Uses ANTI JOIN with feature_usage table to exclude already processed events
	FindUnprocessedRawEvents(ctx context.Context, params *FindRawEventsParams) ([]*RawEvent, *KeysetCursor, error)
}

type UsageParams struct {
	ExternalCustomerID      string                `json:"external_customer_id"`
	ExternalCustomerIDs     []string              `json:"-" form:"-"`
	CustomerID              string                `json:"customer_id"`
	EventName               string                `json:"event_name" validate:"required"`
	PropertyName            string                `json:"property_name" validate:"required"`
	AggregationType         types.AggregationType `json:"aggregation_type" validate:"required"`
	WindowSize              types.WindowSize      `json:"window_size"`
	BucketSize              types.WindowSize      `json:"bucket_size,omitempty"` // For windowed MAX aggregation
	StartTime               time.Time             `json:"start_time" validate:"required"`
	EndTime                 time.Time             `json:"end_time" validate:"required"`
	Filters                 map[string][]string   `json:"filters"`
	ExcludedPropertyFilters map[string][]string   `json:"excluded_property_filters,omitempty"`
	Multiplier              *decimal.Decimal      `json:"multiplier,omitempty" validate:"omitempty,gt=0"`
	// BillingAnchor enables custom monthly billing periods for usage aggregation.
	//
	// Behavior by WindowSize:
	// - MONTH + BillingAnchor: Custom monthly periods (e.g., 5th to 5th of each month)
	// - MONTH + nil: Standard calendar months (1st to 1st of each month)
	// - DAY/HOUR/WEEK/etc: BillingAnchor is ignored, uses standard windows
	//
	// Precision: Day-level granularity is used for simplicity and predictability (time is ignored)
	// Example: BillingAnchor = 2024-03-05 (any time on March 5th)
	//   - Creates monthly buckets starting on the 5th of each month
	//
	// Use cases:
	// - Subscription billing periods that don't align with calendar months
	// - Custom business cycles (fiscal months, quarterly periods)
	// - Multi-tenant billing with different anchor dates per customer
	BillingAnchor *time.Time `json:"billing_anchor,omitempty"`
	// Timezone is the customer's IANA timezone name used to align
	// window function queries (daily/monthly resets) with local time.
	// Empty string or "UTC" means standard UTC windows (default for all existing data).
	Timezone string `json:"timezone,omitempty"`
	// GroupBy lists the analytics group_by dimensions.
	//   - "source"        — group by event source
	//   - "properties.X"  — group by JSON property X
	// Naming matches UsageAnalyticsParams.GroupBy + MeterUsageQueryParams.GroupBy.
	// Currently only supported for MAX aggregation with bucket_size; the events
	// repo's per-row SQL consumes the first dim for legacy single-property
	// grouping (multi-dim support is on the bucketed-meter path).
	GroupBy []string `json:"group_by,omitempty"`
}

type GetEventsParams struct {
	ExternalCustomerID      string              `json:"external_customer_id"`
	EventName               string              `json:"event_name" validate:"required"`
	EventID                 string              `json:"event_id"`
	StartTime               time.Time           `json:"start_time" validate:"required"`
	EndTime                 time.Time           `json:"end_time" validate:"required"`
	IterFirst               *EventIterator      `json:"iter_first"`
	IterLast                *EventIterator      `json:"iter_last"`
	PageSize                int                 `json:"page_size"`
	PropertyFilters         map[string][]string `json:"property_filters,omitempty"`
	ExcludedPropertyFilters map[string][]string `json:"excluded_property_filters,omitempty"`
	Offset                  int                 `json:"offset"`
	Source                  string              `json:"source"`
	Sort                    *string             `json:"sort"`
	Order                   *string             `json:"order"`
	CountTotal              bool                `json:"count_total"`
}

type UsageResult struct {
	WindowSize time.Time       `json:"window_size"`
	Value      decimal.Decimal `json:"value"`
	EventCount uint64          `json:"event_count"`         // Distinct event count in this window
	GroupKey   string          `json:"group_key,omitempty"` // group identifier when group_by is used (e.g., KRN value)
}

// FirstGroupByProperty extracts the bare property name from the FIRST entry of
// a GroupBy list when that entry is a "properties.X" form. Returns "" when the
// list is empty or the first dim isn't a "properties.X" form.
//
// Positional semantics matter here: legacy SQL paths only support a single
// dimension, and the primary dim is whatever the user listed first. Treating
// later entries as candidates would silently demote the user's primary dim
// (e.g., ["source", "properties.org_id"] would otherwise group by org_id and
// drop source, which is the opposite of what the user asked).
func FirstGroupByProperty(groupBy []string) string {
	if len(groupBy) == 0 {
		return ""
	}
	const prefix = "properties."
	first := groupBy[0]
	if len(first) > len(prefix) && first[:len(prefix)] == prefix {
		return first[len(prefix):]
	}
	return ""
}

type AggregationResult struct {
	Results    []UsageResult         `json:"results,omitempty"`
	Value      decimal.Decimal       `json:"value,omitempty"`
	EventCount uint64                `json:"event_count"` // Total distinct event count across all results
	EventName  string                `json:"event_name"`
	Type       types.AggregationType `json:"type"`
	Metadata   map[string]string     `json:"metadata,omitempty"`
	MeterID    string                `json:"meter_id"`
	PriceID    string                `json:"price_id"`
	// Sources holds distinct source values when CollectSources is requested (analytics expand:"source").
	Sources []string `json:"sources,omitempty"`
}

type EventIterator struct {
	Timestamp time.Time
	ID        string
}

// EventCountPoint represents a single time-series data point for event counts
type EventCountPoint struct {
	Timestamp  time.Time `json:"timestamp"`
	EventCount uint64    `json:"event_count"`
}

// EventCountResult represents the result of a windowed event count query
type EventCountResult struct {
	TotalCount uint64            `json:"total_count"`
	Points     []EventCountPoint `json:"points,omitempty"`
}
