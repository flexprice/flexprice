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
	IncludeRows  bool
	Movement     types.ARRWaterfallMovement
	Limit        int
	Offset       int
}

// ARRWaterfallResult holds the resolved currency, available currencies, per-period totals, and an optional page of rows.
type ARRWaterfallResult struct {
	Currency   string
	Currencies []string
	Totals     []ARRWaterfallPeriodTotal
	Rows       []ARRWaterfallRow
	TotalRows  int // across every page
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

// ARRWaterfallRow holds one customer's or product's ARR in every reporting period, changed or not.
type ARRWaterfallRow struct {
	CustomerID string
	ProductID  string
	Periods    []ARRWaterfallRowPeriod
}

// ARRWaterfallRowPeriod holds a row's ARR at the end of one period and what changed during it.
type ARRWaterfallRowPeriod struct {
	PeriodStart time.Time
	Closing     decimal.Decimal
	Change      decimal.Decimal
	Movements   ARRWaterfallMovements
}
