package types

import (
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
)

func TestBillingPeriodOrder(t *testing.T) {
	tests := []struct {
		name  string
		b     BillingPeriod
		want  int
		valid bool
	}{
		{"DAILY", BILLING_PERIOD_DAILY, 1, true},
		{"WEEKLY", BILLING_PERIOD_WEEKLY, 2, true},
		{"MONTHLY", BILLING_PERIOD_MONTHLY, 3, true},
		{"QUARTERLY", BILLING_PERIOD_QUARTER, 4, true},
		{"HALF_YEARLY", BILLING_PERIOD_HALF_YEAR, 5, true},
		{"ANNUAL", BILLING_PERIOD_ANNUAL, 6, true},
		{"empty", BillingPeriod(""), 0, true},
		{"unknown", BillingPeriod("UNKNOWN"), 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BillingPeriodOrder(tt.b)
			if got != tt.want {
				t.Errorf("BillingPeriodOrder(%q) = %d, want %d", tt.b, got, tt.want)
			}
		})
	}
	// Ordering: each should be less than the next
	periods := []BillingPeriod{
		BILLING_PERIOD_DAILY,
		BILLING_PERIOD_WEEKLY,
		BILLING_PERIOD_MONTHLY,
		BILLING_PERIOD_QUARTER,
		BILLING_PERIOD_HALF_YEAR,
		BILLING_PERIOD_ANNUAL,
	}
	for i := 0; i < len(periods)-1; i++ {
		a, b := periods[i], periods[i+1]
		if BillingPeriodOrder(a) >= BillingPeriodOrder(b) {
			t.Errorf("expected Order(%s)=%d < Order(%s)=%d", a, BillingPeriodOrder(a), b, BillingPeriodOrder(b))
		}
	}
}

