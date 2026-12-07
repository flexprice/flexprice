package meterusagecheckpoint

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// GetLatestBeforeParams selects one customer's checkpoints for a meter and aggregation type.
type GetLatestBeforeParams struct {
	CustomerID      string
	MeterID         string
	AggregationType types.AggregationType
	Before          time.Time
}

// MeterUsageCheckpointWatermark is how far a customer's usage has been added to their period totals.
type MeterUsageCheckpointWatermark struct {
	CustomerID      string
	AggregatedUntil time.Time
}

// PeriodTotal is one meter's usage to add to one segment of a billing period.
type PeriodTotal struct {
	PeriodStart     time.Time
	SegmentStart    time.Time
	MeterID         string
	AggregationType types.AggregationType
	Quantity        decimal.Decimal
}

// CustomerCheckpointUpdate adds Totals to a customer's period totals and moves their watermark from From to To.
type CustomerCheckpointUpdate struct {
	CustomerID string
	// From is the watermark the run read; zero for a customer with none.
	From   time.Time
	To     time.Time
	Totals []PeriodTotal
}

// SegmentTotal is a meter's usage from SegmentStart to the next boundary or the watermark.
type SegmentTotal struct {
	SegmentStart time.Time
	Quantity     decimal.Decimal
}

// MeterSegmentsReplacement replaces one meter's segment rows in one billing period of a customer with Segments,
// read from the period start up to Watermark.
type MeterSegmentsReplacement struct {
	CustomerID      string
	Watermark       time.Time
	PeriodStart     time.Time
	MeterID         string
	AggregationType types.AggregationType
	Segments        []SegmentTotal
}

// Repository stores running totals, one per customer, meter and instant, and per-period
// totals, one per customer, meter and billing period.
type Repository interface {
	// GetLatestBefore returns the newest running total with aggregated_until < params.Before,
	// or nil when there is none. Checkpoints of another aggregation type are not returned.
	GetLatestBefore(ctx context.Context, params GetLatestBeforeParams) (*MeterUsageCheckpoint, error)

	// Upsert writes the checkpoint. An existing one for the same customer, meter and
	// aggregated_until keeps its id and takes the new total and aggregation type, so
	// recomputing a period is idempotent.
	Upsert(ctx context.Context, c *MeterUsageCheckpoint) (*MeterUsageCheckpoint, error)

	// ListPeriodTotals returns the customer's per-period rows for one billing period.
	ListPeriodTotals(ctx context.Context, customerID string, periodStart time.Time) ([]*MeterUsageCheckpoint, error)

	// ListMeterUsageCheckpointWatermarks returns the watermarks of the given customers.
	ListMeterUsageCheckpointWatermarks(ctx context.Context, customerIDs []string) ([]*MeterUsageCheckpointWatermark, error)

	// UpdateCustomerCheckpoints applies every update in one transaction: SUM and COUNT totals add, MAX
	// keeps the higher value. An update whose watermark is no longer at From is skipped, so a retry or
	// an overlapping run never adds usage twice. It returns the number of updates applied.
	UpdateCustomerCheckpoints(ctx context.Context, updates []*CustomerCheckpointUpdate) (int, error)

	// ReplaceMeterSegments applies every replacement in one transaction. A replacement whose customer's
	// watermark is no longer at its Watermark is skipped, so usage the job added meanwhile is never lost. It
	// returns the customers whose replacements were skipped.
	ReplaceMeterSegments(ctx context.Context, replacements []*MeterSegmentsReplacement) ([]string, error)
}
