package service

import (
	"fmt"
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

// yearlyFee is 100,000 a year billed monthly: 8,333.33 a month and a cent short every third month.
var yearlyFee = dec("100000").DivRound(dec("12"), 15)

// roundOffSubscription subscribes the customer from January to a plan with the prices. A price sets what differs from
// a flat monthly arrear charge in usd.
func (s *CommitmentE2ESuite) roundOffSubscription(req dto.CreateSubscriptionRequest, prices ...*price.Price) *dto.SubscriptionResponse {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{ID: "plan_ro", Name: "ro", BaseModel: types.GetDefaultBaseModel(ctx)}))

	req.Currency = lo.CoalesceOrEmpty(req.Currency, "usd")
	req.BillingPeriod = lo.CoalesceOrEmpty(req.BillingPeriod, types.BILLING_PERIOD_MONTHLY)
	var priceIDs []string
	for i, p := range prices {
		p.ID = fmt.Sprintf("price_ro_%d", i)
		p.DisplayName = p.ID
		p.EntityType, p.EntityID = types.PRICE_ENTITY_TYPE_PLAN, "plan_ro"
		p.Type = types.PRICE_TYPE_FIXED
		if p.MeterID != "" {
			p.Type = types.PRICE_TYPE_USAGE
		}
		p.Currency = req.Currency
		p.BillingModel = types.BILLING_MODEL_FLAT_FEE
		p.BillingPeriod = lo.CoalesceOrEmpty(p.BillingPeriod, types.BILLING_PERIOD_MONTHLY)
		p.BillingPeriodCount = 1
		p.BillingCadence = types.BILLING_CADENCE_RECURRING
		p.InvoiceCadence = lo.CoalesceOrEmpty(p.InvoiceCadence, types.InvoiceCadenceArrear)
		p.BaseModel = types.GetDefaultBaseModel(ctx)
		s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
		priceIDs = append(priceIDs, p.ID)
	}

	req.CustomerID, req.PlanID = s.customer.ID, "plan_ro"
	req.StartDate = lo.CoalesceOrEmpty(req.StartDate, &s.jan)
	req.IncludePriceIDs = &priceIDs
	req.BillingPeriodCount = 1
	req.BillingCycle = lo.CoalesceOrEmpty(req.BillingCycle, types.BillingCycleAnniversary)
	sub, err := s.subscriptions.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	return sub
}

// roundOffLines returns the invoice's lines by period and name, after checking they add up to its total.
func (s *CommitmentE2ESuite) roundOffLines(invoiceID string) []*invoice.InvoiceLineItem {
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(s.GetContext(), invoiceID)
	s.Require().NoError(err)
	sort.Slice(lines, func(i, j int) bool {
		if !lines[i].PeriodStart.Equal(*lines[j].PeriodStart) {
			return lines[i].PeriodStart.Before(*lines[j].PeriodStart)
		}
		return lo.FromPtr(lines[i].DisplayName) < lo.FromPtr(lines[j].DisplayName)
	})

	inv, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), invoiceID)
	s.Require().NoError(err)
	sum := decimal.Zero
	for _, line := range lines {
		sum = sum.Add(line.Amount)
	}
	s.True(inv.Subtotal.Equal(sum) && inv.Total.Equal(sum), "lines %s, subtotal %s, total %s", sum, inv.Subtotal, inv.Total)
	return lines
}

// roundOffBill computes the invoice for the period and returns its line amounts.
func (s *CommitmentE2ESuite) roundOffBill(subscriptionID string, from, to time.Time, places int32) (string, *invoice.Invoice) {
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	inv := s.computedDraft(invoices, subscriptionID, types.Period{Start: from, End: to})
	return amountsOf(s.roundOffLines(inv.ID), places), inv
}

func amountsOf(lines []*invoice.InvoiceLineItem, places int32) string {
	var amounts []string
	for _, line := range lines {
		amounts = append(amounts, line.Amount.StringFixed(places))
	}
	return strings.Join(amounts, " ")
}

