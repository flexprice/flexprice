package clickhouse

import (
	"strings"

	"github.com/flexprice/flexprice/internal/types"
)

// billingSQL holds a metric's ClickHouse fragments.
type billingSQL struct {
	Table   string
	TimeCol string
	Measure string
	// Aggregate name and argument.
	Agg string
	Arg string
	// Conditional Measure for ratio metrics.
	CompareMeasure func(cond string) string
	Where          []string
	// Dimension expressions differing from name.
	DimExprs map[string]string
	// Replaces Table with a derived source over the reports database; window is the time predicate on TimeCol.
	From func(db, window string) string
	// Replaces the generic builder.
	Build func(buildInput) (*reportQuery, error)
}

func (s *billingSQL) dimExpr(d string) string {
	if e, ok := s.DimExprs[d]; ok {
		return e
	}
	return d
}

const agingBucketExpr = "multiIf(nullIf(due_date, toDateTime64(0, 6)) IS NULL, 'No due date', " +
	"dateDiff('day', due_date, now64(6, 'UTC'), 'UTC') <= 0, 'Current', " +
	"dateDiff('day', due_date, now64(6, 'UTC'), 'UTC') <= 30, '1-30', " +
	"dateDiff('day', due_date, now64(6, 'UTC'), 'UTC') <= 60, '31-60', " +
	"dateDiff('day', due_date, now64(6, 'UTC'), 'UTC') <= 90, '61-90', '90+')"

var (
	checkoutPaid = "checkout_status = '" + string(types.CheckoutStatusCompleted) + "'"
	// The gateway returned a payment page; works whether PeerDB lands the JSON as NULL, '' or 'null'.
	checkoutReachedGateway = "ifNull(toString(provider_result), '') NOT IN ('', 'null', '{}')"
	// How a checkout session ended: paid, open, payment_failed, setup_failed, cancelled or abandoned.
	// Older sessions may carry a 'cancelled' status.
	checkoutOutcomeExpr = "multiIf(" + checkoutPaid + ", 'paid', " +
		"checkout_status IN (" + quotedList(types.ActiveCheckoutStatuses()) + "), 'open', " +
		"checkout_status = '" + string(types.CheckoutStatusFailed) + "' AND " + checkoutReachedGateway + ", 'payment_failed', " +
		"checkout_status = '" + string(types.CheckoutStatusFailed) + "', 'setup_failed', " +
		"checkout_status = 'cancelled' OR ifNull(cancelled_at, " + chEpoch + ") > " + chEpoch + ", 'cancelled', 'abandoned')"
	checkoutActionExpr = "action"
)

