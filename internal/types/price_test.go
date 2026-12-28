package types

import (
	"testing"

	"github.com/shopspring/decimal"
)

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
		{"monthly x3 on monthly", BILLING_PERIOD_MONTHLY, 3, BILLING_PERIOD_MONTHLY, 1, true},
		{"quarterly on monthly x3", BILLING_PERIOD_QUARTER, 1, BILLING_PERIOD_MONTHLY, 3, false},
		{"annual on daily", BILLING_PERIOD_ANNUAL, 1, BILLING_PERIOD_DAILY, 1, true},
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
		{"monthly x3 (quarterly cadence)", "300", BILLING_PERIOD_MONTHLY, 3, "1200"},
		{"quarterly x1", "250", BILLING_PERIOD_QUARTER, 1, "1000"},
		{"half_yearly x1", "500", BILLING_PERIOD_HALF_YEAR, 1, "1000"},
		{"annual x1", "12000", BILLING_PERIOD_ANNUAL, 1, "12000"},
		{"annual x2 (biennial)", "24000", BILLING_PERIOD_ANNUAL, 2, "12000"},
		{"weekly x1", "10", BILLING_PERIOD_WEEKLY, 1, "520"},
		{"daily x1", "10", BILLING_PERIOD_DAILY, 1, "3650"},
		{"onetime returns zero", "500", BILLING_PERIOD_ONETIME, 1, "0"},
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
