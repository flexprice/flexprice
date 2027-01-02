package events

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// MeterUsageExportCursor is the last row of an export page. Rows sharing
// id and timestamp differ by customer or meter (one event yields a row per
// matching meter; event ids are caller-supplied), so both are in the key.
type MeterUsageExportCursor struct {
	Timestamp          time.Time
	ID                 string
	ExternalCustomerID string
	MeterID            string
}

// MeterUsage represents a meter-level usage record in the meter_usage ClickHouse table.
// It embeds Event for shared fields and adds meter-specific columns:
// meter_id, qty_total, unique_hash. ingested_at (on the embedded Event) is
// producer-stamped once in UTC by the service layer before insert.
type MeterUsage struct {
	Event

	// MeterID is the matched meter for this event
	MeterID string `json:"meter_id" ch:"meter_id"`

	// QtyTotal is the extracted quantity based on meter aggregation config
	QtyTotal decimal.Decimal `json:"qty_total" ch:"qty_total" swaggertype:"string"`

	// UniqueHash is the dedup hash (populated for COUNT_UNIQUE, event_name:event_id otherwise)
	UniqueHash string `json:"unique_hash" ch:"unique_hash"`
}

// MeterUsageQueryParams defines filters for querying the meter_usage table
// TimeRange is a half-open [Start, End) window.
type TimeRange struct {
	Start time.Time
	End   time.Time
}

type MeterUsageQueryParams struct {
	TenantID           string
	EnvironmentID      string
	ExternalCustomerID string
	// ExternalCustomerIDs supports multi-customer queries (e.g. inherited subscriptions)
	ExternalCustomerIDs []string
	MeterID             string
	MeterIDs            []string
	// IDs restricts the query to these event ids. Empty means no id filter.
	IDs       []string
	StartTime time.Time
	EndTime   time.Time
	// TimeRanges, when non-empty, replaces StartTime/EndTime with multiple
	// OR'd half-open [Start, End) windows — one query for disjoint ranges.
	TimeRanges      []TimeRange
	AggregationType types.AggregationType
	WindowSize      types.WindowSize
	BillingAnchor   *time.Time
	// Timezone is the customer's IANA timezone name. See UsageParams.Timezone.
	Timezone string
	// GroupBy is the group_by dimension list. Allowed entries:
	//   - "source"        — group by event source column
	//   - "properties.X"  — group by JSON property X
	// Naming matches UsageAnalyticsParams.GroupBy (feature-usage). Billing
	// callers populating from meter.Aggregation.GroupBy wrap as "properties.<X>".
	GroupBy []string
	// UseFinal enables FINAL for ReplacingMergeTree deduplication (use for billing queries)
	UseFinal bool
	// PropertyFilters restrict events whose properties match. e.g. {"model": ["gpt-4"]}
	PropertyFilters map[string][]string
	// Sources restricts events to those whose source is in the list.
	Sources []string
}

// MeterUsageResult represents a single time-bucketed aggregation point
type MeterUsageResult struct {
	WindowStart time.Time       `json:"window_start"`
	Value       decimal.Decimal `json:"value"`
	EventCount  uint64          `json:"event_count"`
}

// MeterUsageAggregationResult holds the total aggregated value and optional time-series breakdown
type MeterUsageAggregationResult struct {
	MeterID         string                `json:"meter_id"`
	AggregationType types.AggregationType `json:"aggregation_type"`
	TotalValue      decimal.Decimal       `json:"total_value"`
	EventCount      uint64                `json:"event_count"`
	Points          []MeterUsageResult    `json:"points,omitempty"`
}

