package events

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// UsageAnalyticsParams defines parameters for detailed usage analytics queries
type UsageAnalyticsParams struct {
	TenantID           string
	EnvironmentID      string
	CustomerID         string
	ExternalCustomerID string
	FeatureIDs         []string
	Sources            []string
	StartTime          time.Time
	EndTime            time.Time
	GroupBy            []string // Allowed values: "source", "feature_id", "properties.<field_name>"
	WindowSize         types.WindowSize
	PropertyFilters    map[string][]string
	// AggregationTypes specifies which aggregation types to compute.
	// If an aggregation type is in this array, it will be computed; otherwise, 0 is returned.
	// Supported: SUM, MAX, LATEST, COUNT_UNIQUE, COUNT
	AggregationTypes []types.AggregationType
	// BillingAnchor defines the reference point for custom billing periods.
	// Only affects MONTH window size - all other window sizes ignore this field.
	//
	// When WindowSize = MONTH and BillingAnchor is provided:
	// - Events are grouped by custom monthly periods (e.g., 5th to 5th of each month)
	// - Only the day component is used for simplicity and predictability (time is ignored)
	// - Example: BillingAnchor = 2024-03-05 (any time on March 5th)
	//   - Events from March 5 to April 5 → March billing period
	//   - Events from April 5 to May 5 → April billing period
	//
	// When WindowSize != MONTH or BillingAnchor is nil:
	// - Falls back to standard calendar-based windows (1st to 1st for months)
	// - DAY: 00:00:00 to 23:59:59, HOUR: 00:00 to 59:59, etc.
	//
	// Use cases:
	// - Monthly billing that doesn't align with calendar months
	// - Subscription billing periods (e.g., customer signed up on 15th)
	// - Custom business cycles (e.g., fiscal months starting on 5th)
	BillingAnchor *time.Time
	// ForceApplyCommitment mirrors MeterUsageDetailedAnalyticsParams.ForceApplyCommitment.
	// Internal-only. Set by the CSV export pipeline to override the per-item
	// commitment-skip that calculateCosts applies to fanned-out analytics.
	ForceApplyCommitment bool
}

// DetailedUsageAnalytic represents detailed usage and cost data for analytics
type DetailedUsageAnalytic struct {
	FeatureID   string
	FeatureName string
	EventName   string
	Source      string
	Sources     []string // List of distinct sources when source is not in group_by
	// ExternalCustomerID is populated only when "external_customer_id" is a group_by dimension.
	ExternalCustomerID string
	MeterID            string
	PriceID            string // Price ID used for this usage - allows tracking different prices per subscription
	SubLineItemID      string // Subscription line item ID
	SubscriptionID     string // Subscription ID
	AggregationType    types.AggregationType
	Unit               string
	UnitPlural         string
	TotalUsage         decimal.Decimal `swaggertype:"string"`
	TotalCost          decimal.Decimal `swaggertype:"string"` // Always gross (pre-discount); the DTO layer may reinterpret its own same-named TotalCost as final cost after discount
	Currency           string
	EventCount         uint64                // Number of events that contributed to this aggregation
	Properties         map[string]string     // Stores property values for flexible grouping (e.g., org_id -> "org123")
	CommitmentInfo     *types.CommitmentInfo // Stores commitment info if applicable
	Points             []UsageAnalyticPoint

	// BucketPoints holds the bucket-grain (meter BucketSize) points BEFORE they are
	// rolled up to the requested window in Points. Each carries its BucketID from the
	// commitment pass. It is populated only for line items with commitment time
	// buckets, so per-bucket summaries can be built at the grain where bucket
	// attribution is exact — independent of how coarse the requested window_size is.
	BucketPoints []UsageAnalyticPoint

	// All aggregation values - we fetch all and use the appropriate one based on meter type
	MaxUsage         decimal.Decimal `swaggertype:"string"` // MAX(qty_total * sign)
	LatestUsage      decimal.Decimal `swaggertype:"string"` // argMax(qty_total, timestamp)
	CountUniqueUsage uint64          // COUNT(DISTINCT unique_hash)
}

// UsageAnalyticPoint represents a data point in a time series
type UsageAnalyticPoint struct {
	Timestamp   time.Time
	WindowStart time.Time       // For bucketed features: which request window this bucket belongs to
	Usage       decimal.Decimal `swaggertype:"string"`
	Cost        decimal.Decimal `swaggertype:"string"`
	Discount    decimal.Decimal `swaggertype:"string"`
	EventCount  uint64          // Number of events in this time window

	// BucketID is the commitment time bucket this window's start falls in (empty
	// when out-of-bucket). Stamped during the windowed-commitment pass at bucket
	// grain; used to build per-bucket summaries before the request-window roll-up.
	BucketID string

	// Commitment breakdown (for windowed commitments)
	ComputedCommitmentUtilizedAmount decimal.Decimal `swaggertype:"string"` // Amount of commitment utilized
	ComputedOverageAmount            decimal.Decimal `swaggertype:"string"` // Overage charge amount
	ComputedTrueUpAmount             decimal.Decimal `swaggertype:"string"` // True-up amount charged

	// Usage units behind the commitment breakdown, for v2 commitments
	ComputedCommitmentUtilizedQuantity decimal.Decimal `swaggertype:"string"`
	ComputedCommitmentUnusedQuantity   decimal.Decimal `swaggertype:"string"`
	ComputedOverageQuantity            decimal.Decimal `swaggertype:"string"`
	ComputedTrueUpQuantity             decimal.Decimal `swaggertype:"string"`

	// BilledUsage is what billing prices in the window when it merges a bucketed meter's buckets: their sum, where
	// Usage holds the peak for MAX. It is zero for points read straight from meter_usage.
	BilledUsage decimal.Decimal `swaggertype:"string"`

	// All aggregation values for this time point
	MaxUsage         decimal.Decimal `swaggertype:"string"` // MAX(qty_total * sign)
	LatestUsage      decimal.Decimal `swaggertype:"string"` // argMax(qty_total, timestamp)
	CountUniqueUsage uint64          // COUNT(DISTINCT unique_hash)
}

// Billed returns the quantity billing prices in the point's window: its buckets' sum when merged, else its usage.
func (p UsageAnalyticPoint) Billed() decimal.Decimal {
	if !p.BilledUsage.IsZero() {
		return p.BilledUsage
	}

	return p.Usage
}

// MaxBucketFeatureInfo describes a feature aggregated as MAX over bucketed windows.
type MaxBucketFeatureInfo struct {
	FeatureID    string
	MeterID      string
	BucketSize   types.WindowSize
	EventName    string
	PropertyName string
	GroupBy      []string
}

// SumBucketFeatureInfo describes a feature aggregated as SUM over bucketed windows.
type SumBucketFeatureInfo struct {
	FeatureID    string
	MeterID      string
	BucketSize   types.WindowSize
	EventName    string
	PropertyName string
}

type UsageByCostSheetResult struct {
	CostSheetID      string
	FeatureID        string
	MeterID          string
	PriceID          string
	SumTotal         decimal.Decimal
	MaxTotal         decimal.Decimal
	CountDistinctIDs uint64
	CountUniqueQty   uint64
	LatestQty        decimal.Decimal
}
