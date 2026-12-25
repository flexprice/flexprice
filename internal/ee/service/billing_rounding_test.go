package service

import (
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

// TestLineItemRounding_FixedCharges tests that fixed charge line items are rounded
// at source before being added to the subtotal
func TestLineItemRounding_FixedCharges(t *testing.T) {
	tests := []struct {
		name            string
		amount          string // unrounded amount
		currency        string
		expectedRounded string
		description     string
	}{
		{
			name:            "USD_RoundUp",
			amount:          "10.278798",
			currency:        "usd",
			expectedRounded: "10.28",
			description:     "USD with 2 decimals rounds 10.278798 up to 10.28",
		},
		{
			name:            "USD_RoundDown",
			amount:          "10.271",
			currency:        "usd",
			expectedRounded: "10.27",
			description:     "USD with 2 decimals rounds 10.271 down to 10.27",
		},
		{
			name:            "USD_RoundHalfUp",
			amount:          "10.275",
			currency:        "usd",
			expectedRounded: "10.28",
			description:     "USD rounds half up: 10.275 -> 10.28",
		},
		{
			name:            "JPY_RoundUp",
			amount:          "1023.45",
			currency:        "jpy",
			expectedRounded: "1023",
			description:     "JPY with 0 decimals rounds 1023.45 up to 1023",
		},
		{
			name:            "JPY_RoundHalfUp",
			amount:          "1023.5",
			currency:        "jpy",
			expectedRounded: "1024",
			description:     "JPY rounds half up: 1023.5 -> 1024",
		},
		{
			name:            "EUR_Standard",
			amount:          "99.996",
			currency:        "eur",
			expectedRounded: "100.00",
			description:     "EUR rounds 99.996 to 100.00",
		},
		{
			name:            "GBP_SubCent",
			amount:          "0.004",
			currency:        "gbp",
			expectedRounded: "0.00",
			description:     "Sub-cent amount rounds to zero",
		},
		{
			name:            "GBP_RoundUpSubCent",
			amount:          "0.005",
			currency:        "gbp",
			expectedRounded: "0.01",
			description:     "0.005 rounds up to 0.01",
		},
		{
			name:            "USD_LargeAmount",
			amount:          "999999.999",
			currency:        "usd",
			expectedRounded: "1000000.00",
			description:     "Large amounts rounded correctly",
		},
		{
			name:            "USD_Zero",
			amount:          "0.00",
			currency:        "usd",
			expectedRounded: "0.00",
			description:     "Zero remains zero",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			amount := decimal.RequireFromString(tt.amount)
			expected := decimal.RequireFromString(tt.expectedRounded)

			rounded := types.RoundToCurrencyPrecision(amount, tt.currency)

			assert.True(t, rounded.Equal(expected),
				"%s: expected %s, got %s",
				tt.description, expected.String(), rounded.String())

			// Verify precision matches currency config
			precision := types.GetCurrencyPrecision(tt.currency)
			decimalPlaces := int32(len(rounded.String()) - len(rounded.Truncate(0).String()) - 1)
			if rounded.IsInteger() {
				decimalPlaces = 0
			}
			assert.LessOrEqual(t, decimalPlaces, precision,
				"Rounded value should not exceed currency precision")
		})
	}
}

// TestLineItemRounding_SubtotalEqualsSum tests that subtotal equals the sum
// of individually rounded line items (critical for "round at source" approach)
func TestLineItemRounding_SubtotalEqualsSum(t *testing.T) {
	tests := []struct {
		name             string
		lineItemAmounts  []string // unrounded amounts
		currency         string
		expectedSubtotal string
		description      string
	}{
		{
			name:             "ThreeItems_USD",
			lineItemAmounts:  []string{"10.333333", "10.333333", "10.333333"},
			currency:         "usd",
			expectedSubtotal: "30.99", // 10.33 + 10.33 + 10.33
			description:      "Stripe pattern: 3 items at $10.333333 -> $30.99 subtotal",
		},
		{
			name:             "RepeatingDecimal_USD",
			lineItemAmounts:  []string{"33.333333", "33.333333", "33.333334"},
			currency:         "usd",
			expectedSubtotal: "99.99", // 33.33 + 33.33 + 33.33 (note: 33.333334 rounds down to 33.33)
			description:      "Dividing $100 by 3: each rounds to 33.33, sum = 99.99 (expected rounding loss)",
		},
		{
			name:             "JPY_MultipleItems",
			lineItemAmounts:  []string{"100.4", "200.5", "300.6"},
			currency:         "jpy",
			expectedSubtotal: "602", // 100 + 201 + 301
			description:      "JPY rounds each item to integer, then sums",
		},
		{
			name:             "ManySmallAmounts_USD",
			lineItemAmounts:  []string{"0.011", "0.012", "0.013", "0.014", "0.015"},
			currency:         "usd",
			expectedSubtotal: "0.06", // 0.01 + 0.01 + 0.01 + 0.01 + 0.02 = 0.06
			description:      "Many sub-cent amounts accumulate correctly",
		},
		{
			name:             "SingleLargeAmount",
			lineItemAmounts:  []string{"1000000.009"},
			currency:         "usd",
			expectedSubtotal: "1000000.01",
			description:      "Single large amount rounded correctly",
		},
		{
			name:             "HundredSmallItems",
			lineItemAmounts:  generateRepeatingAmounts("0.011", 100),
			currency:         "usd",
			expectedSubtotal: "1.00", // 100 * 0.01
			description:      "Stress test: 100 items of $0.011 each -> $1.00",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expectedSubtotal := decimal.RequireFromString(tt.expectedSubtotal)

			// Simulate what happens in CalculateFixedCharges/CalculateUsageCharges
			subtotal := decimal.Zero
			for _, amountStr := range tt.lineItemAmounts {
				amount := decimal.RequireFromString(amountStr)
				// Round at source (this is what we do now)
				roundedAmount := types.RoundToCurrencyPrecision(amount, tt.currency)
				subtotal = subtotal.Add(roundedAmount)
			}

			assert.True(t, subtotal.Equal(expectedSubtotal),
				"%s: expected subtotal %s, got %s",
				tt.description, expectedSubtotal.String(), subtotal.String())
		})
	}
}