func TestIsLongerCadence(t *testing.T) {
	tests := []struct {
		name      string
		item      BillingPeriod
		itemCount int
		sub       BillingPeriod
		subCount  int
		want      bool
	}{
		{"quarterly on monthly", BILLING_PERIOD_QUARTER, 1, BILLING_PERIOD_MONTHLY, 1, true},
		{"monthly on quarterly", BILLING_PERIOD_MONTHLY, 1, BILLING_PERIOD_QUARTER, 1, false},
		{"monthly on monthly", BILLING_PERIOD_MONTHLY, 1, BILLING_PERIOD_MONTHLY, 1, false},
		{"monthly x3 on monthly", BILLING_PERIOD_MONTHLY, 3, BILLING_PERIOD_MONTHLY, 1, true},
		{"monthly x6 on quarterly", BILLING_PERIOD_MONTHLY, 6, BILLING_PERIOD_QUARTER, 1, true},
		{"quarterly on monthly x3", BILLING_PERIOD_QUARTER, 1, BILLING_PERIOD_MONTHLY, 3, false},
		{"annual on daily", BILLING_PERIOD_ANNUAL, 1, BILLING_PERIOD_DAILY, 1, true},
		{"daily on annual", BILLING_PERIOD_DAILY, 1, BILLING_PERIOD_ANNUAL, 1, false},
		{"onetime", BILLING_PERIOD_ONETIME, 1, BILLING_PERIOD_MONTHLY, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsLongerCadence(tt.item, tt.itemCount, tt.sub, tt.subCount); got != tt.want {
				t.Errorf("IsLongerCadence = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBillingPeriodToMonths(t *testing.T) {
	tests := []struct {
		name string
		b    BillingPeriod
		want int
	}{
		{"DAILY", BILLING_PERIOD_DAILY, 0},
		{"WEEKLY", BILLING_PERIOD_WEEKLY, 0},
		{"MONTHLY", BILLING_PERIOD_MONTHLY, 1},
		{"QUARTERLY", BILLING_PERIOD_QUARTER, 3},
		{"HALF_YEARLY", BILLING_PERIOD_HALF_YEAR, 6},
		{"ANNUAL", BILLING_PERIOD_ANNUAL, 12},
		{"empty", BillingPeriod(""), 0},
		{"unknown", BillingPeriod("BIWEEKLY"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BillingPeriodToMonths(tt.b)
			if got != tt.want {
				t.Errorf("BillingPeriodToMonths(%q) = %d, want %d", tt.b, got, tt.want)
			}
		})
	}
}

func TestIsBillingPeriodMultiple(t *testing.T) {
	tests := []struct {
		name    string
		longer  BillingPeriod
		shorter BillingPeriod
		want    bool
	}{
		{"same_monthly", BILLING_PERIOD_MONTHLY, BILLING_PERIOD_MONTHLY, true},
		{"quarterly_of_monthly", BILLING_PERIOD_QUARTER, BILLING_PERIOD_MONTHLY, true},
		{"half_yearly_of_monthly", BILLING_PERIOD_HALF_YEAR, BILLING_PERIOD_MONTHLY, true},
		{"annual_of_monthly", BILLING_PERIOD_ANNUAL, BILLING_PERIOD_MONTHLY, true},
		{"half_yearly_of_quarterly", BILLING_PERIOD_HALF_YEAR, BILLING_PERIOD_QUARTER, true},
		{"annual_of_quarterly", BILLING_PERIOD_ANNUAL, BILLING_PERIOD_QUARTER, true},
		{"annual_of_half_yearly", BILLING_PERIOD_ANNUAL, BILLING_PERIOD_HALF_YEAR, true},
		{"monthly_of_quarterly_false", BILLING_PERIOD_MONTHLY, BILLING_PERIOD_QUARTER, false},
		{"quarterly_of_half_yearly_false", BILLING_PERIOD_QUARTER, BILLING_PERIOD_HALF_YEAR, false},
		{"weekly_of_monthly_false", BILLING_PERIOD_WEEKLY, BILLING_PERIOD_MONTHLY, false},
		{"daily_of_monthly_false", BILLING_PERIOD_DAILY, BILLING_PERIOD_MONTHLY, false},
		{"daily_of_weekly_false", BILLING_PERIOD_DAILY, BILLING_PERIOD_WEEKLY, false},
		{"same_daily", BILLING_PERIOD_DAILY, BILLING_PERIOD_DAILY, true},
		{"same_weekly", BILLING_PERIOD_WEEKLY, BILLING_PERIOD_WEEKLY, true},
		{"same_annual", BILLING_PERIOD_ANNUAL, BILLING_PERIOD_ANNUAL, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsBillingPeriodMultiple(tt.longer, tt.shorter)
			if got != tt.want {
				t.Errorf("IsBillingPeriodMultiple(%q, %q) = %v, want %v", tt.longer, tt.shorter, got, tt.want)
			}
		})
	}
}

func TestCompatibleBillingPeriodsFor(t *testing.T) {
	contains := func(list []BillingPeriod, p BillingPeriod) bool {
		for _, x := range list {
			if x == p {
				return true
			}
		}
		return false
	}

	tests := []struct {
		name      string
		subPeriod BillingPeriod
		subCount  int
		mustHave  []BillingPeriod
		mustNot   []BillingPeriod
	}{
		{
			name:      "quarterly_sub_includes_monthly_and_quarterly",
			subPeriod: BILLING_PERIOD_QUARTER, subCount: 1,
			mustHave: []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_QUARTER, BILLING_PERIOD_ONETIME},
			mustNot:  []BillingPeriod{BILLING_PERIOD_HALF_YEAR, BILLING_PERIOD_ANNUAL},
		},
		{
			name:      "annual_sub_includes_all_smaller_month_based",
			subPeriod: BILLING_PERIOD_ANNUAL, subCount: 1,
			mustHave: []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_QUARTER, BILLING_PERIOD_HALF_YEAR, BILLING_PERIOD_ANNUAL, BILLING_PERIOD_ONETIME},
		},
		{
			name:      "monthly_sub_only_monthly",
			subPeriod: BILLING_PERIOD_MONTHLY, subCount: 1,
			mustHave: []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_ONETIME},
			mustNot:  []BillingPeriod{BILLING_PERIOD_QUARTER, BILLING_PERIOD_HALF_YEAR, BILLING_PERIOD_ANNUAL},
		},
		{
			name:      "daily_sub_only_daily",
			subPeriod: BILLING_PERIOD_DAILY, subCount: 1,
			mustHave: []BillingPeriod{BILLING_PERIOD_DAILY, BILLING_PERIOD_ONETIME},
			mustNot:  []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_WEEKLY},
		},
		{
			name:      "half_year_sub_via_count",
			subPeriod: BILLING_PERIOD_QUARTER, subCount: 2, // 6 months
			mustHave: []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_QUARTER, BILLING_PERIOD_HALF_YEAR, BILLING_PERIOD_ONETIME},
			mustNot:  []BillingPeriod{BILLING_PERIOD_ANNUAL},
		},
		{
			name:      "onetime_sub_only_onetime",
			subPeriod: BILLING_PERIOD_ONETIME, subCount: 1,
			mustHave: []BillingPeriod{BILLING_PERIOD_ONETIME},
			mustNot:  []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_QUARTER},
		},
		{
			name:      "zero_count_defaults_to_one",
			subPeriod: BILLING_PERIOD_QUARTER, subCount: 0,
			mustHave: []BillingPeriod{BILLING_PERIOD_MONTHLY, BILLING_PERIOD_QUARTER, BILLING_PERIOD_ONETIME},
			mustNot:  []BillingPeriod{BILLING_PERIOD_HALF_YEAR},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CompatibleBillingPeriodsFor(tt.subPeriod, tt.subCount)
			for _, p := range tt.mustHave {
				if !contains(got, p) {
					t.Errorf("CompatibleBillingPeriodsFor(%q, %d) missing expected %q; got %v", tt.subPeriod, tt.subCount, p, got)
				}
			}
			for _, p := range tt.mustNot {
				if contains(got, p) {
					t.Errorf("CompatibleBillingPeriodsFor(%q, %d) unexpectedly includes %q; got %v", tt.subPeriod, tt.subCount, p, got)
				}
			}
		})
	}
}