// MeterUsageDetailedAnalyticsParams defines parameters for detailed meter usage analytics
// with support for group by, property filters, source filtering, and time-series breakdown.
type MeterUsageDetailedAnalyticsParams struct {
	TenantID            string
	EnvironmentID       string
	ExternalCustomerID  string
	ExternalCustomerIDs []string
	MeterIDs            []string
	// FeatureIDs are resolved to MeterIDs by the service before querying.
	// Takes effect only when MeterIDs is empty.
	FeatureIDs       []string
	StartTime        time.Time
	EndTime          time.Time
	GroupBy          []string            // "source", "meter_id", "external_customer_id", "properties.<field>"
	PropertyFilters  map[string][]string // e.g. {"model": ["gpt-4", "gpt-3.5"]}
	Sources          []string
	AggregationTypes []types.AggregationType // SUM, MAX, LATEST, COUNT_UNIQUE, COUNT
	WindowSize       types.WindowSize
	BillingAnchor    *time.Time
	UseFinal         bool
	// Timezone is the IANA timezone used to bucket the time-series, auto-derived
	// server-side from the primary customer's record (never from the request).
	// Empty falls back to UTC bucketing.
	Timezone string
	// Expand mirrors dto.GetUsageAnalyticsRequest.Expand. Allowed values:
	// "price", "meter", "feature", "subscription_line_item", "plan", "addon", "source", "instalments".
	Expand []string
	// IncludeChildren mirrors dto.GetUsageAnalyticsRequest.IncludeChildren.
	IncludeChildren bool
	// BreakdownBucket mirrors dto.GetUsageAnalyticsRequest.BreakdownBucket: when
	// true, each point is stamped with its BucketID/PriceID and per-bucket
	// summaries are appended. Requires WindowSize to be set.
	BreakdownBucket bool
	// ForceApplyCommitment overrides the per-item skip that calculateCosts
	// normally applies to fanned-out analytics (Source or Properties set).
	// Internal-only — set by the CSV export pipeline so bucketed commitment
	// line items keep their true-up / overage cost even when the export
	// requests group_by=source. NEVER wire this into a user-facing DTO field.
	ForceApplyCommitment bool
	// BilledCostsOnly skips reporting-only instalment allocation for invoice and CSV consumers.
	BilledCostsOnly bool
	// CustomerID resolves the customer by id, reaching archived ones. Internal-only.
	CustomerID string
}

// MeterUsageDetailedResult holds aggregated analytics for a single group combination
type MeterUsageDetailedResult struct {
	MeterID string
	Source  string
	Sources []string // populated when source is NOT in group_by
	// ExternalCustomerID is populated only when "external_customer_id" is in group_by.
	ExternalCustomerID string
	Properties         map[string]string // property group-by values
	TotalUsage         decimal.Decimal
	MaxUsage           decimal.Decimal
	LatestUsage        decimal.Decimal
	CountUniqueUsage   uint64
	EventCount         uint64
	Points             []MeterUsageDetailedPoint
}

// MeterUsageDetailedPoint is a single time-bucketed data point with all aggregation values
type MeterUsageDetailedPoint struct {
	WindowStart      time.Time
	TotalUsage       decimal.Decimal
	MaxUsage         decimal.Decimal
	LatestUsage      decimal.Decimal
	CountUniqueUsage uint64
	EventCount       uint64
}

// DailyUsagePoint is one day's metered quantity. It is deliberately NOT a
// running total: callers accumulate from their own window start, so a single
// read can serve line items whose periods begin on different days.
type DailyUsagePoint struct {
	Day time.Time
	Qty decimal.Decimal
}

// DailyUsageParams defines filters for the windowed daily-usage read: per-day
// SUM(qty_total) over the half-open window [StartTime, EndTime), for every
// meter in MeterIDs at once. Batching the meters is what keeps a subscription
// with hundreds of line items to a single round-trip.
type DailyUsageParams struct {
	TenantID      string
	EnvironmentID string
	MeterIDs      []string
	// ExternalCustomerIDs scopes usage to these customers; empty means no
	// customer filter.
	ExternalCustomerIDs []string
	StartTime           time.Time
	// EndTime is exclusive: the window is half-open [StartTime, EndTime).
	// Pass end-of-window+1 day to include the last day.
	EndTime  time.Time
	UseFinal bool
	// Timezone is the IANA timezone used to bucket days. Empty falls back to UTC.
	Timezone string
}

