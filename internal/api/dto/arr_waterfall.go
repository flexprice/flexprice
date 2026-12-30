package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// ArrWaterfallRequest specifies filters and options for the ARR waterfall report.
type ArrWaterfallRequest struct {
	StartDate    string                         `json:"start_date,omitempty"` // YYYY-MM-DD; defaults to 12 months back
	EndDate      string                         `json:"end_date,omitempty"`   // YYYY-MM-DD; defaults to today, and a later date reads up to today
	Granularity  types.ARRWaterfallGranularity  `json:"granularity,omitempty"`
	Currency     string                         `json:"currency,omitempty"`
	Metric       types.ARRWaterfallMetric       `json:"metric,omitempty"`
	Discounts    types.ARRWaterfallDiscounts    `json:"discounts,omitempty"`
	ClassifyBy   types.ARRWaterfallClassifyBy   `json:"classify_by,omitempty"`
	CustomerView types.ARRWaterfallCustomerView `json:"customer_view,omitempty"`
	CustomerIDs  []string                       `json:"customer_ids,omitempty"`
	PlanIDs      []string                       `json:"plan_ids,omitempty"`
	ProductIDs   []string                       `json:"product_ids,omitempty"`
	IncludeRows  bool                           `json:"include_rows,omitempty"` // one row per customer or product with its ARR in every period
	Movement     types.ARRWaterfallMovement     `json:"movement,omitempty"`
	Limit        int                            `json:"limit,omitempty"`
	Offset       int                            `json:"offset,omitempty"`
}

// ArrWaterfallResponse is returned by POST /v1/revenue_reports/arr_waterfall.
type ArrWaterfallResponse struct {
	Status     types.ARRWaterfallStatus  `json:"status"`
	AsOf       *time.Time                `json:"as_of"`
	Currency   string                    `json:"currency,omitempty"`
	Currencies []string                  `json:"currencies"`
	Totals     []ArrWaterfallPeriodTotal `json:"totals"`
	Rows       []ArrWaterfallRow         `json:"rows"`
	Pagination *types.PaginationResponse `json:"pagination,omitempty"`
}

// ArrWaterfallPeriodTotal holds opening, movements, closing, unit counts, and NDR for one period.
type ArrWaterfallPeriodTotal struct {
	PeriodStart string                     `json:"period_start" format:"date"`
	PeriodEnd   string                     `json:"period_end" format:"date"`
	Opening     decimal.Decimal            `json:"opening" swaggertype:"string"`
	Movements   ArrWaterfallMovements      `json:"movements"`
	Closing     decimal.Decimal            `json:"closing" swaggertype:"string"`
	Customers   ArrWaterfallCustomerCounts `json:"customers"`
	NDR         *decimal.Decimal           `json:"ndr" swaggertype:"string"`
}

// ArrWaterfallMovements holds non-zero movement totals for a period; contraction and churn are negative.
type ArrWaterfallMovements struct {
	New         *decimal.Decimal `json:"new,omitempty" swaggertype:"string"`
	Expansion   *decimal.Decimal `json:"expansion,omitempty" swaggertype:"string"`
	Contraction *decimal.Decimal `json:"contraction,omitempty" swaggertype:"string"`
	Churn       *decimal.Decimal `json:"churn,omitempty" swaggertype:"string"`
}

// ArrWaterfallCustomerCounts holds unit counts for a period (opening + new - churned = closing).
type ArrWaterfallCustomerCounts struct {
	Opening int `json:"opening"`
	New     int `json:"new"`
	Churned int `json:"churned"`
	Closing int `json:"closing"`
}

// ArrWaterfallRow holds one customer's or product's ARR in every reporting period, changed or not.
type ArrWaterfallRow struct {
	CustomerID   string                  `json:"customer_id,omitempty"`
	CustomerName string                  `json:"customer_name,omitempty"`
	ProductID    string                  `json:"product_id,omitempty"` // empty for ARR without a product
	ProductName  string                  `json:"product_name,omitempty"`
	Periods      []ArrWaterfallRowPeriod `json:"periods"`
}

// ArrWaterfallRowPeriod holds a row's ARR at the end of one period and what changed during it.
type ArrWaterfallRowPeriod struct {
	PeriodStart string                `json:"period_start" format:"date"`
	Closing     decimal.Decimal       `json:"closing" swaggertype:"string"`
	Change      decimal.Decimal       `json:"change" swaggertype:"string"`
	Movements   ArrWaterfallMovements `json:"movements"`
}
