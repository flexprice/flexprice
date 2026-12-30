package analytics

import (
	"slices"

	"github.com/flexprice/flexprice/internal/types"
)

type ReportDimension struct {
	Key   string
	Label string
}

// ReportCatalogEntry describes one canned report.
type ReportCatalogEntry struct {
	Key             types.Metric
	Name            string
	Description     string
	Category        types.ReportCategory
	Kind            types.ReportKind
	ValueType       types.ReportValueType
	Improvement     types.ImprovementDirection
	Shapes          []types.Shape
	DefaultShape    types.Shape
	Dimensions      []ReportDimension
	Grains          []types.Grain
	SupportsCompare bool
	VariantOf       types.Metric
	VariantLabel    string
	MaxRangeDays    int
}

var reportCatalog = []ReportCatalogEntry{
	{
		Key:             types.MetricInvoiceTotal,
		Name:            "Total billing",
		Description:     "Finalized invoice totals by issue date",
		Category:        types.ReportCategoryBilling,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricProductBilling,
		Name:            "Billing by product",
		Description:     "Finalized invoice lines by issue date, after discounts and before added tax and credits",
		Category:        types.ReportCategoryBilling,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeBreakdown,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:          types.MetricTotalReceivables,
		Name:         "Total receivables",
		Description:  "Outstanding amount on finalized invoices right now",
		Category:     types.ReportCategoryReceivables,
		Kind:         types.ReportKindSnapshot,
		ValueType:    types.ReportValueTypeMoney,
		DefaultShape: types.ShapeScalar,
	},
	{
		Key:          types.MetricReceivablesAging,
		Name:         "Receivables aging",
		Description:  "Outstanding amount by days past due",
		Category:     types.ReportCategoryReceivables,
		Kind:         types.ReportKindSnapshot,
		ValueType:    types.ReportValueTypeMoney,
		DefaultShape: types.ShapeBreakdown,
	},
	{
		Key:             types.MetricDaysToPay,
		Name:            "Days to pay",
		Description:     "Average days from issue to payment for paid invoices",
		Category:        types.ReportCategoryReceivables,
		Kind:            types.ReportKindRatio,
		ValueType:       types.ReportValueTypeDays,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricARPU,
		SupportsCompare: true,
		Name:            "ARPU",
		Description:     "Billed revenue per billed customer",
		Category:        types.ReportCategoryCustomers,
		Kind:            types.ReportKindRatio,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainMonth},
		VariantLabel:    "Billed",
	},
	{
		Key:             types.MetricARPUPaid,
		SupportsCompare: true,
		Name:            "ARPU (paid)",
		Description:     "Paid revenue per paying customer",
		Category:        types.ReportCategoryCustomers,
		Kind:            types.ReportKindRatio,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainMonth},
		VariantOf:       types.MetricARPU,
		VariantLabel:    "Paid",
	},
	{
		Key:             types.MetricCreditConsumption,
		Name:            "Credit consumption",
		Description:     "Invoice debits split by free and paid source credits, valued at the debit conversion rate",
		Category:        types.ReportCategoryCredits,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: false,
	},
	{
		Key:             types.MetricCreditTopups,
		Name:            "Credit top-ups",
		Description:     "Purchased, free and subscription credit grants",
		Category:        types.ReportCategoryCredits,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:          types.MetricNetBilling,
		Name:         "Net billing",
		Description:  "Finalized invoices by issue date minus finalized credit notes by finalization date",
		Category:     types.ReportCategoryBilling,
		Kind:         types.ReportKindFlow,
		ValueType:    types.ReportValueTypeMoney,
		Improvement:  types.ImprovementHigher,
		DefaultShape: types.ShapeTimeseries,
		Grains:       []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
	},
	{
		Key:          types.MetricActiveCustomers,
		Name:         "Active customers",
		Description:  "Customers with an active or trialing subscription in the period",
		Category:     types.ReportCategoryCustomers,
		Kind:         types.ReportKindRatio,
		ValueType:    types.ReportValueTypeCount,
		Improvement:  types.ImprovementHigher,
		DefaultShape: types.ShapeScalar,
	},
	{
		Key:             types.MetricCheckoutSessions,
		Name:            "Checkout sessions",
		Description:     "Checkout sessions by creation date, with how each one ended",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeCount,
		DefaultShape:    types.ShapeBreakdown,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricCheckoutConversion,
		Name:            "Checkout conversion rate",
		Description:     "Share of checkout sessions created in the period that ended paid",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindRatio,
		ValueType:       types.ReportValueTypePercent,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricPayments,
		Name:            "Payments",
		Description:     "Payments created in the period by status, flow and channel",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeCount,
		DefaultShape:    types.ShapeBreakdown,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricPaymentVolume,
		Name:            "Payment volume",
		Description:     "Amount of payments created in the period by status, flow and channel",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeBreakdown,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricPaymentsCollected,
		Name:            "Collected",
		Description:     "Amount of successful payments by the day the money arrived, before refunds",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementHigher,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricPaymentFailures,
		Name:            "Payment failures",
		Description:     "Failed payment attempts by gateway reason, source and the payment's final outcome",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeCount,
		Improvement:     types.ImprovementLower,
		DefaultShape:    types.ShapeBreakdown,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:             types.MetricRefunds,
		Name:            "Refunds",
		Description:     "Amount of successful refunds by the day they succeeded",
		Category:        types.ReportCategoryPayments,
		Kind:            types.ReportKindFlow,
		ValueType:       types.ReportValueTypeMoney,
		Improvement:     types.ImprovementLower,
		DefaultShape:    types.ShapeTimeseries,
		Grains:          []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
		SupportsCompare: true,
	},
	{
		Key:          types.MetricEventsVolume,
		Name:         "Events volume",
		Description:  "Metered events per meter",
		Category:     types.ReportCategoryUsage,
		Kind:         types.ReportKindFlow,
		ValueType:    types.ReportValueTypeCount,
		DefaultShape: types.ShapeTimeseries,
		Grains:       []types.Grain{types.GrainDay, types.GrainWeek, types.GrainMonth},
	},
}

