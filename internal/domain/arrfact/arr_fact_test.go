package arrfact

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

func TestARRFact_SameRate(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end2 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	base := NewBuilder(nil).
		WithID("arr_1").
		WithPlanID(lo.ToPtr("plan_1")).
		WithProductID("prod_1").
		WithSegmentStart(start).
		WithSegmentEnd(&end1).
		WithCurrency("USD").
		WithGrossAmount(decimal.NewFromInt(1200)).
		WithDiscount(decimal.NewFromInt(100)).
		Build()

	tests := []struct {
		name string
		a    *ARRFact
		b    *ARRFact
		want bool
	}{
		{
			name: "identical with different id and decimal scale",
			a:    base,
			b: NewBuilder(base).
				WithID("arr_other").
				WithGrossAmount(decimal.RequireFromString("1200.000000000")).
				WithDiscount(decimal.RequireFromString("100.00")).
				Build(),
			want: true,
		},
		{
			name: "segmentEnd nil vs non-nil",
			a:    base,
			b:    NewBuilder(base).WithSegmentEnd(nil).Build(),
			want: false,
		},
		{
			name: "segmentEnd differs",
			a:    base,
			b:    NewBuilder(base).WithSegmentEnd(&end2).Build(),
			want: false,
		},
		{
			name: "grossAmount differs",
			a:    base,
			b:    NewBuilder(base).WithGrossAmount(decimal.NewFromInt(1500)).Build(),
			want: false,
		},
		{
			name: "discount differs",
			a:    base,
			b:    NewBuilder(base).WithDiscount(decimal.Zero).Build(),
			want: false,
		},
		{
			name: "planID differs",
			a:    base,
			b:    NewBuilder(base).WithPlanID(lo.ToPtr("plan_2")).Build(),
			want: false,
		},
		{
			name: "productID differs",
			a:    base,
			b:    NewBuilder(base).WithProductID("prod_2").Build(),
			want: false,
		},
		{
			name: "currency differs",
			a:    base,
			b:    NewBuilder(base).WithCurrency("EUR").Build(),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.a.SameRate(tc.b))
		})
	}
}