// TestLineItemRounding_UsageCharges tests usage charge rounding
func TestLineItemRounding_UsageCharges(t *testing.T) {
	tests := []struct {
		name            string
		quantity        string
		unitPrice       string
		currency        string
		expectedRounded string
		description     string
	}{
		{
			name:            "Usage_SimpleMultiplication",
			quantity:        "150",
			unitPrice:       "0.10",
			currency:        "usd",
			expectedRounded: "15.00",
			description:     "150 units * $0.10 = $15.00",
		},
		{
			name:            "Usage_FractionalUnits",
			quantity:        "123.456",
			unitPrice:       "0.50",
			currency:        "usd",
			expectedRounded: "61.73", // 123.456 * 0.50 = 61.728 -> 61.73
			description:     "Fractional units rounded after multiplication",
		},
		{
			name:            "Usage_HighPrecision",
			quantity:        "1000",
			unitPrice:       "0.003333",
			currency:        "usd",
			expectedRounded: "3.33", // 1000 * 0.003333 = 3.333 -> 3.33
			description:     "High-precision unit price rounded after calculation",
		},
		{
			name:            "Usage_JPY",
			quantity:        "50",
			unitPrice:       "10.5",
			currency:        "jpy",
			expectedRounded: "525", // 50 * 10.5 = 525 (already integer)
			description:     "JPY usage charge rounds to integer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quantity := decimal.RequireFromString(tt.quantity)
			unitPrice := decimal.RequireFromString(tt.unitPrice)
			expected := decimal.RequireFromString(tt.expectedRounded)

			// Calculate unrounded amount
			amount := quantity.Mul(unitPrice)

			// Round at source (what we do now)
			roundedAmount := types.RoundToCurrencyPrecision(amount, tt.currency)

			assert.True(t, roundedAmount.Equal(expected),
				"%s: expected %s, got %s",
				tt.description, expected.String(), roundedAmount.String())
		})
	}
}

// TestLineItemRounding_CommitmentTrueUp tests commitment true-up rounding
func TestLineItemRounding_CommitmentTrueUp(t *testing.T) {
	tests := []struct {
		name             string
		commitmentAmount string
		usedAmount       string
		currency         string
		expectedTrueUp   string
		description      string
	}{
		{
			name:             "TrueUp_ExactDifference",
			commitmentAmount: "1000.00",
			usedAmount:       "750.00",
			currency:         "usd",
			expectedTrueUp:   "250.00",
			description:      "Commitment $1000, used $750, true-up $250",
		},
		{
			name:             "TrueUp_WithRounding",
			commitmentAmount: "1000.00",
			usedAmount:       "749.996",
			currency:         "usd",
			expectedTrueUp:   "250.00", // 1000 - 750.00 = 250.00
			description:      "Used amount rounds to 750.00, true-up is 250.00",
		},
		{
			name:             "TrueUp_JPY",
			commitmentAmount: "10000",
			usedAmount:       "8500.5",
			currency:         "jpy",
			expectedTrueUp:   "1499", // 10000 - 8501 = 1499
			description:      "JPY commitment true-up rounds to integer",
		},
		{
			name:             "TrueUp_SubCent",
			commitmentAmount: "10.00",
			usedAmount:       "9.997",
			currency:         "usd",
			expectedTrueUp:   "0.00", // 10.00 - 10.00 = 0.00
			description:      "Sub-cent true-up rounds to zero",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commitment := decimal.RequireFromString(tt.commitmentAmount)
			used := decimal.RequireFromString(tt.usedAmount)
			expected := decimal.RequireFromString(tt.expectedTrueUp)

			// Round used amount first (as it would be from usage charges)
			roundedUsed := types.RoundToCurrencyPrecision(used, tt.currency)

			// Calculate remaining commitment
			remaining := commitment.Sub(roundedUsed)

			// Round true-up amount (as done in billing.go line 1286)
			roundedTrueUp := types.RoundToCurrencyPrecision(remaining, tt.currency)

			assert.True(t, roundedTrueUp.Equal(expected),
				"%s: expected %s, got %s",
				tt.description, expected.String(), roundedTrueUp.String())
		})
	}
}

// TestLineItemRounding_EdgeCases tests edge cases for line item rounding
func TestLineItemRounding_EdgeCases(t *testing.T) {
	tests := []struct {
		name        string
		amount      string
		currency    string
		expected    string
		description string
	}{
		{
			name:        "Exactly_Half_Cent",
			amount:      "10.125",
			currency:    "usd",
			expected:    "10.13",
			description: "Standard rounding: 0.125 rounds up to 0.13 (round half up)",
		},
		{
			name:        "Negative_Amount",
			amount:      "-10.50",
			currency:    "usd",
			expected:    "-10.50",
			description: "Negative amounts round correctly (for credit scenarios)",
		},
		{
			name:        "VerySmall_Positive",
			amount:      "0.0001",
			currency:    "usd",
			expected:    "0.00",
			description: "Very small positive amount rounds to zero",
		},
		{
			name:        "VeryLarge_Amount",
			amount:      "99999999.999",
			currency:    "usd",
			expected:    "100000000.00",
			description: "Very large amounts don't overflow and round correctly",
		},
		{
			name:        "Zero_Amount",
			amount:      "0",
			currency:    "usd",
			expected:    "0.00",
			description: "Zero amount remains zero",
		},
		{
			name:        "JPY_SubInteger",
			amount:      "0.9",
			currency:    "jpy",
			expected:    "1",
			description: "JPY sub-integer rounds to 1",
		},
		{
			name:        "JPY_Exactly_Half",
			amount:      "100.5",
			currency:    "jpy",
			expected:    "101",
			description: "JPY half value rounds up",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			amount := decimal.RequireFromString(tt.amount)
			expected := decimal.RequireFromString(tt.expected)

			rounded := types.RoundToCurrencyPrecision(amount, tt.currency)

			assert.True(t, rounded.Equal(expected),
				"%s: expected %s, got %s",
				tt.description, expected.String(), rounded.String())
		})
	}
}

