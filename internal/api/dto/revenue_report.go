package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/flexprice/flexprice/internal/validator"
)

// periodLayout is the YYYY-MM form of report periods.
const periodLayout = "2006-01"

// RollforwardRequest asks for the opening, movements and closing of accounts per ended month.
type RollforwardRequest struct {
	PeriodStart string                       `json:"period_start" validate:"required"` // YYYY-MM
	PeriodEnd   string                       `json:"period_end,omitempty"`             // YYYY-MM, an ended month; defaults to period_start
	Currency    string                       `json:"currency,omitempty"`               // defaults to the currency with the most entries
	Accounts    []types.LedgerAccountKey     `json:"accounts,omitempty"`               // defaults to [deferred_revenue]
	GroupBy     []types.RevenueReportGroupBy `json:"group_by,omitempty"`
	CustomerIDs []string                     `json:"customer_ids,omitempty"`
	ContractIDs []string                     `json:"contract_ids,omitempty"`
	POBIDs      []string                     `json:"pob_ids,omitempty"`
	PostedBy    *time.Time                   `json:"posted_by,omitempty"`                                 // only entries posted at or before it: the books as they were then
	Limit       int                          `json:"limit,omitempty" validate:"omitempty,min=0,max=1000"` // item rows per page; totals are never paged
	Offset      int                          `json:"offset,omitempty" validate:"omitempty,min=0"`
}

