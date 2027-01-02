package analytics

import (
	"github.com/flexprice/flexprice/internal/types"
)

// BillingMetric describes one billing-family aggregate.
type BillingMetric struct {
	Metric     types.Metric
	Dimensions []string
	Shapes     []types.Shape
	// Forces currency into the group-by.
	Currency bool
	// Point-in-time metric; no time window.
	Snapshot bool
	// Widest allowed range in days; 0 = unlimited.
	MaxRangeDays int
}

func invoiceTotalMetric(m types.Metric) *BillingMetric {
	return &BillingMetric{
		Metric:     m,
		Dimensions: []string{"currency", "customer_id", "invoice_type"},
		Shapes:     types.AllShapes,
		Currency:   true,
	}
}

func currencyMetric(m types.Metric, shapes ...types.Shape) *BillingMetric {
	return &BillingMetric{
		Metric:     m,
		Dimensions: []string{"currency"},
		Shapes:     shapes,
		Currency:   true,
	}
}

var paymentDimensions = []string{"payment_status_group", "payment_flow", "payment_channel", "payment_gateway", "payment_method_type", "currency"}

var refundDimensions = []string{"refund_reason", "payment_gateway", "currency"}

var billingMetrics = map[types.Metric]*BillingMetric{
	types.MetricTotalReceivables: {
		Metric:     types.MetricTotalReceivables,
		Dimensions: []string{"currency"},
		Shapes:     []types.Shape{types.ShapeScalar},
		Currency:   true,
		Snapshot:   true,
	},
	types.MetricReceivablesAging: {
		Metric:     types.MetricReceivablesAging,
		Dimensions: []string{"aging_bucket", "customer_id", "currency"},
		Shapes:     []types.Shape{types.ShapeBreakdown},
		Currency:   true,
		Snapshot:   true,
	},
	types.MetricDaysToPay: {
		Metric:     types.MetricDaysToPay,
		Dimensions: []string{"customer_id", "currency"},
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricARPUPaid: currencyMetric(types.MetricARPUPaid, types.ShapeScalar, types.ShapeTimeseries),
	types.MetricARPU:     currencyMetric(types.MetricARPU, types.ShapeScalar, types.ShapeTimeseries),
	types.MetricCreditConsumption: {
		Metric:     types.MetricCreditConsumption,
		Dimensions: []string{"customer_id", "currency", "credit_type"},
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricCreditTopups: {
		Metric:     types.MetricCreditTopups,
		Dimensions: []string{"transaction_reason", "customer_id", "currency"},
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricInvoiceTotal: invoiceTotalMetric(types.MetricInvoiceTotal),
	types.MetricProductBilling: {
		Metric:     types.MetricProductBilling,
		Dimensions: []string{"product_id", "customer_id", "currency"},
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricNetBilling:      currencyMetric(types.MetricNetBilling, types.ShapeScalar, types.ShapeTimeseries),
	types.MetricActiveCustomers: currencyMetric(types.MetricActiveCustomers, types.ShapeScalar),
	types.MetricCheckoutSessions: {
		Metric:     types.MetricCheckoutSessions,
		Dimensions: []string{"checkout_outcome", "checkout_action", "payment_provider", "customer_id"},
		Shapes:     types.AllShapes,
	},
	types.MetricCheckoutConversion: {
		Metric:     types.MetricCheckoutConversion,
		Dimensions: []string{"checkout_action", "payment_provider", "customer_id"},
		Shapes:     types.AllShapes,
	},
	types.MetricPayments: {
		Metric:     types.MetricPayments,
		Dimensions: paymentDimensions,
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricPaymentVolume: {
		Metric:     types.MetricPaymentVolume,
		Dimensions: paymentDimensions,
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricPaymentsCollected: {
		Metric:     types.MetricPaymentsCollected,
		Dimensions: paymentDimensions,
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricPaymentFailures: {
		Metric:     types.MetricPaymentFailures,
		Dimensions: []string{"failure_reason", "failure_source", "payment_gateway", "payment_method_type", "payment_outcome", "payment_origin", "currency"},
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricRefunds: {
		Metric:     types.MetricRefunds,
		Dimensions: refundDimensions,
		Shapes:     types.AllShapes,
		Currency:   true,
	},
	types.MetricEventsVolume: {
		Metric:       types.MetricEventsVolume,
		Dimensions:   []string{"meter_id"},
		Shapes:       []types.Shape{types.ShapeTimeseries, types.ShapeBreakdown},
		MaxRangeDays: 7,
	},
}

func LookupBillingMetric(m types.Metric) (*BillingMetric, bool) {
	bm, ok := billingMetrics[m]
	return bm, ok
}

// BillingMetrics lists every registered metric key.
func BillingMetrics() []types.Metric {
	out := make([]types.Metric, 0, len(billingMetrics))
	for m := range billingMetrics {
		out = append(out, m)
	}
	return out
}