var (
	paymentTrigger = "JSONExtractString(ifNull(toString(p.metadata), ''), '" + types.MetadataKeyPaymentTrigger + "')"
	paymentSource  = "JSONExtractString(ifNull(toString(p.metadata), ''), 'payment_source')"
	// Older auto-charges carry payment_source; newer ones payment_trigger. Imports from a gateway
	// (e.g. paddle_external) are external even when stored as payment links.
	paymentChannelExpr = "multiIf(" + paymentTrigger + " = '" + types.PaymentTriggerInvoiceAutoCharge + "' OR " +
		paymentSource + " IN ('" + types.PaymentTriggerInvoiceAutoCharge + "', 'subscription_auto_payment'), 'auto_charge', " +
		"endsWith(" + paymentSource + ", '_external'), 'external', " +
		"p.payment_method_type = '" + string(types.PaymentMethodTypePaymentLink) + "', 'payment_link', " +
		"p.payment_method_type = '" + string(types.PaymentMethodTypeOffline) + "', 'offline', " +
		"p.payment_method_type = '" + string(types.PaymentMethodTypeCredits) + "', 'credits', 'other')"
	paymentStatusGroupExpr = "multiIf(p.payment_status IN ('" + string(types.PaymentStatusSucceeded) + "', '" + string(types.PaymentStatusOverpaid) + "'), 'paid', " +
		"p.payment_status IN ('" + string(types.PaymentStatusRefunded) + "', '" + string(types.PaymentStatusPartiallyRefunded) + "'), 'refunded', " +
		"lower(p.payment_status))"
	paymentReason = "ifNull(i.billing_reason, '')"
	// The invoice's purpose; purchased top-ups carry the wallet transaction in invoice metadata.
	paymentFlowExpr = "multiIf(" +
		paymentReason + " IN (" + quotedList(types.PaymentRenewalReasons) + "), 'renewal', " +
		paymentReason + " = '" + string(types.InvoiceBillingReasonWalletAutoTopup) + "' OR JSONHas(ifNull(toString(i.metadata), ''), 'wallet_transaction_id'), 'topup', " +
		paymentReason + " IN (" + quotedList(types.PaymentNewSubscriptionReasons) + "), 'new_subscription', " +
		paymentReason + " IN (" + quotedList(types.PaymentUpgradeReasons) + "), 'upgrade', " +
		"lower(" + paymentReason + ") IN ('', 'manual'), 'one_off', 'other')"
	// Some deleted payments carry 'archived' in payment_status rather than status.
	paymentsWhere = []string{"payment_status != '" + string(types.StatusArchived) + "'"}
	// Refunded payments were collected first, so they count as collected.
	paymentsCollectedWhere = []string{"payment_status IN (" + quotedList([]types.PaymentStatus{
		types.PaymentStatusSucceeded, types.PaymentStatusOverpaid, types.PaymentStatusRefunded, types.PaymentStatusPartiallyRefunded,
	}) + ")"}
	refundsWhere = []string{"refund_status = '" + string(types.RefundStatusSucceeded) + "'"}
	// What the gateway refunded, which can be less than requested; older rows never set it.
	refundedAmount = "if(settled_amount > 0, settled_amount, amount)"
)

// latestRows keeps each id's newest copied version; the caller's status and deleted filters apply to it.
func latestRows(db, table string) string {
	return "SELECT * FROM " + db + "." + table +
		" WHERE tenant_id = {tenant_id:String} AND environment_id = {environment_id:String}" +
		" ORDER BY id, _peerdb_version DESC LIMIT 1 BY id"
}

// attemptError reads one field of a payment attempt's error_details.
func attemptError(key string) string {
	return "nullIf(JSONExtractString(ifNull(toString(a.error_details), ''), '" + key + "'), '')"
}

// attemptsFrom labels each attempt with its gateway failure reason and source, and its payment's
// currency, gateway, method, final outcome and whether a checkout session started it.
func attemptsFrom(db, _ string) string {
	return "SELECT a.*, " +
		"coalesce(" + attemptError("reason") + ", " + attemptError("code") + ", 'unknown') AS failure_reason, " +
		"lower(coalesce(" + attemptError("source") + ", 'unknown')) AS failure_source, " +
		"p.currency AS currency, p.payment_gateway AS payment_gateway, p.payment_method_type AS payment_method_type, " +
		paymentStatusGroupExpr + " AS payment_outcome, " +
		"if((p.tenant_id, p.environment_id, p.id) IN (SELECT tenant_id, environment_id, ifNull(checkout_payment_id, '') FROM (" + latestRows(db, "checkout_sessions") + ")), 'checkout', 'other') AS payment_origin " +
		"FROM (" + latestRows(db, "payment_attempts") + ") AS a " +
		"INNER JOIN (SELECT id, tenant_id, environment_id, currency, payment_gateway, payment_method_type, payment_status FROM (" + latestRows(db, "payments") + ") WHERE _peerdb_is_deleted = 0) AS p ON p.id = a.payment_id"
}

// paymentsFrom labels each payment with its status group, flow and channel.
// Invoices in any status count, so a payment on a deleted invoice keeps its purpose; one with no invoice is left out.
// collected_at falls back to created_at for older payments without succeeded_at.
func paymentsFrom(db, _ string) string {
	return "SELECT p.*, " +
		paymentStatusGroupExpr + " AS payment_status_group, " +
		paymentFlowExpr + " AS payment_flow, " +
		paymentChannelExpr + " AS payment_channel, " +
		"ifNull(nullIf(p.succeeded_at, " + chEpoch + "), p.created_at) AS collected_at " +
		"FROM (" + latestRows(db, "payments") + ") AS p " +
		"INNER JOIN (SELECT id, billing_reason, metadata FROM (" + latestRows(db, "invoices") + ") WHERE _peerdb_is_deleted = 0) AS i ON i.id = p.destination_id"
}