// TestLineItemRounding_NoAccumulationErrors tests that summing many rounded
// line items doesn't cause accumulation errors
func TestLineItemRounding_NoAccumulationErrors(t *testing.T) {
	t.Run("Thousand_Small_Items", func(t *testing.T) {
		// 1000 items at $0.01 each should equal exactly $10.00
		subtotal := decimal.Zero
		itemAmount := types.RoundToCurrencyPrecision(decimal.NewFromFloat(0.01), "usd")

		for i := 0; i < 1000; i++ {
			subtotal = subtotal.Add(itemAmount)
		}

		expected := decimal.NewFromFloat(10.00)
		assert.True(t, subtotal.Equal(expected),
			"1000 items at $0.01 should equal $10.00, got %s", subtotal.String())
	})

	t.Run("Hundred_Thirds", func(t *testing.T) {
		// 100 items at $0.333333 each
		// Each rounds to $0.33, sum should be $33.00
		subtotal := decimal.Zero
		itemAmount := types.RoundToCurrencyPrecision(
			decimal.NewFromFloat(0.333333), "usd")

		for i := 0; i < 100; i++ {
			subtotal = subtotal.Add(itemAmount)
		}

		expected := decimal.NewFromFloat(33.00)
		assert.True(t, subtotal.Equal(expected),
			"100 items at rounded $0.33 should equal $33.00, got %s", subtotal.String())
	})

	t.Run("JPY_Large_Quantity", func(t *testing.T) {
		// 10000 items at ¥1.5 each
		// Each rounds to ¥2, sum should be ¥20000
		subtotal := decimal.Zero
		itemAmount := types.RoundToCurrencyPrecision(
			decimal.NewFromFloat(1.5), "jpy")

		for i := 0; i < 10000; i++ {
			subtotal = subtotal.Add(itemAmount)
		}

		expected := decimal.NewFromInt(20000)
		assert.True(t, subtotal.Equal(expected),
			"10000 items at ¥2 should equal ¥20000, got %s", subtotal.String())
	})
}

// Helper function to generate repeating amounts for stress tests
func generateRepeatingAmounts(amount string, count int) []string {
	amounts := make([]string, count)
	for i := 0; i < count; i++ {
		amounts[i] = amount
	}
	return amounts
}

// TestLineItemRounding_RealWorldScenario tests a complete realistic scenario
func TestLineItemRounding_RealWorldScenario(t *testing.T) {

	// Simulate a subscription with multiple line items
	// This tests the actual flow through CalculateFixedCharges/CalculateUsageCharges

	t.Run("Mixed_Line_Items", func(t *testing.T) {
		// Scenario:
		// - 3 fixed charges: $10.333, $20.666, $30.999
		// - 2 usage charges: 150 * $0.101 = $15.15, 75 * $0.333 = $24.975
		// Expected subtotal after rounding each:
		// Fixed: $10.33 + $20.67 + $31.00 = $62.00
		// Usage: $15.15 + $24.98 = $40.13
		// Total: $102.13

		fixedAmounts := []string{"10.333", "20.666", "30.999"}
		usageCalculations := []struct {
			quantity  string
			unitPrice string
		}{
			{"150", "0.101"}, // 15.15
			{"75", "0.333"},  // 24.975 -> 24.98
		}

		subtotal := decimal.Zero

		// Add fixed charges (rounded at source)
		for _, amountStr := range fixedAmounts {
			amount := decimal.RequireFromString(amountStr)
			rounded := types.RoundToCurrencyPrecision(amount, "usd")
			subtotal = subtotal.Add(rounded)
		}

		// Add usage charges (calculated then rounded at source)
		for _, calc := range usageCalculations {
			qty := decimal.RequireFromString(calc.quantity)
			price := decimal.RequireFromString(calc.unitPrice)
			amount := qty.Mul(price)
			rounded := types.RoundToCurrencyPrecision(amount, "usd")
			subtotal = subtotal.Add(rounded)
		}

		expected := decimal.RequireFromString("102.13")
		assert.True(t, subtotal.Equal(expected),
			"Real-world scenario: expected $102.13, got %s", subtotal.String())
	})
}

// roundOffSubscription subscribes the customer from January to a plan with the prices. A price sets what differs from
// a flat monthly arrear charge in usd.
func (s *CommitmentE2ESuite) roundOffSubscription(id string, req dto.CreateSubscriptionRequest, prices ...*price.Price) *dto.SubscriptionResponse {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{ID: "plan_" + id, Name: id, BaseModel: types.GetDefaultBaseModel(ctx)}))
	for i, p := range prices {
		p.ID = fmt.Sprintf("price_%s_%d", id, i)
		p.DisplayName = p.ID
		p.EntityType, p.EntityID = types.PRICE_ENTITY_TYPE_PLAN, "plan_"+id
		p.Type = types.PRICE_TYPE_FIXED
		if p.MeterID != "" {
			p.Type = types.PRICE_TYPE_USAGE
		}
		p.Currency = lo.CoalesceOrEmpty(p.Currency, "usd")
		p.BillingModel = lo.CoalesceOrEmpty(p.BillingModel, types.BILLING_MODEL_FLAT_FEE)
		p.BillingPeriod = lo.CoalesceOrEmpty(p.BillingPeriod, types.BILLING_PERIOD_MONTHLY)
		p.BillingPeriodCount = 1
		p.BillingCadence = types.BILLING_CADENCE_RECURRING
		p.InvoiceCadence = lo.CoalesceOrEmpty(p.InvoiceCadence, types.InvoiceCadenceArrear)
		p.BaseModel = types.GetDefaultBaseModel(ctx)
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
	}

	req.CustomerID, req.PlanID, req.StartDate = s.customer.ID, "plan_"+id, lo.ToPtr(s.jan)
	req.Currency = lo.CoalesceOrEmpty(req.Currency, "usd")
	req.BillingPeriod = lo.CoalesceOrEmpty(req.BillingPeriod, types.BILLING_PERIOD_MONTHLY)
	req.IncludePriceIDs = lo.ToPtr(lo.Map(prices, func(p *price.Price, _ int) string { return p.ID }))
	req.BillingPeriodCount, req.BillingCycle = 1, types.BillingCycleAnniversary
	sub, err := s.subscriptions.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	return sub
}