// UsageActivityParams asks which customers received usage recently. It filters
// on ingested_at, not timestamp, so backdated events count as activity for the
// run that receives them.
type UsageActivityParams struct {
	TenantID      string
	EnvironmentID string
	IngestedAfter time.Time
	// TimestampAfter prunes partitions. meter_usage is partitioned by
	// toYYYYMMDD(timestamp) and ordered by (tenant, environment,
	// external_customer_id, meter_id, timestamp), so ingested_at alone is in
	// neither the partition key nor the sort key and would scan the tenant's
	// entire history every run. Backdating further than this is picked up by
	// the scheduled full rebuild instead.
	TimestampAfter time.Time
	// TimestampBefore, when set, excludes usage stamped at or after it.
	TimestampBefore time.Time
	UseFinal        bool
}

// UsageActivity names the customers with recent usage. These are EXTERNAL
// customer ids: meter_usage carries external_customer_id and has no internal
// customer_id column, so the caller resolves them.
type UsageActivity struct {
	ExternalCustomerIDs []string
	// Unattributed is true when some usage carried no customer id. The caller
	// must not narrow its scan on an incomplete answer: a subscription wrongly
	// left out goes stale silently, where one wrongly included only costs a
	// read that writes nothing.
	Unattributed bool
}

// PropertyLookupParams scopes a lookup of property keys, or of one key's values, to a customer's usage.
type PropertyLookupParams struct {
	TenantID           string
	EnvironmentID      string
	ExternalCustomerID string
	FeatureIDs         []string
	MeterIDs           []string
	StartTime          time.Time
	EndTime            time.Time
	Key                string
	Prefix             string
	Limit              int
}

// MeterTotal is one customer's usage of one meter in a window, under the query's aggregation.
type MeterTotal struct {
	ExternalCustomerID string
	MeterID            string
	// Day is the UTC day the total covers, set only when the query groups by day.
	Day      time.Time
	Quantity decimal.Decimal
}

// MeterRangeTotal is a meter's usage within one requested range; Range indexes the request's TimeRanges.
type MeterRangeTotal struct {
	MeterID  string
	Range    int
	Quantity decimal.Decimal
}

// BackfillCursor identifies the last event version read within one UTC event day.
type BackfillCursor struct {
	IngestedAt          time.Time
	Customer, Meter, ID string
	Timestamp           time.Time
}