// invoiceLinesFrom returns the lines of invoices finalized and issued in the window, each with its net amount.
// Reading only those invoices' lines keeps the scan off the tenant's whole line history.
func invoiceLinesFrom(db, window string) string {
	invoices := "SELECT id, issue_date FROM (" + latestRows(db, "invoices") + ")" +
		" WHERE _peerdb_is_deleted = 0 AND status = '" + string(types.StatusPublished) + "'" +
		" AND invoice_status = '" + string(types.InvoiceStatusFinalized) + "' AND " + window
	lines := "SELECT * FROM " + db + ".invoice_line_items" +
		" WHERE tenant_id = {tenant_id:String} AND environment_id = {environment_id:String}" +
		" AND invoice_id IN (SELECT id FROM (" + invoices + "))" +
		" ORDER BY id, _peerdb_version DESC LIMIT 1 BY id"
	return "SELECT li.*, i.issue_date AS issue_date, " +
		"li.amount - ifNull(li.line_item_discount, 0) - ifNull(li.invoice_level_discount, 0) AS net_amount " +
		"FROM (" + lines + ") AS li INNER JOIN (" + invoices + ") AS i ON i.id = li.invoice_id"
}

func checkoutConversionIf(cond string) string {
	return "if(countIf(" + cond + ") = 0, NULL, countIf(" + checkoutPaid + " AND " + cond + ") / countIf(" + cond + "))"
}

func invoiceIssueTime(prefix string) string { return prefix + "issue_date" }

func invoiceTotalSQL(timeCol string) *billingSQL {
	return &billingSQL{
		Table:   "invoices",
		TimeCol: timeCol,
		Measure: "sum(total)",
		Agg:     "sum",
		Arg:     "total",
		Where:   []string{"invoice_status = '" + string(types.InvoiceStatusFinalized) + "'"},
	}
}

func netBillingSQL(m types.Metric, invoiceTime func(prefix string) string) *billingSQL {
	return &billingSQL{
		Build: func(in buildInput) (*reportQuery, error) {
			return buildNetBilling(m, invoiceTime, in)
		},
	}
}

var (
	paidIn = "payment_status IN ('" + string(types.PaymentStatusSucceeded) + "','" + string(types.PaymentStatusOverpaid) + "')"
	// Open invoices with a balance.
	receivableWhere = []string{
		"invoice_status = '" + string(types.InvoiceStatusFinalized) + "'",
		"amount_remaining > 0",
	}
)

func ratioIf(col, cond string) string {
	return "if(uniqExactIf(customer_id, " + cond + ") = 0, NULL, sumIf(" + col + ", " + cond + ") / uniqExactIf(customer_id, " + cond + "))"
}

func quotedList[T ~string](vs []T) string {
	q := make([]string, len(vs))
	for i, v := range vs {
		q[i] = "'" + string(v) + "'"
	}
	return strings.Join(q, ",")
}