func (r *RollforwardRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	_, end, err := r.PeriodRange()
	if err != nil {
		return err
	}
	if end.After(utils.LastEndedMonth(clock.Now())) {
		return ierr.NewError("period_end must be an ended month").
			WithHint("Only ended months can be reported").
			Mark(ierr.ErrValidation)
	}
	for _, account := range r.Accounts {
		if account.Class() == "" {
			return ierr.NewErrorf("unknown account %q", account).
				WithHintf("Unknown account %q", account).
				Mark(ierr.ErrValidation)
		}
	}
	if err := validateGroupBy(r.GroupBy...); err != nil {
		return err
	}
	byPOB := len(r.POBIDs) > 0 || lo.Contains(r.GroupBy, types.RevenueReportGroupByPOB)
	if byPOB && lo.SomeBy(r.ReportAccounts(), func(a types.LedgerAccountKey) bool { return !a.CarriesPOB() }) {
		return ierr.NewError("pob_id applies only to deferred_revenue, unbilled_receivable, revenue and contra_revenue").
			WithHint("Group or filter by POB only for deferred_revenue, unbilled_receivable, revenue and contra_revenue").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PeriodRange returns the first days of the first and last requested months.
func (r *RollforwardRequest) PeriodRange() (time.Time, time.Time, error) {
	return parsePeriodRange(r.PeriodStart, lo.CoalesceOrEmpty(r.PeriodEnd, r.PeriodStart))
}

// parsePeriodRange parses YYYY-MM bounds into the first days of their months, e.g. "2026-01", "2026-03" → Jan 1, Mar 1.
func parsePeriodRange(periodStart, periodEnd string) (time.Time, time.Time, error) {
	start, err := time.Parse(periodLayout, periodStart)
	if err != nil {
		return time.Time{}, time.Time{}, ierr.WithError(err).
			WithHint("period_start must be YYYY-MM").
			Mark(ierr.ErrValidation)
	}
	end, err := time.Parse(periodLayout, periodEnd)
	if err != nil {
		return time.Time{}, time.Time{}, ierr.WithError(err).
			WithHint("period_end must be YYYY-MM").
			Mark(ierr.ErrValidation)
	}
	if end.Before(start) {
		return time.Time{}, time.Time{}, ierr.NewError("period_end is before period_start").
			WithHint("period_end must not be before period_start").
			Mark(ierr.ErrValidation)
	}
	return start, end, nil
}

func validateGroupBy(keys ...types.RevenueReportGroupBy) error {
	for _, key := range keys {
		if !lo.Contains([]types.RevenueReportGroupBy{types.RevenueReportGroupByCustomer, types.RevenueReportGroupByContract, types.RevenueReportGroupByPOB}, key) {
			return ierr.NewErrorf("unknown group_by %q", key).
				WithHintf("Unknown group_by %q", key).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// ReportAccounts returns the requested accounts, defaulting to deferred revenue.
func (r *RollforwardRequest) ReportAccounts() []types.LedgerAccountKey {
	if len(r.Accounts) == 0 {
		return []types.LedgerAccountKey{types.LedgerAccountDeferredRevenue}
	}
	return r.Accounts
}

type RollforwardResponse struct {
	Currency   string                    `json:"currency"`   // the currency reported
	Currencies []string                  `json:"currencies"` // every currency with entries, most entries first
	Totals     []*RollforwardRow         `json:"totals"`     // per period and account, all groups
	Items      []*RollforwardRow         `json:"items"`      // per period, account and group; empty without group_by
	Pagination *types.PaginationResponse `json:"pagination,omitempty"`
}

// RollforwardRow amounts are in the account's normal direction: positive increases the balance.
type RollforwardRow struct {
	Period     string                                     `json:"period"` // YYYY-MM
	Account    types.LedgerAccountKey                     `json:"account"`
	CustomerID *string                                    `json:"customer_id,omitempty"`
	ContractID *string                                    `json:"contract_id,omitempty"`
	POBID      *string                                    `json:"pob_id,omitempty"`
	Opening    decimal.Decimal                            `json:"opening" swaggertype:"string"`
	Movements  map[types.MovementCategory]decimal.Decimal `json:"movements" swaggertype:"object,string"` // a missing category is 0
	Closing    decimal.Decimal                            `json:"closing" swaggertype:"string"`
}

// maxWaterfallMonths caps a waterfall's or a billing schedule's range.
const maxWaterfallMonths = 36

// WaterfallRequest asks for revenue per group and month: actual, pending and scheduled.
type WaterfallRequest struct {
	PeriodStart string                     `json:"period_start" validate:"required"` // YYYY-MM
	PeriodEnd   string                     `json:"period_end" validate:"required"`   // YYYY-MM, at most 36 months from period_start
	Currency    string                     `json:"currency,omitempty"`               // defaults to the currency with the most entries
	GroupBy     types.RevenueReportGroupBy `json:"group_by,omitempty"`               // defaults to customer_id
	CustomerIDs []string                   `json:"customer_ids,omitempty"`
	ContractIDs []string                   `json:"contract_ids,omitempty"`
	POBIDs      []string                   `json:"pob_ids,omitempty"`
	// SubscriptionIDs keeps what the subscriptions' invoices and credit notes posted; contract revenue is not by subscription.
	SubscriptionIDs []string   `json:"subscription_ids,omitempty"`
	Details         bool       `json:"details,omitempty"`                                   // month-end deferred and unbilled balances
	AsOf            *time.Time `json:"as_of,omitempty"`                                     // report date: pending and scheduled split here; defaults to now
	Limit           int        `json:"limit,omitempty" validate:"omitempty,min=0,max=1000"` // rows per page; totals are never paged
	Offset          int        `json:"offset,omitempty" validate:"omitempty,min=0"`
}

func (r *WaterfallRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	start, end, err := r.PeriodRange()
	if err != nil {
		return err
	}
	if !end.Before(start.AddDate(0, maxWaterfallMonths, 0)) {
		return ierr.NewErrorf("a waterfall covers at most %d months", maxWaterfallMonths).
			WithHintf("Request at most %d months", maxWaterfallMonths).
			Mark(ierr.ErrValidation)
	}
	return validateGroupBy(r.ReportGroupBy())
}

// PeriodRange returns the first days of the first and last requested months.
func (r *WaterfallRequest) PeriodRange() (time.Time, time.Time, error) {
	return parsePeriodRange(r.PeriodStart, r.PeriodEnd)
}

// ReportGroupBy returns the requested group key, defaulting to customer.
func (r *WaterfallRequest) ReportGroupBy() types.RevenueReportGroupBy {
	return lo.CoalesceOrEmpty(r.GroupBy, types.RevenueReportGroupByCustomer)
}

type WaterfallResponse struct {
	Currency   string                    `json:"currency"`   // the currency reported
	Currencies []string                  `json:"currencies"` // every currency with entries, most entries first
	Totals     []*WaterfallCell          `json:"totals"`     // per period over all rows, never paged
	Items      []*WaterfallRow           `json:"items"`
	Pagination *types.PaginationResponse `json:"pagination"`
}

// WaterfallRow is one group's cells; only the grouped key is set, and a null key collects lines without one.
type WaterfallRow struct {
	CustomerID *string          `json:"customer_id,omitempty"`
	ContractID *string          `json:"contract_id,omitempty"`
	POBID      *string          `json:"pob_id,omitempty"`
	Cells      []*WaterfallCell `json:"cells"` // one per requested period, in order
}

type WaterfallCell struct {
	Period   string           `json:"period"` // YYYY-MM
	Revenue  RevenueBreakdown `json:"revenue"`
	Deferred *decimal.Decimal `json:"deferred,omitempty" swaggertype:"string"` // details: closing deferred_revenue, ended months only
	Unbilled *decimal.Decimal `json:"unbilled,omitempty" swaggertype:"string"` // details: closing unbilled_receivable, ended months only
}

// RevenueBreakdown splits a month's revenue: actual is posted, pending is earned but not posted, scheduled is invoiced
// but not yet earned.
type RevenueBreakdown struct {
	Total     decimal.Decimal `json:"total" swaggertype:"string"` // actual + pending + scheduled
	Actual    decimal.Decimal `json:"actual" swaggertype:"string"`
	Pending   decimal.Decimal `json:"pending" swaggertype:"string"`
	Scheduled decimal.Decimal `json:"scheduled" swaggertype:"string"`
}

// InvoicingScheduleRequest asks for the invoice totals of contracts and subscriptions per month: invoiced, voided and
// still to be invoiced.
type InvoicingScheduleRequest struct {
	PeriodStart     string   `json:"period_start" validate:"required"` // YYYY-MM
	PeriodEnd       string   `json:"period_end" validate:"required"`   // YYYY-MM, at most 36 months from period_start
	Currency        string   `json:"currency" validate:"required"`
	ContractIDs     []string `json:"contract_ids,omitempty"`
	SubscriptionIDs []string `json:"subscription_ids,omitempty"`
}

func (r *InvoicingScheduleRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if len(r.ContractIDs) == 0 && len(r.SubscriptionIDs) == 0 {
		return ierr.NewError("contract_ids or subscription_ids is required").
			WithHint("Set contract_ids, subscription_ids or both").
			Mark(ierr.ErrValidation)
	}
	start, end, err := r.PeriodRange()
	if err != nil {
		return err
	}
	if !end.Before(start.AddDate(0, maxWaterfallMonths, 0)) {
		return ierr.NewErrorf("an invoicing schedule covers at most %d months", maxWaterfallMonths).
			WithHintf("Request at most %d months", maxWaterfallMonths).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PeriodRange returns the first days of the first and last requested months.
func (r *InvoicingScheduleRequest) PeriodRange() (time.Time, time.Time, error) {
	return parsePeriodRange(r.PeriodStart, r.PeriodEnd)
}

type InvoicingScheduleResponse struct {
	Months []*InvoicingScheduleMonth `json:"months"` // one per requested period, in order
}

// InvoicingScheduleMonth splits a month's invoice totals: invoiced on finalized invoices, void on voided ones, and
// upcoming on drafts and previews of invoices not created yet.
type InvoicingScheduleMonth struct {
	Period   string          `json:"period"` // YYYY-MM
	Invoiced decimal.Decimal `json:"invoiced" swaggertype:"string"`
	Void     decimal.Decimal `json:"void" swaggertype:"string"`
	Upcoming decimal.Decimal `json:"upcoming" swaggertype:"string"`
}

// StartRevenueRecognitionRunRequest limits a recognition run to one contract or one customer; empty runs the whole
// environment.
type StartRevenueRecognitionRunRequest struct {
	ContractID string `json:"contract_id,omitempty"`
	CustomerID string `json:"customer_id,omitempty"`
}

func (r *StartRevenueRecognitionRunRequest) Validate() error {
	if r.ContractID != "" && r.CustomerID != "" {
		return ierr.NewError("set contract_id or customer_id, not both").
			WithHint("Run recognition for one contract, one customer, or the whole environment").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// RevenueRecognitionRunStatus is queued until a worker picks the run up, then running, completed or failed.
type RevenueRecognitionRunStatus string

const (
	RevenueRecognitionRunStatusQueued    RevenueRecognitionRunStatus = "queued"
	RevenueRecognitionRunStatusRunning   RevenueRecognitionRunStatus = "running"
	RevenueRecognitionRunStatusCompleted RevenueRecognitionRunStatus = "completed"
	RevenueRecognitionRunStatusFailed    RevenueRecognitionRunStatus = "failed"
)

// RevenueRecognitionRunResponse reports a recognition run started from the tenant API.
type RevenueRecognitionRunResponse struct {
	WorkflowID string                      `json:"workflow_id"`
	RunID      string                      `json:"run_id"`
	Status     RevenueRecognitionRunStatus `json:"status"`
	LastError  string                      `json:"last_error,omitempty"`
	StartedAt  *time.Time                  `json:"started_at,omitempty"`
	ClosedAt   *time.Time                  `json:"closed_at,omitempty"`
}

// RecalculateRevenueRecognitionRequest limits recalculation to one contract or one customer; empty recalculates the whole environment.
type RecalculateRevenueRecognitionRequest struct {
	ContractID string     `json:"contract_id,omitempty"`
	CustomerID string     `json:"customer_id,omitempty"`
	AsOf       *time.Time `json:"as_of,omitempty"`
}

func (r *RecalculateRevenueRecognitionRequest) Validate() error {
	if r.ContractID != "" && r.CustomerID != "" {
		return ierr.NewError("set contract_id or customer_id, not both").
			WithHint("Recalculate revenue recognition for one contract, one customer, or the whole environment").
			Mark(ierr.ErrValidation)
	}
	// Recalculation books ended months as drafts, so a future cutoff would book revenue not yet earned.
	if r.AsOf != nil && r.AsOf.After(clock.Now()) {
		return ierr.NewError("as_of cannot be in the future").
			WithHint("Leave as_of empty to recalculate up to now").
			Mark(ierr.ErrValidation)
	}
	return nil
}