func TestBillingPeriod_PeriodsPerYear(t *testing.T) {
	tests := []struct {
		name   string
		period BillingPeriod
		want   string
	}{
		{"daily", BILLING_PERIOD_DAILY, "365"},
		{"weekly", BILLING_PERIOD_WEEKLY, "52"},
		{"monthly", BILLING_PERIOD_MONTHLY, "12"},
		{"quarterly", BILLING_PERIOD_QUARTER, "4"},
		{"half_yearly", BILLING_PERIOD_HALF_YEAR, "2"},
		{"annual", BILLING_PERIOD_ANNUAL, "1"},
		{"onetime", BILLING_PERIOD_ONETIME, "0"},
		{"empty", BillingPeriod(""), "0"},
		{"unknown", BillingPeriod("BIWEEKLY"), "0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.period.PeriodsPerYear()
			want := decimal.RequireFromString(tc.want)
			if !got.Equal(want) {
				t.Errorf("(%q).PeriodsPerYear() = %s, want %s", tc.period, got, want)
			}
		})
	}
}

func TestAnnualize(t *testing.T) {
	tests := []struct {
		name   string
		amount string
		period BillingPeriod
		count  int
		want   string
	}{
		{"monthly x1", "100", BILLING_PERIOD_MONTHLY, 1, "1200"},
		{"monthly count 0 defaults to 1", "100", BILLING_PERIOD_MONTHLY, 0, "1200"},
		{"monthly negative count defaults to 1", "100", BILLING_PERIOD_MONTHLY, -2, "1200"},
		{"monthly x3 (quarterly cadence)", "300", BILLING_PERIOD_MONTHLY, 3, "1200"},
		{"quarterly x1", "250", BILLING_PERIOD_QUARTER, 1, "1000"},
		{"half_yearly x1", "500", BILLING_PERIOD_HALF_YEAR, 1, "1000"},
		{"annual x1", "12000", BILLING_PERIOD_ANNUAL, 1, "12000"},
		{"annual x2 (biennial)", "24000", BILLING_PERIOD_ANNUAL, 2, "12000"},
		{"weekly x1", "10", BILLING_PERIOD_WEEKLY, 1, "520"},
		{"daily x1", "10", BILLING_PERIOD_DAILY, 1, "3650"},
		{"onetime returns zero", "500", BILLING_PERIOD_ONETIME, 1, "0"},
		{"zero amount returns zero", "0", BILLING_PERIOD_MONTHLY, 1, "0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Annualize(decimal.RequireFromString(tc.amount), tc.period, tc.count)
			want := decimal.RequireFromString(tc.want)
			if !got.Equal(want) {
				t.Errorf("Annualize(%s, %q, %d) = %s, want %s", tc.amount, tc.period, tc.count, got, want)
			}
		})
	}
}

func TestProductFiltersRejectNoProductWithProductIDs(t *testing.T) {
	products := []string{"prod_1"}
	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"price: no_product alone", PriceFilter{NoProduct: true}.Validate(), false},
		{"price: product_ids alone", PriceFilter{ProductIDs: products}.Validate(), false},
		{"price: both", PriceFilter{NoProduct: true, ProductIDs: products}.Validate(), true},
		{"feature: no_product alone", (&FeatureFilter{NoProduct: true}).Validate(), false},
		{"feature: product_ids alone", (&FeatureFilter{ProductIDs: products}).Validate(), false},
		{"feature: both", (&FeatureFilter{NoProduct: true, ProductIDs: products}).Validate(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ierr.IsValidation(tt.err); got != tt.wantErr {
				t.Errorf("validation error = %v (%v), want %v", got, tt.err, tt.wantErr)
			}
		})
	}
}