// computePeriod drafts and computes the invoice for [from, to), and returns its lines by service period.
func (s *CommitmentE2ESuite) computePeriod(subscriptionID string, from, to time.Time) (*invoice.Invoice, []*invoice.InvoiceLineItem) {
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	draft, err := invoices.CreateDraftInvoiceForSubscription(s.GetContext(), dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: subscriptionID, PeriodStart: from, PeriodEnd: to, ReferencePoint: types.ReferencePointPeriodEnd,
	})
	s.Require().NoError(err)
	inv, _, err := invoices.ComputeInvoice(s.GetContext(), draft.ID, nil)
	s.Require().NoError(err)
	return inv, s.linesOf(inv.ID)
}

func (s *CommitmentE2ESuite) linesOf(invoiceID string) []*invoice.InvoiceLineItem {
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(s.GetContext(), invoiceID)
	s.Require().NoError(err)
	sort.Slice(lines, func(i, j int) bool {
		if !lines[i].PeriodStart.Equal(*lines[j].PeriodStart) {
			return lines[i].PeriodStart.Before(*lines[j].PeriodStart)
		}
		return lo.FromPtr(lines[i].DisplayName) < lo.FromPtr(lines[j].DisplayName)
	})
	return lines
}

func amountsOf(lines []*invoice.InvoiceLineItem, places int32) string {
	return strings.Join(lo.Map(lines, func(line *invoice.InvoiceLineItem, _ int) string { return line.Amount.StringFixed(places) }), " ")
}

func (s *CommitmentE2ESuite) TestRoundOff_Billing() {
	monthly, quarterly, daily := types.BILLING_PERIOD_MONTHLY, types.BILLING_PERIOD_QUARTER, types.BILLING_PERIOD_DAILY
	third := dec("1").DivRound(dec("3"), 15)
	tests := []struct {
		name     string
		currency string
		period   types.BillingPeriod
		prices   []*price.Price
		usage    string // recorded on the meter each period
		invoices int
		exact    string // what every invoice is worth before rounding
		billed   string // amounts of the first invoices, one group per invoice
		total    string // billed over all invoices
	}{
		{name: "100,000 a year", period: monthly, prices: []*price.Price{{Amount: dec("100000").DivRound(dec("12"), 15)}}, invoices: 12,
			exact: "8333.333333333333333", billed: "8333.33|8333.33|8333.34|8333.33|8333.33|8333.34", total: "100000"},
		{name: "200 over three invoices", period: monthly, prices: []*price.Price{{Amount: dec("200").DivRound(dec("3"), 15)}}, invoices: 3,
			exact: "66.666666666666667", billed: "66.67|66.67|66.66", total: "200"},
		{name: "yen has no decimals", currency: "jpy", period: monthly, prices: []*price.Price{{Amount: dec("100000").DivRound(dec("12"), 15)}}, invoices: 12,
			exact: "8333.333333333333333", billed: "8333|8333|8334", total: "100000"},
		{name: "dinar has three decimals", currency: "kwd", period: monthly, prices: []*price.Price{{Amount: dec("100").DivRound(dec("3"), 15)}}, invoices: 3,
			exact: "33.333333333333333", billed: "33.333|33.333|33.334", total: "100"},
		{name: "730 daily invoices", period: daily, prices: []*price.Price{{Amount: dec("100000").DivRound(dec("730"), 15), BillingPeriod: daily}}, invoices: 730,
			exact: "136.986301369863014", billed: "136.99|136.99|136.98", total: "100000"},
		{name: "quarterly charge on a monthly subscription", period: monthly, prices: []*price.Price{{Amount: dec("100").DivRound(dec("3"), 15), BillingPeriod: quarterly}}, invoices: 9,
			exact: "", billed: "||33.33|||33.33|||33.34", total: "100"},
		{name: "three months on a quarterly invoice", period: quarterly, prices: []*price.Price{{Amount: dec("100000").DivRound(dec("12"), 15)}}, invoices: 4,
			exact: "24999.999999999999999", billed: "8333.33 8333.33 8333.34|8333.33 8333.33 8333.34", total: "100000"},
		{name: "two products on one invoice", period: monthly, prices: []*price.Price{{Amount: dec("100000").DivRound(dec("12"), 15)}, {Amount: dec("200").DivRound(dec("3"), 15)}}, invoices: 3,
			exact: "8400", billed: "8333.33 66.67|8333.33 66.67|8333.34 66.66", total: "25200"},
		{name: "usage beside it stays as it is", period: monthly, prices: []*price.Price{{Amount: dec("100000").DivRound(dec("12"), 15)}, {Amount: third, MeterID: "meter_e2e_tokens"}}, usage: "100", invoices: 3,
			exact: "8366.663333333333333", billed: "8333.33 33.33|8333.33 33.33|8333.34 33.33", total: "25099.99"},
		{name: "a charge under a cent", period: monthly, prices: []*price.Price{{Amount: dec("0.004")}}, invoices: 3,
			exact: "0.004", billed: "0.00|0.00|0.01", total: "0.01"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			for _, p := range tt.prices {
				p.Currency = lo.CoalesceOrEmpty(tt.currency, "usd")
			}
			sub := s.roundOffSubscription("roundoff", dto.CreateSubscriptionRequest{Currency: tt.currency, BillingPeriod: tt.period}, tt.prices...)

			places := types.GetCurrencyPrecision(tt.prices[0].Currency)
			var billed []string
			total, from := decimal.Zero, s.jan
			for range tt.invoices {
				to, err := types.NextBillingDate(&types.NextBillingDateParams{CurrentPeriodStart: from, BillingAnchor: s.jan, Unit: 1, Period: tt.period, Timezone: "UTC"})
				s.Require().NoError(err)
				if tt.usage != "" {
					s.record(s.tokens, from.Add(time.Hour), tt.usage)
				}

				inv, lines := s.computePeriod(sub.ID, from, to)
				billed = append(billed, amountsOf(lines, places))
				total = total.Add(inv.Subtotal)
				exact, sum := decimal.Zero, decimal.Zero
				for _, line := range lines {
					sum = sum.Add(line.Amount)
					exact = exact.Add(line.Amount).Add(line.RoundingDifference)
				}
				s.True(sum.Equal(inv.Subtotal), "lines %s, subtotal %s", sum, inv.Subtotal)
				if tt.exact != "" {
					s.True(exact.Sub(dec(tt.exact)).Abs().LessThan(dec("0.0000000001")), "billed + stored is %s, want %s", exact, tt.exact)
				}
				from = to
			}

			s.Equal(tt.billed, strings.Join(billed[:len(strings.Split(tt.billed, "|"))], "|"))
			s.True(total.Equal(dec(tt.total)), "billed %s in total, want %s", total, tt.total)
		})
	}
}

