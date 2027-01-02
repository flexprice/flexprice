package usageanalytics

import (
	"context"
	"time"
)

// RollupRead contains validated slot numbers and the local calendar for each contributing customer.
type RollupRead struct {
	Slots map[string]int
	Zones map[string]*time.Location
}

// QueryParams is what the repository needs to price events: the query, plus the priced line windows
// that decide which events count and at what price.
type QueryParams struct {
	TenantID      string
	EnvironmentID string
	Query         *Query
	Lines         []LineWindow
	Rollup        *RollupRead
}

// Repository runs the usage query over meter usage.
type Repository interface {
	// GetBreakdown prices every event inside a line window, then groups, sorts and pages.
	// With no lines it returns an empty result without querying.
	GetBreakdown(ctx context.Context, params *QueryParams) (*Result, error)
}
