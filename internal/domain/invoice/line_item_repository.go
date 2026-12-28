package invoice

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// RoundingDifferencesRequest is the input of GetRoundingDifferences.
type RoundingDifferencesRequest struct {
	SubscriptionIDs []string
	// PeriodStartsByLineItemID are the subscription line items to sum, each with the periods billed now. Stored lines
	// for those periods are left out: a preview replaces the draft or invoice that already bills them.
	PeriodStartsByLineItemID map[string][]time.Time
	// ExcludeInvoiceID is the invoice being computed, whose stored lines are about to be replaced.
	ExcludeInvoiceID string
}

// LineItemRepository defines the interface for invoice line item operations.
// Callers that need both an invoice and its line items should fetch them
// independently and compose at the service layer.
type LineItemRepository interface {
	// Create creates a single invoice line item (used for addons / adjustments)
	Create(ctx context.Context, item *InvoiceLineItem) error

	// CreateBulk creates multiple line items; implementations must batch to
	// avoid hitting PostgreSQL's 65 535-parameter limit.
	CreateBulk(ctx context.Context, items []*InvoiceLineItem) error

	// Get retrieves a single line item by ID (tenant-scoped).
	Get(ctx context.Context, id string) (*InvoiceLineItem, error)

	// Update updates mutable fields on a line item: PrepaidCreditsApplied,
	// LineItemDiscount, InvoiceLevelDiscount, Metadata, Status, timestamps.
	Update(ctx context.Context, item *InvoiceLineItem) error
	// ListInvoicesNotOnProduct returns the invoices with a line that has an amount, is not on the product and follows the
	// filter's price or commitment.
	ListInvoicesNotOnProduct(ctx context.Context, filter *types.InvoiceLineItemFilter, productID string) ([]string, error)
	// SetProduct sets the product of the same lines on the filter's invoices, and returns the lines it changed.
	SetProduct(ctx context.Context, filter *types.InvoiceLineItemFilter, productID string) ([]string, error)

	// Delete soft-deletes a line item.
	Delete(ctx context.Context, id string) error

	// ListByInvoiceID retrieves all published line items for a given invoice.
	// Query uses the (tenant_id, environment_id, invoice_id, status) index.
	ListByInvoiceID(ctx context.Context, invoiceID string) ([]*InvoiceLineItem, error)

	// List retrieves invoice line items matching the filter.
	List(ctx context.Context, filter *types.InvoiceLineItemFilter) ([]*InvoiceLineItem, error)

	// GetBilledAmountsBySubscriptionLineItem sums charges/credits on non-voided
	// published invoices whose service period contains asOf (not the subscription
	// period — longer-cadence charges must still match). Missing ids mean nothing billed.
	GetBilledAmountsBySubscriptionLineItem(ctx context.Context, subscriptionLineItemIDs []string, asOf time.Time) (map[string]*BilledAmounts, error)

	// GetRoundingDifferences sums rounding_difference per subscription line item over its lines on other published,
	// non-voided invoices. Missing ids mean nothing was lost to rounding.
	GetRoundingDifferences(ctx context.Context, req RoundingDifferencesRequest) (map[string]decimal.Decimal, error)

	// GetRevenueByCustomer aggregates invoice line item amounts grouped by
	// customer_id, price_type, and currency for DRAFT/FINALIZED invoices within the given period.
	// When customerIDs is non-empty, results are scoped to those customers only.
	GetRevenueByCustomer(ctx context.Context, periodStart, periodEnd time.Time, customerIDs []string) ([]RevenueByCustomerRow, error)

	// GetVoiceMinutesByCustomer aggregates invoice line item quantity (in milliseconds)
	// grouped by customer_id for a specific meter within the given period.
	// When customerIDs is non-empty, results are scoped to those customers only.
	GetVoiceMinutesByCustomer(ctx context.Context, periodStart, periodEnd time.Time, meterID string, customerIDs []string) ([]VoiceMinutesRow, error)

	// GetRevenueTimeSeries aggregates invoice line item amounts grouped by time bucket
	// (date_trunc) and price_type. dateTruncPart must be "day" or "month" for PostgreSQL.
	GetRevenueTimeSeries(ctx context.Context, periodStart, periodEnd time.Time, dateTruncPart string, customerIDs []string) ([]RevenueTimeSeriesRow, error)

	// GetVoiceMinutesTimeSeries aggregates quantity (ms) by time bucket for a meter.
	GetVoiceMinutesTimeSeries(ctx context.Context, periodStart, periodEnd time.Time, meterID, dateTruncPart string, customerIDs []string) ([]VoiceMinutesTimeSeriesRow, error)
}