// roundOffSteps bills months of a 100,000-a-year charge. "4=8333.34" computes month 4 and checks its line, "v3" voids
// month 3, "r3=8333.33" issues it again and "c4=8333.34" recalculates its draft.
func (s *CommitmentE2ESuite) roundOffSteps(subscriptionID string, steps string) map[int]*invoice.Invoice {
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	byMonth := make(map[int]*invoice.Invoice)
	for _, step := range strings.Fields(steps) {
		action, want, _ := strings.Cut(step, "=")
		month, err := strconv.Atoi(strings.TrimLeft(action, "vrc"))
		s.Require().NoError(err)
		switch action[0] {
		case 'v':
			_, err = invoices.VoidInvoice(s.GetContext(), byMonth[month].ID, dto.InvoiceVoidRequest{})
			s.Require().NoError(err)
			delete(byMonth, month)
			continue
		case 'c':
			before := s.linesOf(byMonth[month].ID)
			_, err = invoices.RecalculateInvoiceV2(s.GetContext(), byMonth[month].ID, false)
			s.Require().NoError(err)
			s.Equal(before[0].ID, s.linesOf(byMonth[month].ID)[0].ID, "%s updates the line in place", step)
		default:
			byMonth[month], _ = s.computePeriod(subscriptionID, s.jan.AddDate(0, month-1, 0), s.jan.AddDate(0, month, 0))
		}

		inv, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), byMonth[month].ID)
		s.Require().NoError(err)
		lines := s.linesOf(inv.ID)
		s.Require().Len(lines, 1)
		if want != "" {
			s.Equal(want, lines[0].Amount.StringFixed(2), "%s in %q", step, steps)
		}
		s.True(inv.Total.Equal(lines[0].Amount), "%s: total %s, line %s", step, inv.Total, lines[0].Amount)
	}
	return byMonth
}

func (s *CommitmentE2ESuite) TestRoundOff_Reversing() {
	tests := []struct{ name, steps, total string }{
		{"void the one with the cent", "v3 4=8333.34", "25000.00"},
		{"void the one with the cent and reissue it later", "v3 4=8333.34 r3=8333.33", "33333.33"},
		{"void the one with the cent and reissue it at once", "v3 r3=8333.34", "25000.00"},
		{"void one already collected", "v1 4=8333.33", "25000.00"},
		{"void one already collected and reissue it later", "v1 4=8333.33 r1=8333.33", "33333.33"},
		{"void one already collected and reissue it at once", "v1 r1=8333.33", "25000.00"},
		{"void two", "v1 v3 4=8333.33 5=8333.34", "25000.00"},
		{"void two and reissue them in order", "v1 v3 r1=8333.33 r3=8333.34", "25000.00"},
		{"void two and reissue them in reverse", "v1 v3 r3=8333.33 r1=8333.34", "25000.00"},
		{"void and reissue, then bill the year", "v3 4=8333.34 r3=8333.33 5 6 7 8 9 10 11 12", "100000.00"},
		{"recalculated drafts keep their amounts", "c3=8333.34 c3=8333.34 c1=8333.33 c2=8333.33 c3=8333.34", "25000.00"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			sub := s.roundOffSubscription("reversing", dto.CreateSubscriptionRequest{}, &price.Price{Amount: dec("100000").DivRound(dec("12"), 15)})
			s.requireStanding(s.roundOffSteps(sub.ID, "1=8333.33 2=8333.33 3=8333.34 "+tt.steps), tt.total)
		})
	}
}

// requireStanding checks what the subscription's invoices that are not voided add up to.
func (s *CommitmentE2ESuite) requireStanding(byMonth map[int]*invoice.Invoice, want string) {
	total := decimal.Zero
	for _, inv := range byMonth {
		for _, line := range s.linesOf(inv.ID) {
			total = total.Add(line.Amount)
		}
	}
	s.Equal(want, total.StringFixed(2))
}