var billingSQLs = map[types.Metric]*billingSQL{
	types.MetricTotalReceivables: {
		Table:   "invoices",
		TimeCol: "finalized_at",
		Measure: "sum(amount_remaining)",
		Agg:     "sum",
		Arg:     "amount_remaining",
		Where:   receivableWhere,
	},
	types.MetricReceivablesAging: {
		Table:    "invoices",
		TimeCol:  "finalized_at",
		Measure:  "sum(amount_remaining)",
		Agg:      "sum",
		Arg:      "amount_remaining",
		Where:    receivableWhere,
		DimExprs: map[string]string{"aging_bucket": agingBucketExpr},
	},
	types.MetricDaysToPay: {
		Table:   "invoices",
		TimeCol: "paid_at",
		Measure: "avg(dateDiff('day', issue_date, paid_at, 'UTC'))",
		Agg:     "avg",
		Arg:     "dateDiff('day', issue_date, paid_at, 'UTC')",
		Where: []string{
			paidIn,
			"paid_at > " + chEpoch,
			"issue_date > " + chEpoch,
		},
	},
	types.MetricARPUPaid: {
		Table:   "invoices",
		TimeCol: "paid_at",
		Measure: "sum(amount_paid) / uniqExact(customer_id)",
		CompareMeasure: func(c string) string {
			return ratioIf("amount_paid", c)
		},
		Where: []string{paidIn, "paid_at > " + chEpoch},
	},
	types.MetricARPU: {
		Table:   "invoices",
		TimeCol: "issue_date",
		Measure: "sum(total) / uniqExact(customer_id)",
		CompareMeasure: func(c string) string {
			return ratioIf("total", c)
		},
		Where: []string{"invoice_status = '" + string(types.InvoiceStatusFinalized) + "'"},
	},
	types.MetricCreditConsumption: {
		Build: buildCreditConsumption,
	},
	types.MetricCreditTopups: {
		Table:   "wallet_transactions",
		TimeCol: "created_at",
		Measure: "sum(amount)",
		Agg:     "sum",
		Arg:     "amount",
		Where: []string{
			"type = '" + string(types.TransactionTypeCredit) + "'",
			"transaction_status = '" + string(types.TransactionStatusCompleted) + "'",
			"transaction_reason IN (" + quotedList(types.CreditTopupReasons) + ")",
		},
	},
	types.MetricInvoiceTotal: invoiceTotalSQL("issue_date"),
	types.MetricProductBilling: {
		From:     invoiceLinesFrom,
		TimeCol:  "issue_date",
		Measure:  "sum(net_amount)",
		Agg:      "sum",
		Arg:      "net_amount",
		DimExprs: map[string]string{"product_id": "ifNull(product_id, '')"},
	},
	types.MetricNetBilling:      netBillingSQL(types.MetricNetBilling, invoiceIssueTime),
	types.MetricActiveCustomers: {Build: buildActiveCustomers},
	types.MetricCheckoutSessions: {
		From:     func(db, _ string) string { return latestRows(db, "checkout_sessions") },
		TimeCol:  "created_at",
		Measure:  "count()",
		Agg:      "count",
		DimExprs: map[string]string{"checkout_outcome": checkoutOutcomeExpr, "checkout_action": checkoutActionExpr},
	},
	types.MetricCheckoutConversion: {
		From:           func(db, _ string) string { return latestRows(db, "checkout_sessions") },
		TimeCol:        "created_at",
		Measure:        "if(count() = 0, NULL, countIf(" + checkoutPaid + ") / count())",
		CompareMeasure: checkoutConversionIf,
		DimExprs:       map[string]string{"checkout_action": checkoutActionExpr},
	},
	types.MetricPayments: {
		From:    paymentsFrom,
		TimeCol: "created_at",
		Measure: "count()",
		Agg:     "count",
		Where:   paymentsWhere,
	},
	types.MetricPaymentVolume: {
		From:    paymentsFrom,
		TimeCol: "created_at",
		Measure: "sum(amount)",
		Agg:     "sum",
		Arg:     "amount",
		Where:   paymentsWhere,
	},
	types.MetricPaymentsCollected: {
		From:    paymentsFrom,
		TimeCol: "collected_at",
		Measure: "sum(amount)",
		Agg:     "sum",
		Arg:     "amount",
		Where:   paymentsCollectedWhere,
	},
	types.MetricPaymentFailures: {
		From:    attemptsFrom,
		TimeCol: "created_at",
		Measure: "count()",
		Agg:     "count",
		Where:   []string{"payment_status = '" + string(types.PaymentStatusFailed) + "'"},
	},
	types.MetricRefunds: {
		From:    func(db, _ string) string { return latestRows(db, "refunds") },
		TimeCol: "succeeded_at",
		Measure: "sum(" + refundedAmount + ")",
		Agg:     "sum",
		Arg:     refundedAmount,
		Where:   refundsWhere,
	},
	types.MetricEventsVolume: {Build: buildEventsVolume},
}
