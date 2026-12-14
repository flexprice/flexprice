package banktransaction

import (
	"testing"
	"time"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestPaymentClassifier(t *testing.T) {
	received := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	due := func(days int) *time.Time { d := received.AddDate(0, 0, days); return &d }
	inv := func(id, number, customer, currency string, remaining int64, dueIn int) *invoice.Invoice {
		return &invoice.Invoice{
			ID: id, InvoiceNumber: lo.ToPtr(number), CustomerID: customer, Currency: currency,
			AmountDue: decimal.NewFromInt(remaining), AmountRemaining: decimal.NewFromInt(remaining), DueDate: due(dueIn),
		}
	}
	open := []*invoice.Invoice{
		inv("inv_ember", "MOCK-ND-45", "cust_ember", "usd", 9065, -5),
		inv("inv_granite", "MOCK-ND-22", "cust_granite", "usd", 8934, -5),
		inv("inv_iris_2", "MOCK-OD-44-2", "cust_iris", "usd", 6693, -40),
		inv("inv_iris_3", "MOCK-OD-44-3", "cust_iris", "usd", 6964, -30),
		inv("inv_nimbus_1", "MOCK-HD-9-1", "cust_nimbus", "usd", 6736, -20),
		inv("inv_nimbus_2", "MOCK-HD-9-2", "cust_nimbus", "usd", 7007, -10),
		inv("inv_nimbus_3", "MOCK-HD-9-3", "cust_nimbus", "usd", 500, -10),
		inv("inv_juniper", "MOCK-OD-45-1", "cust_juniper", "usd", 7035, -15),
		inv("inv_other_7035_a", "MOCK-OD-46-1", "cust_other_a", "usd", 7035, -12),
		inv("inv_other_7035_b", "MOCK-OD-47-1", "cust_other_b", "usd", 7035, -11),
		inv("inv_summit", "MOCK-FX-Z-INR_OD", "cust_summit", "inr", 4620, -5),
		inv("inv_delta_freight", "INV-202611-00001", "cust_delta_freight", "usd", 30000, -3),
		inv("inv_lumen_2", "MOCK-CH-37-2", "cust_lumen", "usd", 6693, -9),
		inv("inv_lumen_3", "MOCK-CH-37-3", "cust_lumen", "usd", 6964, -8),
		inv("inv_d_1_1", "MOCK-D-1-1", "cust_d", "usd", 100, -8),
		inv("inv_pair_a", "PAIR-1", "cust_pair", "usd", 300, -30),
		inv("inv_pair_b", "PAIR-2", "cust_pair", "usd", 700, -20),
		inv("inv_pair_c", "PAIR-3", "cust_pair", "usd", 400, -10),
		inv("inv_pair_d", "PAIR-4", "cust_pair", "usd", 600, -5),
		inv("inv_digits", "20261187", "cust_digits", "usd", 4321, -5),
		inv("inv_digits_2", "20261188", "cust_digits", "usd", 1000, -4),
		inv("inv_eur_only", "EUR-1001", "cust_eur_only", "eur", 900, -5),
		inv("inv_paid_next", "MOCK-ND-98", "cust_paid", "usd", 400, -10),
		inv("inv_year", "2025-AB-5678", "cust_year", "usd", 2500, -10),
	}
	paid := []*invoice.Invoice{inv("inv_paid", "MOCK-ND-99", "cust_paid", "usd", 0, -40)}

	payIn := func(amount int64, currency, narration string) *bankline.BankTransaction {
		return &bankline.BankTransaction{
			ID: "btxn_" + narration, Amount: decimal.NewFromInt(amount),
			Currency: currency, Narration: lo.ToPtr(narration), ValueDate: received,
		}
	}
	pay := func(amount int64, narration string) *bankline.BankTransaction {
		return payIn(amount, "usd", narration)
	}

	tests := []struct {
		name             string
		payment          *bankline.BankTransaction
		customerID       string
		source           customerSource
		signals          []customerSignal
		aiReferences     []string
		claimed          map[string]string
		duplicateOf      string
		want             types.MatchClassification
		wantRule         types.MatchRule
		wantInvoices     []string
		wantApply        []string
		wantCustomerID   string
		wantSource       customerSource
		wantLeftToPerson bool
		wantConfidence   string
		// wantReserves: the result holds its invoices against later lines of the run.
		wantReserves *bool
	}{
		{
			name: "invoice number in the narration, exact amount", payment: pay(9065, "NEFT CR-HDFC0001234-EMBER FOODS-INV MOCK-ND-45"),
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"}, wantApply: []string{"9065"}, wantCustomerID: "cust_ember",
		},
		{
			name: "invoice number with less money is a partial payment", payment: pay(5000, "RTGS CR-GRANITE SYSTEMS INC-PART PAYMENT MOCK-ND-22"),
			want: types.MatchClassificationPartialPayment, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_granite"}, wantApply: []string{"5000"},
		},
		{
			name: "two invoice numbers adding up to the payment", payment: pay(13657, "WIRE IN IRIS ENERGY LLC REF MOCK-OD-44-2 MOCK-OD-44-3"),
			want: types.MatchClassificationMultipleInvoices, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_iris_2", "inv_iris_3"}, wantApply: []string{"6693", "6964"},
		},
		{
			name: "invoice numbers without their prefix", payment: pay(13657, "WIRE IN LUMEN HEALTH CH-37-2 CH-37-3"),
			want: types.MatchClassificationMultipleInvoices, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_lumen_2", "inv_lumen_3"},
		},
		{
			name: "invoice number with more money is an overpayment, applying only what is owed", payment: pay(9500, "MOCK-ND-45"),
			want: types.MatchClassificationOverpayment, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"}, wantApply: []string{"9065"},
		},
		{
			name: "separators, spaces and leading zeros are ignored", payment: pay(30000, "CHEQUE DEP DELTA FREIGHT INV202611 1"),
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_delta_freight"},
		},
		{
			name: "a short number never matches inside a longer one", payment: pay(100, "MOCK-D-11-2"),
			want: types.MatchClassificationUnknownCustomer, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "invoice number in another currency", payment: pay(4620, "WIRE IN SUMMIT FOODS MOCK-FX-Z-INR_OD"),
			want: types.MatchClassificationCurrencyMismatch, wantRule: types.MatchRuleReference,
		},
		{
			name: "invoice already paid", payment: pay(500, "MOCK-ND-99"),
			want: types.MatchClassificationDoublePayment, wantRule: types.MatchRuleReference,
		},
		{
			name: "invoice an earlier payment already settles", payment: pay(9065, "MOCK-ND-45"), claimed: map[string]string{"inv_ember": "pay_earlier"},
			want: types.MatchClassificationDoublePayment, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"},
		},
		{
			name: "duplicate of an earlier payment", payment: pay(9065, "MOCK-ND-45"), duplicateOf: "pay_earlier",
			want: types.MatchClassificationDuplicateSuspect, wantRule: types.MatchRuleDuplicate,
		},
		{
			name: "learned payer and exact amount is only likely", payment: pay(7035, "IMPS CR"), customerID: "cust_juniper", source: customerSourceAlias,
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleAlias, wantInvoices: []string{"inv_juniper"}, wantReserves: lo.ToPtr(true),
		},
		{
			name: "a payer name guess and exact amount reserves nothing", payment: pay(7035, "IMPS CR"), customerID: "cust_juniper", source: customerSourceName,
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_juniper"}, wantReserves: lo.ToPtr(false),
		},
		{
			name: "the AI's customer and exact amount reserves nothing", payment: pay(7035, "IMPS CR"), customerID: "cust_juniper", source: customerSourceAI,
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_juniper"}, wantReserves: lo.ToPtr(false),
		},
		{
			name: "customer recorded on the payment and exact amount", payment: pay(7035, "IMPS CR"), customerID: "cust_juniper", source: customerSourcePayment,
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_juniper"}, wantLeftToPerson: true,
		},
		{
			name: "invoice number matched only by its digits is only likely", payment: pay(4321, "NEFT CR 20261187"),
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_digits"}, wantConfidence: "0.8", wantReserves: lo.ToPtr(false),
		},
		{
			name: "an invoice number of another customer than the learned payer leaves the customer unclear", payment: pay(9065, "NEFT CR MOCK-ND-45"), customerID: "cust_granite", source: customerSourceAlias,
			want: types.MatchClassificationCustomerUnclear, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "invoice number and the payer's own customer is exact", payment: pay(9065, "NEFT CR MOCK-ND-45"), customerID: "cust_ember", source: customerSourceName,
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"},
		},
		{
			name: "payer name and exact amount is only likely", payment: pay(7035, "IMPS CR JUNIPER ENERGY PVT LTD"), customerID: "cust_juniper", source: customerSourceName,
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_juniper"},
		},
		{
			name: "an exact amount with no customer is never guessed", payment: pay(7035, "IMPS CR"),
			want: types.MatchClassificationUnknownCustomer, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "one exact amount in the window without a customer is still an unknown customer", payment: pay(9065, "WIRE IN SOMEONE"),
			want: types.MatchClassificationUnknownCustomer, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "invoices of a customer found by name that add up exactly are only likely", payment: pay(13743, "ACH CREDIT NIMBUS LOGISTICS PAYMENT OCT NOV"), customerID: "cust_nimbus", source: customerSourceName,
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleSubset, wantInvoices: []string{"inv_nimbus_1", "inv_nimbus_2"},
		},
		{
			name: "two sets of the same size adding up is ambiguous", payment: pay(1000, "PAIR"), customerID: "cust_pair", source: customerSourcePayment,
			want: types.MatchClassificationAmbiguousMatch, wantRule: types.MatchRuleSubset, wantLeftToPerson: true,
		},
		{
			name: "more than the customer owes", payment: pay(50000, "X"), customerID: "cust_nimbus", source: customerSourcePayment,
			want: types.MatchClassificationOverpayment, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_nimbus_1", "inv_nimbus_2", "inv_nimbus_3"}, wantLeftToPerson: true,
		},
		{
			name: "less than the oldest open invoice", payment: pay(1000, "X"), customerID: "cust_nimbus", source: customerSourceName,
			want: types.MatchClassificationPartialPayment, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_nimbus_1"}, wantApply: []string{"1000"},
		},
		{
			name: "known customer with nothing open", payment: pay(1000, "X"), customerID: "cust_nobody", source: customerSourcePayment,
			want: types.MatchClassificationNoMatchingInvoice, wantRule: types.MatchRuleNone, wantLeftToPerson: true,
		},
		{
			name: "nothing to go on", payment: pay(2000, "WIRE IN HOOLI INC"),
			want: types.MatchClassificationUnknownCustomer, wantRule: types.MatchRuleNone,
		},
		{
			name: "an INR payer nobody knows is an unknown customer, whatever currency the open invoices are in", payment: payIn(219141, "inr", "NEFT CR-ICIC0SF0002-DRIZZ AUTOMATION TECHNOLOGIES PRIVATE LIMITED"),
			want: types.MatchClassificationUnknownCustomer, wantRule: types.MatchRuleNone,
		},
		{
			name: "a known customer whose open invoices are all in another currency", payment: pay(900, "WIRE"), customerID: "cust_eur_only", source: customerSourcePayment,
			want: types.MatchClassificationCurrencyMismatch, wantRule: types.MatchRuleNone, wantInvoices: []string{"inv_eur_only"}, wantApply: []string{"0"},
		},
		{
			name: "a known customer with nothing open in any currency", payment: payIn(900, "inr", "WIRE"), customerID: "cust_nobody", source: customerSourceName,
			want: types.MatchClassificationNoMatchingInvoice, wantRule: types.MatchRuleNone,
		},
		{
			name: "an income-tax refund is not a customer payment", payment: payIn(229050, "inr", "NEFT CR-SBIN0000TBU-ITDTAX REFUND 2026-27 ABOCS2920D-ACME PRIVATE LIM"),
			want: types.MatchClassificationNotCustomerPayment, wantRule: types.MatchRuleNone,
		},
		{
			name: "bank interest is not a customer payment", payment: payIn(120, "inr", "INT.PD:01-11-2026 TO 30-11-2026"),
			want: types.MatchClassificationNotCustomerPayment, wantRule: types.MatchRuleNone,
		},
		{
			name: "an AI customer the written invoice number agrees with is exact: the reference is the stronger signal", payment: pay(9065, "NEFT CR MOCK-ND-45"), customerID: "cust_ember", source: customerSourceAI,
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"}, wantSource: customerSourceReference,
		},
		{
			name: "an AI-suggested customer with an exact amount is likely", payment: pay(7035, "IMPS CR JNPR"), customerID: "cust_juniper", source: customerSourceAI,
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_juniper"},
		},
		{
			name: "an alias and the AI naming different customers leave the customer unclear, with no invoices", payment: pay(7035, "IMPS CR JNPR"),
			signals: []customerSignal{{source: customerSourceAlias, customerID: "cust_juniper"}, {source: customerSourceAI, customerID: "cust_other_a"}},
			want:    types.MatchClassificationCustomerUnclear, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "the customer recorded on the payment wins over another customer's invoice number", payment: pay(7035, "NEFT CR MOCK-ND-45"), customerID: "cust_juniper", source: customerSourcePayment,
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_juniper"}, wantCustomerID: "cust_juniper", wantSource: customerSourcePayment, wantLeftToPerson: true,
		},
		{
			name: "an invoice number only the AI read names the customer and the invoice, but only as likely", payment: pay(9065, "IMPS CR 88213"),
			aiReferences: []string{"MOCK-ND-45"},
			want:         types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"}, wantCustomerID: "cust_ember", wantSource: customerSourceReference,
		},
		{
			name: "a written invoice number and one only the AI read that add up are only likely", payment: pay(1000, "NEFT CR PAIR-1"),
			aiReferences: []string{"PAIR-2"},
			want:         types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_pair_a", "inv_pair_b"}, wantConfidence: "0.8", wantReserves: lo.ToPtr(false),
		},
		{
			name: "two invoice numbers, one an earlier line of the run already pays, are a double payment", payment: pay(1000, "NEFT CR PAIR-1 PAIR-2"),
			claimed: map[string]string{"inv_pair_a": "btxn_earlier"},
			want:    types.MatchClassificationDoublePayment, wantRule: types.MatchRuleReference,
		},
		{
			name: "a narration naming a paid invoice and an open one is only likely", payment: pay(400, "NEFT CR MOCK-ND-99 MOCK-ND-98"),
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_paid_next"}, wantConfidence: "0.8",
		},
		{
			name: "a payment between the oldest invoice and the total pays invoices oldest first", payment: pay(8000, "IMPS CR"), customerID: "cust_nimbus", source: customerSourceAlias,
			want: types.MatchClassificationPartialPayment, wantRule: types.MatchRuleAlias, wantInvoices: []string{"inv_nimbus_1", "inv_nimbus_2"}, wantApply: []string{"6736", "1264"},
		},
		{
			name: "another year's invoice number is only likely", payment: pay(2500, "NEFT CR 2026-AB-5678"),
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_year"}, wantConfidence: "0.8",
		},
		{
			name: "invoice numbers of two customers leave the customer unclear, even with a learned payer", payment: pay(9065, "NEFT CR MOCK-ND-45 MOCK-ND-22"), customerID: "cust_ember", source: customerSourceAlias,
			want: types.MatchClassificationCustomerUnclear, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "invoice numbers of two customers with no other signal leave the customer unclear", payment: pay(9065, "NEFT CR MOCK-ND-45 MOCK-ND-22"),
			want: types.MatchClassificationCustomerUnclear, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "the customer a person chose wins over invoice numbers of two customers", payment: pay(9065, "NEFT CR MOCK-ND-45 MOCK-ND-22"), customerID: "cust_ember", source: customerSourcePayment,
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"}, wantLeftToPerson: true,
		},
		{
			name: "invoices matched only by their digits that add up are only likely", payment: pay(5321, "NEFT CR 20261187 20261188"),
			want: types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_digits", "inv_digits_2"}, wantConfidence: "0.8",
		},
		{
			name: "an invoice an earlier line pays in full is not offered again by amount", payment: pay(7035, "IMPS CR"), customerID: "cust_juniper", source: customerSourceName,
			claimed: map[string]string{"inv_juniper": "btxn_earlier"},
			want:    types.MatchClassificationNoMatchingInvoice, wantRule: types.MatchRuleNone, wantInvoices: []string{},
		},
		{
			name: "a learned alias and the payer name agreeing take the alias", payment: pay(7035, "IMPS CR JUNIPER ENERGY"),
			signals: []customerSignal{{source: customerSourceName, customerID: "cust_juniper"}, {source: customerSourceAlias, customerID: "cust_juniper"}},
			want:    types.MatchClassificationLikelyMatch, wantRule: types.MatchRuleAlias, wantInvoices: []string{"inv_juniper"}, wantSource: customerSourceAlias,
		},
		{
			name: "a customer a person chose that the matcher did not find gets its open invoices with nothing applied", payment: pay(1000, "X"), customerID: "cust_nimbus", source: customerSourcePayment,
			want: types.MatchClassificationPartialPayment, wantRule: types.MatchRuleAmount,
			wantInvoices: []string{"inv_nimbus_1", "inv_nimbus_2", "inv_nimbus_3"}, wantApply: []string{"0", "0", "0"}, wantLeftToPerson: true,
		},
		{
			name: "a person's customer whose earlier line already pays an invoice still lists it, with nothing applied", payment: pay(7035, "IMPS CR"), customerID: "cust_juniper", source: customerSourcePayment,
			claimed: map[string]string{"inv_juniper": "btxn_earlier"},
			want:    types.MatchClassificationNoMatchingInvoice, wantRule: types.MatchRuleNone, wantInvoices: []string{"inv_juniper"}, wantApply: []string{"0"}, wantLeftToPerson: true,
		},
		{
			name: "a person's customer the payer name also names keeps the suggested amounts", payment: pay(1000, "X"), customerID: "cust_nimbus", source: customerSourcePayment,
			signals: []customerSignal{{source: customerSourceName, customerID: "cust_nimbus"}},
			want:    types.MatchClassificationPartialPayment, wantRule: types.MatchRuleAmount, wantInvoices: []string{"inv_nimbus_1"}, wantApply: []string{"1000"},
		},
		{
			name: "a person's customer the narration's invoice number also names keeps the suggested amounts", payment: pay(9065, "NEFT CR MOCK-ND-45"), customerID: "cust_ember", source: customerSourcePayment,
			want: types.MatchClassificationExactMatch, wantRule: types.MatchRuleReference, wantInvoices: []string{"inv_ember"}, wantApply: []string{"9065"}, wantReserves: lo.ToPtr(true),
		},
	}

	c := &paymentClassifier{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.customerID != "" {
				tt.signals = append(tt.signals, customerSignal{source: tt.source, customerID: tt.customerID})
			}
			got := c.classify(classifierInput{
				line: tt.payment, signals: tt.signals, aiReferences: tt.aiReferences, open: open, paid: paid,
				duplicateOf: tt.duplicateOf, claimed: tt.claimed,
			})

			require.Equal(t, tt.want, got.classification)
			require.Equal(t, tt.wantRule, got.rule)
			if tt.wantInvoices != nil {
				require.Equal(t, tt.wantInvoices, lo.Map(got.candidates, func(c types.MatchCandidate, _ int) string { return c.InvoiceID }))
			}
			if tt.wantApply != nil {
				require.Equal(t, tt.wantApply, lo.Map(got.candidates, func(c types.MatchCandidate, _ int) string { return c.AmountToApply }))
			}
			if tt.wantCustomerID != "" {
				require.Equal(t, tt.wantCustomerID, got.customerID)
			}
			if tt.wantSource != "" {
				require.Equal(t, tt.wantSource, got.customer.source)
			}
			require.Equal(t, tt.wantLeftToPerson, got.splitLeftToPerson)
			if tt.wantReserves != nil {
				require.Equal(t, *tt.wantReserves, (&paymentMatchingService{}).reservesInvoices(got))
			}
			if tt.wantConfidence != "" {
				require.Equal(t, tt.wantConfidence, got.confidence().String())
			}
		})
	}
}
