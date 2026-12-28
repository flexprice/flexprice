package analytics

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// ARRWaterfallQuery specifies the parameters for querying the ARR waterfall.
type ARRWaterfallQuery struct {
	StartDate    time.Time
	EndDate      time.Time
	Granularity  types.ARRWaterfallGranularity
	Currency     string
	Metric       types.ARRWaterfallMetric
	Discounts    types.ARRWaterfallDiscounts
	ClassifyBy   types.ARRWaterfallClassifyBy
	CustomerView types.ARRWaterfallCustomerView
	CustomerIDs  []string
	PlanIDs      []string
	ProductIDs   []string
	IncludeItems bool
	Movement     types.ARRWaterfallMovement
	Limit        int
	Offset       int
}

// ARRWaterfallResult holds the resolved currency, available currencies, per-period totals, and optional paged items.
type ARRWaterfallResult struct {
	Currency   string
	Currencies []string
	Totals     []ARRWaterfallPeriodTotal
	Items      []ARRWaterfallItem
	TotalItems int
}

// ARRWaterfallPeriodTotal summarizes ARR and unit counts for one reporting period.
type ARRWaterfallPeriodTotal struct {
	PeriodStart time.Time
	PeriodEnd   time.Time
	Opening     decimal.Decimal
	Movements   ARRWaterfallMovements
	Closing     decimal.Decimal
	Customers   ARRWaterfallCustomerCounts
	NDR         *decimal.Decimal
}

// ARRWaterfallMovements holds period-over-period movement totals; contraction and churn are negative.
type ARRWaterfallMovements struct {
	New         decimal.Decimal
	Expansion   decimal.Decimal
	Contraction decimal.Decimal
	Churn       decimal.Decimal
}

// ARRWaterfallCustomerCounts holds unit counts across a reporting period (opening + new - churned = closing).
type ARRWaterfallCustomerCounts struct {
	Opening int
	New     int
	Churned int
	Closing int
}

// ARRWaterfallItem holds one unit's movement in a single reporting period.
type ARRWaterfallItem struct {
	PeriodStart time.Time
	CustomerID  string
	ProductID   string
	Opening     decimal.Decimal
	Closing     decimal.Decimal
	Change      decimal.Decimal
	Movement    types.ARRWaterfallMovement
}
