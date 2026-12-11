package proration

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCalculateProrationCoefficient(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	utcDay := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	nyDay := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, ny) }

	tests := []struct {
		name            string
		sub             *subscription.Subscription
		period          types.BillingPeriod
		count           int
		used            types.Period
		strategy        types.ProrationStrategy
		wantCoefficient decimal.Decimal
		wantFull        types.Period
	}{
		{
			name:            "second based: half of a 30-day month",
			sub:             &subscription.Subscription{BillingAnchor: utcDay(2024, time.April, 1), Timezone: "UTC"},
			period:          types.BILLING_PERIOD_MONTHLY,
			count:           1,
			used:            types.Period{Start: utcDay(2024, time.April, 16), End: utcDay(2024, time.May, 1)},
			strategy:        types.StrategySecondBased,
			wantCoefficient: decimal.NewFromInt(15).Div(decimal.NewFromInt(30)),
			wantFull:        types.Period{Start: utcDay(2024, time.April, 1), End: utcDay(2024, time.May, 1)},
		},
		{
			name:            "second based: leap February uses 29 days as the full period",
			sub:             &subscription.Subscription{BillingAnchor: utcDay(2024, time.January, 1), Timezone: "UTC"},
			period:          types.BILLING_PERIOD_MONTHLY,
			count:           1,
			used:            types.Period{Start: utcDay(2024, time.February, 20), End: utcDay(2024, time.March, 1)},
			strategy:        types.StrategySecondBased,
			wantCoefficient: decimal.NewFromInt(10).Div(decimal.NewFromInt(29)),
			wantFull:        types.Period{Start: utcDay(2024, time.February, 1), End: utcDay(2024, time.March, 1)},
		},
		{
			name:            "second based: anchor on the 31st clamps the full period to Feb 29",
			sub:             &subscription.Subscription{BillingAnchor: utcDay(2024, time.January, 31), Timezone: "UTC"},
			period:          types.BILLING_PERIOD_MONTHLY,
			count:           1,
			used:            types.Period{Start: utcDay(2024, time.March, 15), End: utcDay(2024, time.March, 31)},
			strategy:        types.StrategySecondBased,
			wantCoefficient: decimal.NewFromInt(16).Div(decimal.NewFromInt(31)),
			wantFull:        types.Period{Start: utcDay(2024, time.February, 29), End: utcDay(2024, time.March, 31)},
		},
		{
			name:            "second based: quarterly cadence on a monthly anchor",
			sub:             &subscription.Subscription{BillingAnchor: utcDay(2024, time.January, 1), Timezone: "UTC"},
			period:          types.BILLING_PERIOD_QUARTER,
			count:           1,
			used:            types.Period{Start: utcDay(2024, time.March, 1), End: utcDay(2024, time.April, 1)},
			strategy:        types.StrategySecondBased,
			wantCoefficient: decimal.NewFromInt(31).Div(decimal.NewFromInt(91)),
			wantFull:        types.Period{Start: utcDay(2024, time.January, 1), End: utcDay(2024, time.April, 1)},
		},
		{
			name:            "day based: DST spring-forward month still counts whole local days",
			sub:             &subscription.Subscription{BillingAnchor: nyDay(2024, time.March, 1).UTC(), Timezone: "America/New_York"},
			period:          types.BILLING_PERIOD_MONTHLY,
			count:           1,
			used:            types.Period{Start: nyDay(2024, time.March, 10).UTC(), End: nyDay(2024, time.April, 1).UTC()},
			strategy:        types.StrategyDayBased,
			wantCoefficient: decimal.NewFromInt(22).Div(decimal.NewFromInt(31)),
			wantFull:        types.Period{Start: nyDay(2024, time.March, 1).UTC(), End: nyDay(2024, time.April, 1).UTC()},
		},
		{
			name:            "used span longer than the full period is capped at 1",
			sub:             &subscription.Subscription{BillingAnchor: utcDay(2024, time.April, 1), Timezone: "UTC"},
			period:          types.BILLING_PERIOD_MONTHLY,
			count:           1,
			used:            types.Period{Start: utcDay(2024, time.April, 1), End: utcDay(2024, time.May, 10)},
			strategy:        types.StrategySecondBased,
			wantCoefficient: decimal.NewFromInt(1),
			wantFull:        types.Period{Start: utcDay(2024, time.April, 1), End: utcDay(2024, time.May, 1)},
		},
		{
			name:            "empty used span is zero",
			sub:             &subscription.Subscription{BillingAnchor: utcDay(2024, time.April, 1), Timezone: "UTC"},
			period:          types.BILLING_PERIOD_MONTHLY,
			count:           1,
			used:            types.Period{Start: utcDay(2024, time.April, 20), End: utcDay(2024, time.April, 20)},
			strategy:        types.StrategySecondBased,
			wantCoefficient: decimal.Zero,
			wantFull:        types.Period{Start: utcDay(2024, time.April, 1), End: utcDay(2024, time.May, 1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coefficient, full, err := CalculateProrationCoefficient(tt.sub, tt.period, tt.count, tt.used, tt.strategy)
			require.NoError(t, err)
			assert.Truef(t, tt.wantCoefficient.Equal(coefficient), "coefficient: want %s, got %s", tt.wantCoefficient, coefficient)
			assert.Truef(t, tt.wantFull.Start.Equal(full.Start), "full start: want %v, got %v", tt.wantFull.Start, full.Start)
			assert.Truef(t, tt.wantFull.End.Equal(full.End), "full end: want %v, got %v", tt.wantFull.End, full.End)
		})
	}
}