// MeterUsageRepository defines read/write operations on the meter_usage ClickHouse table
type MeterUsageRepository interface {
	ListMeterUsageDaysToBackfill(ctx context.Context, liveIngestionFrom time.Time) ([]time.Time, error)
	ReadMeterUsagePage(ctx context.Context, eventDay, liveIngestionFrom time.Time, cursor *BackfillCursor) ([]*MeterUsage, *BackfillCursor, error)

	// BulkInsertMeterUsage inserts multiple meter usage records in batches
	BulkInsertMeterUsage(ctx context.Context, records []*MeterUsage) error

	// IsDuplicate checks if a meter usage record with the given unique_hash already exists for the meter
	IsDuplicate(ctx context.Context, meterID, uniqueHash string) (bool, error)

	// GetUsage queries aggregated usage for a single meter
	GetUsage(ctx context.Context, params *MeterUsageQueryParams) (*MeterUsageAggregationResult, error)

	// GetUsageMultiMeter queries aggregated usage for multiple meters, returning one result per meter
	GetUsageMultiMeter(ctx context.Context, params *MeterUsageQueryParams) ([]*MeterUsageAggregationResult, error)

	// GetUsageForBucketedMeters returns windowed aggregation results for bucketed meters (MAX/SUM with bucket_size).
	// Returns *AggregationResult (shared type with feature_usage) for compatibility with calculateBucketedMeterCost.
	GetUsageForBucketedMeters(ctx context.Context, params *MeterUsageQueryParams) (*AggregationResult, error)

	// GetBucketedUsageMultiMeter is GetUsageForBucketedMeters for every meter in params.MeterIDs in one query, keyed by meter ID.
	// Meters without usage are absent from the map.
	GetBucketedUsageMultiMeter(ctx context.Context, params *MeterUsageQueryParams) (map[string]*AggregationResult, error)

	// GetUsageForBucketedMetersDetailed is the analytics-side variant: returns one
	// MeterUsageDetailedResult per (source, properties) combo when UserGroupBy is
	// set, with per-combo TotalUsage / EventCount / Points pre-rolled by SQL —
	// mirrors feature_usage's getMaxBucketTotals + getAnalyticsPoints shape.
	GetUsageForBucketedMetersDetailed(ctx context.Context, params *MeterUsageQueryParams) ([]*MeterUsageDetailedResult, error)

	// GetSourcesForBucketedMeter returns the distinct source values for a bucketed meter
	// using the same WHERE conditions as GetUsageForBucketedMeters. Used by the analytics
	// path to populate expand:"source" without polluting MeterUsageQueryParams with an
	// analytics-only concern.
	GetSourcesForBucketedMeter(ctx context.Context, params *MeterUsageQueryParams) ([]string, error)

	// GetUsageByCustomerAndMeter returns, per customer and meter, the usage of the params' MeterIDs under
	// AggregationType (SUM, COUNT or MAX) for the params' ExternalCustomerIDs and window. With WindowSize DAY
	// it returns one total per UTC day as well.
	GetUsageByCustomerAndMeter(ctx context.Context, params *MeterUsageQueryParams) ([]*MeterTotal, error)

	// GetUsageByRanges returns, in one query, the params' ExternalCustomerID's usage of MeterIDs under AggregationType
	// within each of TimeRanges, which must not overlap. Range bounds compare at whole seconds, as meter_usage stores
	// timestamps.
	GetUsageByRanges(ctx context.Context, params *MeterUsageQueryParams) ([]*MeterRangeTotal, error)

	// GetDistinctMeterIDs returns the set of meter_ids that have data in the meter_usage table
	// for the given customer(s) and time range. Used to skip meters with zero usage.
	GetDistinctMeterIDs(ctx context.Context, params *MeterUsageQueryParams) ([]string, error)

	// GetEarliestUsageTimestamp returns the earliest event timestamp matching the
	// params' filters within [StartTime, EndTime), or nil when no events match.
	// Used to anchor entitlement grant windows at the first uncovered usage.
	GetEarliestUsageTimestamp(ctx context.Context, params *MeterUsageQueryParams) (*time.Time, error)

	// GetDetailedAnalytics provides comprehensive analytics with filtering, grouping, and time-series data
	GetDetailedAnalytics(ctx context.Context, params *MeterUsageDetailedAnalyticsParams) ([]*MeterUsageDetailedResult, error)

	// GetMeterUsageForExport returns one page of [startTime, endTime), newest
	// first by (timestamp, id, external_customer_id, meter_id), after `after`.
	// Non-empty externalCustomerIDs limits rows to those customers.
	GetMeterUsageForExport(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string, batchSize int, after *MeterUsageExportCursor) ([]*MeterUsage, error)

	// CountMeterUsageForExport returns an approximate row count for the export
	// window. Implementations should avoid FINAL so the check stays cheap.
	CountMeterUsageForExport(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string) (int, error)

	// GetEventsByEventIDAndExternalCustomerID returns the customer's meter_usage rows for a single event
	// within window, one per meter it matched, or none if not yet processed.
	GetEventsByEventIDAndExternalCustomerID(ctx context.Context, tenantID, environmentID, externalCustomerID, eventID string, window TimeRange) ([]*MeterUsage, error)

	// GetDailyUsageByMeter returns per-day SUM(qty_total) over the half-open
	// window [StartTime, EndTime), keyed by meter id — one round-trip for every
	// meter in MeterIDs. Days with no usage are absent rather than zero.
	GetDailyUsageByMeter(ctx context.Context, params *DailyUsageParams) (map[string][]DailyUsagePoint, error)

	// GetUsageActivitySince returns the customers with any usage ingested after
	// the given time, so a rollup can scan what changed instead of everything.
	GetUsageActivitySince(ctx context.Context, params *UsageActivityParams) (*UsageActivity, error)

	// GetPropertyKeys returns the property keys in the customer's recent usage, most seen first.
	GetPropertyKeys(ctx context.Context, params *PropertyLookupParams) ([]string, error)

	// GetPropertyValues returns the Key's non-empty values starting with Prefix, most seen first, up to Limit.
	GetPropertyValues(ctx context.Context, params *PropertyLookupParams) ([]string, error)
}