func (s *CommitmentE2ESuite) TestRoundOff_Billing() {
	tests := []struct {
		name     string
		req      dto.CreateSubscriptionRequest
		months   int // per invoice
		prices   []*price.Price
		usage    string // recorded each period
		invoices int
		billed   string // the first invoices' lines
		total    string // over all invoices
	}{
		{name: "100,000 a year", prices: []*price.Price{{Amount: yearlyFee}}, invoices: 12,
			billed: "8333.33|8333.33|8333.34|8333.33|8333.33|8333.34", total: "100000"},
		{name: "a cent taken off", prices: []*price.Price{{Amount: dec("100").DivRound(dec("7"), 15)}}, invoices: 7,
			billed: "14.29|14.29|14.28|14.29|14.28|14.29|14.28", total: "100"},
		{name: "a yen", req: dto.CreateSubscriptionRequest{Currency: "jpy"}, prices: []*price.Price{{Amount: yearlyFee}}, invoices: 12,
			billed: "8333|8333|8334", total: "100000"},
		{name: "whole cents", prices: []*price.Price{{Amount: dec("99")}}, invoices: 3, billed: "99.00|99.00|99.00", total: "297"},
		{name: "less than a cent a month", prices: []*price.Price{{Amount: dec("0.004")}}, invoices: 3, billed: "0.00|0.00|0.01", total: "0.01"},
		{name: "three months on a quarterly invoice", req: dto.CreateSubscriptionRequest{BillingPeriod: types.BILLING_PERIOD_QUARTER}, months: 3,
			prices: []*price.Price{{Amount: yearlyFee}}, invoices: 4, billed: "8333.33 8333.33 8333.34|8333.33 8333.33 8333.34", total: "100000"},
		{name: "two charges each keep their own", prices: []*price.Price{{Amount: yearlyFee}, {Amount: dec("200").DivRound(dec("3"), 15)}}, invoices: 3,
			billed: "8333.33 66.67|8333.33 66.67|8333.34 66.66", total: "25200"},
		{name: "usage stays as it is", prices: []*price.Price{{Amount: yearlyFee}, {Amount: dec("1").DivRound(dec("3"), 15), MeterID: "meter_e2e_tokens"}},
			usage: "100", invoices: 3, billed: "8333.33 33.33|8333.33 33.33|8333.34 33.33", total: "25099.99"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			sub := s.roundOffSubscription(tt.req, tt.prices...)

			var billed []string
			total, from := decimal.Zero, s.jan
			for range tt.invoices {
				to := from.AddDate(0, max(tt.months, 1), 0)
				if tt.usage != "" {
					s.record(s.tokens, from.Add(time.Hour), tt.usage)
				}
				amounts, inv := s.roundOffBill(sub.ID, from, to, types.GetCurrencyPrecision(sub.Currency))
				for _, line := range s.roundOffLines(inv.ID) {
					s.Equal(lo.FromPtr(line.PriceType) == string(types.PRICE_TYPE_FIXED), line.RoundingDifference != nil, "stored on fixed lines only")
				}
				billed = append(billed, amounts)
				total = total.Add(inv.Total)
				from = to
			}

			s.Equal(tt.billed, strings.Join(billed[:strings.Count(tt.billed, "|")+1], "|"))
			s.True(total.Equal(dec(tt.total)), "billed %s in total, want %s", total, tt.total)
		})
	}
}

// The opening invoice bills the first month in advance, and each month end bills the next.
func (s *CommitmentE2ESuite) TestRoundOff_InAdvance() {
	sub := s.roundOffSubscription(dto.CreateSubscriptionRequest{}, &price.Price{Amount: yearlyFee, InvoiceCadence: types.InvoiceCadenceAdvance})

	billed := []string{amountsOf(s.roundOffLines(s.openingInvoice(sub.ID).ID), 2)}
	for month := range 11 {
		amounts, _ := s.roundOffBill(sub.ID, s.jan.AddDate(0, month, 0), s.jan.AddDate(0, month+1, 0), 2)
		billed = append(billed, amounts)
	}
	s.Equal(strings.Repeat("8333.33 8333.33 8333.34 ", 4), strings.Join(billed, " ")+" ")
}