// Any order of voids, reissues and recalculations leaves the invoices that stand within a cent of exact, as soon as
// one more is computed.
func (s *CommitmentE2ESuite) TestRoundOff_RandomReversing() {
	amounts := []decimal.Decimal{dec("100000").DivRound(dec("12"), 15), dec("200").DivRound(dec("3"), 15), dec("1.005"), dec("17.2349")}
	for seed := range int64(60) {
		s.SetupTest()
		random := rand.New(rand.NewSource(seed))
		exact := amounts[random.Intn(len(amounts))]
		sub := s.roundOffSubscription("random", dto.CreateSubscriptionRequest{}, &price.Price{Amount: exact})

		steps, next := []string{"1"}, 2
		standing, voided := []int{1}, []int{}
		for range 30 {
			switch pick := random.Intn(5); {
			case pick == 0 && len(standing) > 1:
				i := random.Intn(len(standing))
				steps, voided = append(steps, fmt.Sprintf("v%d", standing[i])), append(voided, standing[i])
				standing = append(standing[:i:i], standing[i+1:]...)
			case pick == 1 && len(voided) > 0:
				i := random.Intn(len(voided))
				steps, standing = append(steps, fmt.Sprintf("r%d", voided[i])), append(standing, voided[i])
				voided = append(voided[:i:i], voided[i+1:]...)
			case pick == 2:
				steps = append(steps, fmt.Sprintf("c%d", standing[random.Intn(len(standing))]))
			default:
				steps, standing, next = append(steps, strconv.Itoa(next)), append(standing, next), next+1
			}
		}
		steps = append(steps, strconv.Itoa(next))

		billed, count := decimal.Zero, 0
		for _, inv := range s.roundOffSteps(sub.ID, strings.Join(steps, " ")) {
			for _, line := range s.linesOf(inv.ID) {
				billed, count = billed.Add(line.Amount), count+1
				s.False(line.Amount.IsNegative())
			}
		}
		gap := billed.Sub(exact.Mul(decimal.NewFromInt(int64(count)))).Abs()
		s.Require().True(gap.LessThan(dec("0.01")), "seed %d: %s off after %v", seed, gap, steps)
	}
}

// The opening invoice bills the first month in advance, and each month end bills the next.
func (s *CommitmentE2ESuite) TestRoundOff_InAdvance() {
	sub := s.roundOffSubscription("advance", dto.CreateSubscriptionRequest{},
		&price.Price{Amount: dec("100000").DivRound(dec("12"), 15), InvoiceCadence: types.InvoiceCadenceAdvance})

	billed := []string{amountsOf(s.linesOf(s.openingInvoice(sub.ID).ID), 2)}
	for month := range 11 {
		_, lines := s.computePeriod(sub.ID, s.jan.AddDate(0, month, 0), s.jan.AddDate(0, month+1, 0))
		billed = append(billed, amountsOf(lines, 2))
	}
	s.Equal(strings.Repeat("8333.33 8333.33 8333.34 ", 4), strings.Join(billed, " ")+" ")
}

// A credit on the opening invoice lowers what it bills, not what rounding lost on it.
func (s *CommitmentE2ESuite) TestRoundOff_CreditOnTheOpeningInvoice() {
	sub := s.roundOffSubscription("credited", dto.CreateSubscriptionRequest{OpeningInvoiceAdjustmentAmount: lo.ToPtr(dec("100"))},
		&price.Price{Amount: dec("100000").DivRound(dec("12"), 15), InvoiceCadence: types.InvoiceCadenceAdvance})

	opening := s.invoicesWithReason(sub.ID, types.InvoiceBillingReasonSubscriptionUpdate)
	s.Require().Len(opening, 1)
	billed := []string{amountsOf(s.linesOf(opening[0].ID), 2)}
	for month := range 2 {
		_, lines := s.computePeriod(sub.ID, s.jan.AddDate(0, month, 0), s.jan.AddDate(0, month+1, 0))
		billed = append(billed, amountsOf(lines, 2))
	}
	s.Equal("8233.33 8333.33 8333.34", strings.Join(billed, " "))
}

// A year's draft with monthly lines has collected its cents in December. Cut to six months, it drops that line and
// must collect its own two cents again.
func (s *CommitmentE2ESuite) TestRoundOff_ShortenedDraft() {
	invoices := func() InvoiceService { return NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite)) }
	recompute := map[string]func(id string) error{
		"compute": func(id string) error {
			_, _, err := invoices().ComputeInvoice(s.GetContext(), id, nil)
			return err
		},
		"recalculate": func(id string) error {
			_, err := invoices().RecalculateInvoiceV2(s.GetContext(), id, false)
			return err
		},
	}
	for name, run := range recompute {
		s.Run(name, func() {
			s.SetupTest()
			sub := s.roundOffSubscription("shortened", dto.CreateSubscriptionRequest{BillingPeriod: types.BILLING_PERIOD_ANNUAL},
				&price.Price{Amount: dec("100000").DivRound(dec("12"), 15)})
			draft, lines := s.computePeriod(sub.ID, s.jan, s.jan.AddDate(1, 0, 0))
			s.Len(lines, 12)
			s.Equal("100000.00", draft.Total.StringFixed(2))

			july := s.jan.AddDate(0, 6, 0)
			s.Require().NoError(s.GetStores().InvoiceRepo.UpdateDraftInvoicePeriod(s.GetContext(), draft.ID, july, july,
				string(types.InvoiceBillingReasonSubscriptionCycle), "shortened"))
			for range 2 {
				s.Require().NoError(run(draft.ID))
				shortened, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), draft.ID)
				s.Require().NoError(err)
				s.Equal("50000.00", shortened.Total.StringFixed(2))
			}
		})
	}
}