var dimensionLabels = map[string]string{
	"customer_id":          "Customer",
	"product_id":           "Product",
	"invoice_type":         "Invoice type",
	"aging_bucket":         "Aging bucket",
	"transaction_reason":   "Reason",
	"meter_id":             "Meter",
	"credit_type":          "Credit type",
	"checkout_outcome":     "Outcome",
	"checkout_action":      "Checkout type",
	"payment_provider":     "Payment provider",
	"payment_status_group": "Status",
	"payment_flow":         "Flow",
	"payment_channel":      "Channel",
	"payment_gateway":      "Gateway",
	"payment_method_type":  "Payment method",
	"refund_reason":        "Reason",
	"failure_reason":       "Failure reason",
	"failure_source":       "Failure source",
	"payment_origin":       "Started from",
	"payment_outcome":      "Payment outcome",
}

// Shapes and dimensions come from the billing metric.
func ReportCatalog() []ReportCatalogEntry {
	out := make([]ReportCatalogEntry, len(reportCatalog))
	for i, e := range reportCatalog {
		bm := billingMetrics[e.Key]
		e.Shapes = slices.Clone(bm.Shapes)
		e.Dimensions = nil
		for _, d := range bm.Dimensions {
			if label, ok := dimensionLabels[d]; ok {
				e.Dimensions = append(e.Dimensions, ReportDimension{Key: d, Label: label})
			}
		}
		e.MaxRangeDays = bm.MaxRangeDays
		e.Grains = slices.Clone(e.Grains)
		out[i] = e
	}
	return out
}

func LookupReport(key string) (*ReportCatalogEntry, bool) {
	for _, e := range ReportCatalog() {
		if string(e.Key) == key {
			return &e, true
		}
	}
	return nil, false
}