// 8,333.33 × 16/31 is 4,301.0753, billed as 4,301.08. The first cent waits until June.
func (s *CommitmentE2ESuite) TestRoundOff_ProratedStart() {
	start := s.jan.AddDate(0, 0, 15)
	sub := s.roundOffSubscription(dto.CreateSubscriptionRequest{
		StartDate: &start, BillingCycle: types.BillingCycleCalendar,
	}, &price.Price{Amount: yearlyFee})
	// A past start can't be created with proration on, so it is turned on afterwards.
	sub.ProrationBehavior = types.ProrationBehaviorCreateProrations
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub.Subscription))

	var billed []string
	from := start
	for month := range 6 {
		to := s.jan.AddDate(0, month+1, 0)
		amounts, _ := s.roundOffBill(sub.ID, from, to, 2)
		billed = append(billed, amounts)
		from = to
	}
	s.Equal("4301.08 8333.33 8333.33 8333.33 8333.33 8333.34", strings.Join(billed, " "))
}

// roundOffSteps bills months of yearlyFee. "4=8333.34" computes month 4 and checks its line, "v3" voids month 3,
// "r3=8333.33" issues it again and "c3=8333.34" recalculates its draft.
func (s *CommitmentE2ESuite) roundOffSteps(subscriptionID, steps string) map[int]*invoice.Invoice {
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	byMonth := make(map[int]*invoice.Invoice)
	for _, step := range strings.Fields(steps) {
		action, want, _ := strings.Cut(step, "=")
		month, err := strconv.Atoi(strings.TrimLeft(action, "vrc"))
		s.Require().NoError(err)
		switch action[0] {
		case 'v':
			_, err = invoices.VoidInvoice(s.GetContext(), byMonth[month].ID, dto.InvoiceVoidRequest{})
			delete(byMonth, month)
		case 'c':
			_, err = invoices.RecalculateInvoiceV2(s.GetContext(), byMonth[month].ID, false)
		default:
			_, byMonth[month] = s.roundOffBill(subscriptionID, s.jan.AddDate(0, month-1, 0), s.jan.AddDate(0, month, 0), 2)
		}
		s.Require().NoError(err)
		if want != "" {
			s.Equal(want, amountsOf(s.roundOffLines(byMonth[month].ID), 2), "%s in %q", step, steps)
		}
	}
	return byMonth
}

func (s *CommitmentE2ESuite) TestRoundOff_VoidAndRecalculate() {
	tests := []struct{ name, steps, total string }{
		{"void the one with the cent", "v3 4=8333.34", "25000.00"},
		{"void the one with the cent and reissue it at once", "v3 r3=8333.34 4=8333.33", "33333.33"},
		{"void the one with the cent and reissue it later", "v3 4=8333.34 r3=8333.33", "33333.33"},
		{"void one already collected", "v1 4=8333.33", "25000.00"},
		{"void two and reissue them in reverse", "v1 v3 r3=8333.33 r1=8333.34", "25000.00"},
		{"void and reissue, then bill the year", "v3 4=8333.34 r3=8333.33 5 6 7 8 9 10 11 12", "100000.00"},
		{"recalculated drafts keep their amounts", "c3=8333.34 c3=8333.34 c1=8333.33 c2=8333.33 c3=8333.34", "25000.00"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			sub := s.roundOffSubscription(dto.CreateSubscriptionRequest{}, &price.Price{Amount: yearlyFee})
			total := decimal.Zero
			for _, inv := range s.roundOffSteps(sub.ID, "1=8333.33 2=8333.33 3=8333.34 "+tt.steps) {
				total = total.Add(s.roundOffLines(inv.ID)[0].Amount)
			}
			s.Equal(tt.total, total.StringFixed(2))
		})
	}
}