// A preview shows what the invoice bills and its round-off, whether or not the period already has a draft.
func (s *CommitmentE2ESuite) TestRoundOff_PreviewMatchesTheInvoice() {
	sub := s.roundOffSubscription("preview", dto.CreateSubscriptionRequest{}, &price.Price{Amount: dec("100000").DivRound(dec("12"), 15)})
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	requireLine := func(inv *dto.InvoiceResponse, amount, roundOff string) {
		s.Require().Len(inv.LineItems, 1)
		s.Equal(amount, inv.LineItems[0].Amount.StringFixed(2))
		s.Equal(roundOff, lo.FromPtr(inv.LineItems[0].RoundOff).String())
	}
	requirePreviews := func(month int, want, roundOff string) {
		req := dto.GetPreviewInvoiceRequest{SubscriptionID: sub.ID, PeriodStart: lo.ToPtr(s.jan.AddDate(0, month-1, 0)), PeriodEnd: lo.ToPtr(s.jan.AddDate(0, month, 0))}
		preview, err := invoices.GetPreviewInvoice(s.GetContext(), req)
		s.Require().NoError(err)
		s.Equal(want, preview.Total.StringFixed(2))
		requireLine(preview, want, roundOff)

		internal, err := invoices.GetInternalPreviewInvoice(s.GetContext(), req)
		s.Require().NoError(err)
		s.Equal(want, internal.Total.StringFixed(2))
		requireLine(internal, want, roundOff)
	}

	for month, want := range []struct{ amount, roundOff string }{{"8333.33", "0"}, {"8333.33", "0"}, {"8333.34", "0.01"}} {
		requirePreviews(month+1, want.amount, want.roundOff)
		id := s.roundOffSteps(sub.ID, fmt.Sprintf("%d=%s", month+1, want.amount))[month+1].ID
		requirePreviews(month+1, want.amount, want.roundOff)

		stored, err := invoices.GetInvoice(s.GetContext(), id)
		s.Require().NoError(err)
		requireLine(stored, want.amount, want.roundOff)
	}
}

// Pricing a window's usage prepares a preview with the fixed charge in it.
func (s *CommitmentE2ESuite) TestRoundOff_LeavesUsageNetAlone() {
	sub := s.roundOffSubscription("usage_net", dto.CreateSubscriptionRequest{},
		&price.Price{Amount: dec("100000").DivRound(dec("12"), 15)}, &price.Price{Amount: dec("1").DivRound(dec("3"), 15), MeterID: s.tokens.ID})
	s.roundOffSteps(sub.ID, "1 2")
	march := s.jan.AddDate(0, 2, 0)
	s.record(s.tokens, march.Add(time.Hour), "10")

	stored, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), sub.ID)
	s.Require().NoError(err)
	net, err := s.billing.UsageNetForWindow(s.GetContext(), stored, march, march.AddDate(0, 1, 0))
	s.Require().NoError(err)
	s.Equal("3.33", net.String())
}

// A fixed charge collects its cent beside commitment lines, which stay as they are.
func (s *CommitmentE2ESuite) TestRoundOff_BesideACommitment() {
	sub := s.roundOffSubscription("commitment", dto.CreateSubscriptionRequest{},
		&price.Price{Amount: dec("100000").DivRound(dec("12"), 15)},
		&price.Price{Amount: dec("1").DivRound(dec("3"), 15), MeterID: s.tokens.ID})
	s.commit(sub.ID, floorRequest("Floor", "price_commitment_1", "5", s.jan, s.jan.AddDate(0, 3, 0)))

	want := [][]string{
		{"FIXED 8333.33", "utilized 3.33", "true_up 1.67"},
		{"FIXED 8333.33", "utilized 5.00", "overage 1.67"},
		{"FIXED 8333.34", "utilized 3.33", "true_up 1.67"},
	}
	for month, usage := range []string{"10", "20", "10"} {
		start := s.jan.AddDate(0, month, 0)
		s.record(s.tokens, start.Add(time.Hour), usage)
		_, lines := s.computePeriod(sub.ID, start, start.AddDate(0, 1, 0))
		var got []string
		for _, line := range lines {
			kind := line.Metadata[types.MetadataKeyCommitmentLineKind]
			got = append(got, lo.CoalesceOrEmpty(kind, lo.FromPtr(line.PriceType))+" "+line.Amount.StringFixed(2))
			s.True(kind == "" || line.RoundingDifference.IsZero(), "%s stores %s", kind, line.RoundingDifference)
		}
		s.ElementsMatch(want[month], got)
	}
}

func (s *CommitmentE2ESuite) TestRoundOff_BesideAnOldStyleCommitment() {
	sub := s.roundOffSubscription("legacy", dto.CreateSubscriptionRequest{CommitmentAmount: lo.ToPtr(dec("1")), OverageFactor: lo.ToPtr(dec("1.5"))},
		&price.Price{Amount: dec("100000").DivRound(dec("12"), 15)})
	for month, want := range []string{"8333.33", "8333.33", "8333.34"} {
		_, lines := s.computePeriod(sub.ID, s.jan.AddDate(0, month, 0), s.jan.AddDate(0, month+1, 0))
		fixed := lo.Filter(lines, func(line *invoice.InvoiceLineItem, _ int) bool { return line.PriceID != nil })
		s.Equal(want, amountsOf(fixed, 2))
	}
}

// A hand-edited amount stays as typed, and what was owed before it is billed on the next invoice.
func (s *CommitmentE2ESuite) TestRoundOff_DraftEdit() {
	sub := s.roundOffSubscription("edit", dto.CreateSubscriptionRequest{}, &price.Price{Amount: dec("100000").DivRound(dec("12"), 15)})
	third := s.roundOffSteps(sub.ID, "1 2 3=8333.34")[3]

	collected := s.linesOf(third.ID)[0]
	for _, edit := range []struct{ amount, stored string }{{"8333.34", collected.RoundingDifference.String()}, {"8000", "0"}} {
		_, err := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite)).UpdateLineItem(s.GetContext(), third.ID, collected.ID,
			dto.UpdateLineItemRequest{Amount: lo.ToPtr(dec(edit.amount))})
		s.Require().NoError(err)
		edited := lo.Filter(s.linesOf(third.ID), func(line *invoice.InvoiceLineItem, _ int) bool { return line.Status == types.StatusPublished })
		s.Require().Len(edited, 1)
		s.True(dec(edit.amount).Equal(edited[0].Amount))
		s.Equal(edit.stored, edited[0].RoundingDifference.String())
		collected = edited[0]
	}
	s.roundOffSteps(sub.ID, "4=8333.34")
}

