package subscription

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// TestHasMixedBillingPeriods implements PRD Appendix E.2.1 HasMixedBillingPeriods test cases.
func TestHasMixedBillingPeriods(t *testing.T) {
	makeItems := func(periods ...types.BillingPeriod) []*SubscriptionLineItem {
		items := make([]*SubscriptionLineItem, len(periods))
		for i, p := range periods {
			items[i] = &SubscriptionLineItem{BillingPeriod: p}
		}
		return items
	}

	tests := []struct {
		name     string
		periods  []types.BillingPeriod
		expected bool
		reason   string
	}{
		{"empty", nil, false, "Empty"},
		{"M_M", []types.BillingPeriod{types.BILLING_PERIOD_MONTHLY, types.BILLING_PERIOD_MONTHLY}, false, "All same"},
		{"M_Q", []types.BillingPeriod{types.BILLING_PERIOD_MONTHLY, types.BILLING_PERIOD_QUARTER}, true, "Different"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items := makeItems(tt.periods...)
			got := hasMixedBillingPeriods(items)
			if got != tt.expected {
				t.Errorf("hasMixedBillingPeriods(%v) = %v, want %v (%s)", tt.periods, got, tt.expected, tt.reason)
			}
			// Also test via Subscription when we have at least one item
			if len(items) > 0 {
				sub := &Subscription{LineItems: items}
				gotSub := sub.HasMixedBillingPeriods()
				if gotSub != tt.expected {
					t.Errorf("sub.HasMixedBillingPeriods() = %v, want %v", gotSub, tt.expected)
				}
			}
		})
	}
}

func TestSubscription_HasPositiveAutoInvoiceThreshold(t *testing.T) {
	z := decimal.Zero
	one := decimal.NewFromInt(1)

	tests := []struct {
		name string
		sub  *Subscription
		want bool
	}{
		{"nil_pointer", &Subscription{AutoInvoiceThreshold: nil}, false},
		{"zero", &Subscription{AutoInvoiceThreshold: &z}, false},
		{"positive", &Subscription{AutoInvoiceThreshold: &one}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.sub.HasPositiveAutoInvoiceThreshold(); got != tt.want {
				t.Errorf("HasPositiveAutoInvoiceThreshold() = %v, want %v", got, tt.want)
			}
		})
	}
}