// A preview shows what the invoice bills and its round-off, whether or not the period already has a draft. A series of
// previews hands its cents on, as the contract page's schedule does.
func (s *CommitmentE2ESuite) TestRoundOff_Previews() {
	sub := s.roundOffSubscription(dto.CreateSubscriptionRequest{}, &price.Price{Amount: yearlyFee})
	invoices := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite))
	show := func(inv *dto.InvoiceResponse, err error) string {
		s.Require().NoError(err)
		s.Require().Len(inv.LineItems, 1)
		s.True(inv.Total.Equal(inv.LineItems[0].Amount))
		return inv.Total.StringFixed(2) + " " + lo.FromPtr(inv.LineItems[0].RoundOff).String()
	}
	request := func(month int) dto.GetPreviewInvoiceRequest {
		return dto.GetPreviewInvoiceRequest{SubscriptionID: sub.ID, PeriodStart: lo.ToPtr(s.jan.AddDate(0, month-1, 0)), PeriodEnd: lo.ToPtr(s.jan.AddDate(0, month, 0))}
	}

	for i, want := range []string{"8333.33 0", "8333.33 0", "8333.34 0.01"} {
		month := i + 1
		s.Equal(want, show(invoices.GetPreviewInvoice(s.GetContext(), request(month))))
		id := s.roundOffSteps(sub.ID, strconv.Itoa(month))[month].ID
		s.Equal(want, show(invoices.GetInvoice(s.GetContext(), id)))
		s.Equal(want, show(invoices.GetPreviewInvoice(s.GetContext(), request(month))), "with a draft")
		s.Equal(want, show(invoices.GetInternalPreviewInvoice(s.GetContext(), request(month))), "with a draft")
	}

	var previews []*dto.InvoiceResponse
	for month := 4; month <= 12; month++ {
		req := request(month)
		req.EarlierPreviews = previews
		preview, err := invoices.GetPreviewInvoice(s.GetContext(), req)
		s.Equal(lo.Ternary(month%3 == 0, "8333.34 0.01", "8333.33 0"), show(preview, err), "month %d", month)
		previews = append(previews, preview)
	}
}

// Saving a draft line unchanged keeps what it owes. A new amount stands as typed, so its cent goes to the next invoice.
func (s *CommitmentE2ESuite) TestRoundOff_DraftEdit() {
	sub := s.roundOffSubscription(dto.CreateSubscriptionRequest{}, &price.Price{Amount: yearlyFee})
	third := s.roundOffSteps(sub.ID, "1 2 3=8333.34")[3]

	for _, amount := range []string{"8333.34", "8000.00"} {
		before := s.roundOffLines(third.ID)[0]
		_, err := NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite)).UpdateLineItem(s.GetContext(), third.ID, before.ID,
			dto.UpdateLineItemRequest{Amount: lo.ToPtr(dec(amount))})
		s.Require().NoError(err)

		edited, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(s.GetContext(), third.ID)
		s.Require().NoError(err)
		live := lo.Filter(edited, func(line *invoice.InvoiceLineItem, _ int) bool { return line.Status == types.StatusPublished })
		s.Require().Len(live, 1)
		s.Equal(amount, live[0].Amount.StringFixed(2))
		s.Equal(amount == "8333.34", live[0].RoundingDifference != nil)
	}
	s.roundOffSteps(sub.ID, "4=8333.34")
}

// A trial's opening invoice stays at zero when it is computed again after the charge is owed two cents.
func (s *CommitmentE2ESuite) TestRoundOff_TrialStart() {
	ctx := s.GetContext()
	sub := s.roundOffSubscription(dto.CreateSubscriptionRequest{TrialPeriodDays: lo.ToPtr(14)},
		&price.Price{Amount: yearlyFee, InvoiceCadence: types.InvoiceCadenceAdvance})
	trial := s.invoicesWithReason(sub.ID, types.InvoiceBillingReasonSubscriptionTrialStart)
	s.Require().Len(trial, 1)
	s.storeRoundingDifference(sub.ID, sub.LineItems[0].ID, "0.02")

	draft, err := s.GetStores().InvoiceRepo.Get(ctx, trial[0].ID)
	s.Require().NoError(err)
	draft.InvoiceStatus = types.InvoiceStatusDraft
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, draft))
	_, _, err = NewInvoiceService(fullServiceParams(&s.BaseServiceTestSuite)).ComputeInvoice(ctx, draft.ID, nil)
	s.Require().NoError(err)

	for _, line := range s.roundOffLines(draft.ID) {
		s.True(line.Amount.IsZero() && line.RoundingDifference == nil, "billed %s, stored %v", line.Amount, line.RoundingDifference)
	}
}

// storeRoundingDifference stores an invoice with a line of the charge, on a later period, that lost the difference to rounding.
func (s *CommitmentE2ESuite) storeRoundingDifference(subscriptionID, charge, difference string) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID: "inv_other", CustomerID: s.customer.ID, SubscriptionID: &subscriptionID, Currency: "usd", InvoiceStatus: types.InvoiceStatusFinalized,
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	s.Require().NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID: types.GenerateUUID(), InvoiceID: "inv_other", CustomerID: s.customer.ID, SubscriptionID: &subscriptionID, SubscriptionLineItemID: &charge,
		Currency: "usd", PeriodStart: lo.ToPtr(s.jan.AddDate(1, 0, 0)), PeriodEnd: lo.ToPtr(s.jan.AddDate(1, 1, 0)),
		RoundingDifference: lo.ToPtr(dec(difference)), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
}