func (s *CommitmentE2ESuite) TestCollectRoundOff() {
	period := func(month int) (*time.Time, *time.Time) {
		return lo.ToPtr(s.jan.AddDate(0, month-1, 0)), lo.ToPtr(s.jan.AddDate(0, month, 0))
	}
	type line = dto.CreateInvoiceLineItemRequest
	tests := []struct {
		name     string
		currency string
		owed     string // stored on an earlier invoice of the charge
		lines    []line
		want     string
		total    string
		stored   string // on the last line
	}{
		{name: "a cent owed goes on the last period", owed: "0.01", lines: []line{{Amount: dec("5")}, {Amount: dec("5")}},
			want: "5.00 5.01", total: "10.01", stored: "-0.01"},
		{name: "less than a cent waits", owed: "0.009999", lines: []line{{Amount: dec("5")}}, want: "5.00", total: "5", stored: "0"},
		{name: "a hair under a cent is a cent", owed: "0.009999999999", lines: []line{{Amount: dec("5")}}, want: "5.01", total: "5.01", stored: "-0.01"},
		{name: "several cents at once, the rest stays", owed: "0.0372", lines: []line{{Amount: dec("5")}}, want: "5.03", total: "5.03", stored: "-0.03"},
		{name: "a cent too much is taken off", owed: "-0.012", lines: []line{{Amount: dec("5")}}, want: "4.99", total: "4.99", stored: "0.01"},
		{name: "down to zero", owed: "-0.01", lines: []line{{Amount: dec("0.01")}}, want: "0.00", total: "0", stored: "0.01"},
		{name: "never below zero", owed: "-0.02", lines: []line{{Amount: dec("0.01")}}, want: "0.01", total: "0.01", stored: "0"},
		{name: "a credit invoice waits", owed: "0.02", lines: []line{{Amount: dec("5")}, {Amount: dec("-9")}}, want: "5.00 -9.00", total: "0", stored: "0"},
		{name: "yen", currency: "jpy", owed: "1.4", lines: []line{{Amount: dec("5")}}, want: "6.00", total: "6", stored: "-1"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			currency := lo.CoalesceOrEmpty(tt.currency, "usd")
			start, end := period(1)
			s.Require().NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
				ID: "earlier", InvoiceID: "inv_earlier", CustomerID: s.customer.ID, SubscriptionID: lo.ToPtr("sub"), SubscriptionLineItemID: lo.ToPtr("charge"), Currency: currency,
				PeriodStart: start, PeriodEnd: end, RoundingDifference: dec(tt.owed), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
			}))

			req := &dto.CreateInvoiceRequest{SubscriptionID: lo.ToPtr("sub"), Currency: currency, LineItems: tt.lines}
			for i := range req.LineItems {
				req.LineItems[i].PriceType, req.LineItems[i].SubscriptionLineItemID = lo.ToPtr(string(types.PRICE_TYPE_FIXED)), lo.ToPtr("charge")
				req.LineItems[i].PeriodStart, req.LineItems[i].PeriodEnd = period(i + 2)
				req.Total = req.Total.Add(req.LineItems[i].Amount)
			}
			req.Total = decimal.Max(req.Total, decimal.Zero)
			req.Subtotal, req.AmountDue = req.Total, req.Total

			s.Require().NoError(s.billing.CollectRoundOff(ctx, req, ""))

			got := lo.Map(req.LineItems, func(l line, _ int) string { return l.Amount.StringFixed(2) })
			s.Equal(tt.want, strings.Join(got, " "))
			s.True(req.LineItems[len(req.LineItems)-1].RoundingDifference.Equal(dec(tt.stored)), "stored %s", req.LineItems[len(req.LineItems)-1].RoundingDifference)
			for _, amount := range []decimal.Decimal{req.Subtotal, req.Total, req.AmountDue} {
				s.True(amount.Equal(dec(tt.total)), "total %s, want %s", amount, tt.total)
			}
		})
	}
}

// A trial's opening invoice stays at zero, also when it is computed again after the charge is owed two cents.
func (s *CommitmentE2ESuite) TestRoundOff_TrialStart() {
	ctx := s.GetContext()
	sub := s.roundOffSubscription("trial_roundoff", dto.CreateSubscriptionRequest{TrialPeriodDays: lo.ToPtr(14)},
		&price.Price{Amount: dec("0.009"), InvoiceCadence: types.InvoiceCadenceAdvance})
	trial := s.invoicesWithReason(sub.ID, types.InvoiceBillingReasonSubscriptionTrialStart)
	s.Require().Len(trial, 1)
	requireZero := func() {
		inv, err := s.GetStores().InvoiceRepo.Get(ctx, trial[0].ID)
		s.Require().NoError(err)
		s.True(inv.Total.IsZero())
		for _, line := range s.linesOf(inv.ID) {
			s.True(line.Amount.IsZero() && line.RoundingDifference.IsZero(), "billed %s, stored %s", line.Amount, line.RoundingDifference)
		}
	}
	requireZero()

	s.Require().NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID: "later", InvoiceID: "inv_later", CustomerID: s.customer.ID, SubscriptionID: lo.ToPtr(sub.ID), SubscriptionLineItemID: lo.ToPtr(sub.LineItems[0].ID),
		Currency: "usd", PeriodStart: lo.ToPtr(s.jan.AddDate(0, 6, 0)), PeriodEnd: lo.ToPtr(s.jan.AddDate(0, 7, 0)), RoundingDifference: dec("0.02"),
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	draft, err := s.GetStores().InvoiceRepo.Get(ctx, trial[0].ID)
	s.Require().NoError(err)
	draft.InvoiceStatus = types.InvoiceStatusDraft
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, draft))
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	_, _, err = invoices.ComputeInvoice(ctx, draft.ID, nil)
	s.Require().NoError(err)
	requireZero()
	_, err = invoices.RecalculateInvoiceV2(ctx, draft.ID, false)
	s.Require().NoError(err)
	requireZero()
}