func (s *CommitmentE2ESuite) TestCollectRoundOff() {
	const other = "other" // a charge that is owed nothing
	type line struct{ charge, amount string }
	tests := []struct {
		name  string
		owed  string // stored on another invoice of the charge
		lines []line
		want  string
		total string
		left  string // stored on the last line
	}{
		{"the cent goes on the charge's last line", "0.01", []line{{"", "5"}, {"", "5"}}, "5.00 5.01", "10.01", "-0.01"},
		{"less than a cent waits", "0.009", []line{{"", "5"}}, "5.00", "5", "0"},
		{"a hair under a cent is a cent", "0.009999999999999", []line{{"", "5"}}, "5.01", "5.01", "-0.01"},
		{"several cents at once", "0.0372", []line{{"", "5"}}, "5.03", "5.03", "-0.03"},
		{"a cent billed too much is taken off", "-0.012", []line{{"", "5"}}, "4.99", "4.99", "0.01"},
		{"down to zero", "-0.01", []line{{"", "0.01"}}, "0.00", "0", "0.01"},
		{"a line does not go below zero", "-0.03", []line{{"", "0.01"}}, "0.01", "0.01", "0"},
		{"the invoice does not go below zero", "-0.03", []line{{other, "-4.99"}, {"", "5"}}, "-4.99 5.00", "0.01", "0"},
		{"an invoice below zero bills nothing, so the cent waits", "0.01", []line{{other, "-9"}, {"", "5"}}, "-9.00 5.00", "-4", "0"},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.storeRoundingDifference("sub", "charge", tt.owed)

			req := &dto.CreateInvoiceRequest{SubscriptionID: lo.ToPtr("sub"), Currency: "usd"}
			for i, l := range tt.lines {
				req.LineItems = append(req.LineItems, dto.CreateInvoiceLineItemRequest{
					SubscriptionLineItemID: lo.ToPtr(lo.CoalesceOrEmpty(l.charge, "charge")), Amount: dec(l.amount), RoundingDifference: &decimal.Zero,
					PeriodStart: lo.ToPtr(s.jan.AddDate(0, i, 0)), PeriodEnd: lo.ToPtr(s.jan.AddDate(0, i+1, 0)),
				})
				req.Total = req.Total.Add(dec(l.amount))
			}
			req.Subtotal, req.AmountDue = req.Total, req.Total

			updated, err := s.billing.CollectRoundOff(s.GetContext(), &dto.CollectRoundOffParams{Invoice: req})
			s.Require().NoError(err)

			var got []string
			for i, l := range updated.LineItems {
				s.True(req.LineItems[i].Amount.Equal(dec(tt.lines[i].amount)), "the request passed in stays as it was")
				got = append(got, l.Amount.StringFixed(2))
			}
			s.Equal(tt.want, strings.Join(got, " "))
			s.True(updated.LineItems[len(updated.LineItems)-1].RoundingDifference.Equal(dec(tt.left)))
			for _, amount := range []decimal.Decimal{updated.Subtotal, updated.Total, updated.AmountDue} {
				s.True(amount.Equal(dec(tt.total)), "total %s, want %s", amount, tt.total)
			}
		})
	}
}

// A grouped invoice bills the child's charge too, and collects what the child's own invoices lost.
func (s *CommitmentE2ESuite) TestCollectRoundOff_GroupedChild() {
	s.storeRoundingDifference("sub_child", "charge", "0.01")
	req := &dto.CreateInvoiceRequest{SubscriptionID: lo.ToPtr("sub_parent"), Currency: "usd", LineItems: []dto.CreateInvoiceLineItemRequest{{
		SubscriptionID: lo.ToPtr("sub_child"), SubscriptionLineItemID: lo.ToPtr("charge"), Amount: dec("5"), RoundingDifference: &decimal.Zero, PeriodStart: &s.jan,
	}}}
	updated, err := s.billing.CollectRoundOff(s.GetContext(), &dto.CollectRoundOffParams{Invoice: req})
	s.Require().NoError(err)
	s.Equal("5.01", updated.LineItems[0].Amount.String())
}
