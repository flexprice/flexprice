package arrfact

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

func TestARRFact_BuilderAndNilSafety(t *testing.T) {
	var nilFact *ARRFact
	assert.Empty(t, nilFact.ID())
	assert.Empty(t, nilFact.TenantID())
	assert.Empty(t, nilFact.EnvironmentID())
	assert.Empty(t, nilFact.CustomerID())
	assert.Empty(t, nilFact.SubscriptionID())
	assert.Nil(t, nilFact.PlanID())
	assert.Empty(t, nilFact.ProductID())
	assert.True(t, nilFact.SegmentStart().IsZero())
	assert.Nil(t, nilFact.SegmentEnd())
	assert.Empty(t, nilFact.Currency())
	assert.True(t, nilFact.GrossAmount().Equal(decimal.Zero))
	assert.True(t, nilFact.DiscountApplied().Equal(decimal.Zero))

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	orig := NewBuilder(nil).
		WithID("arr_1").
		WithTenantID("t1").
		WithEnvironmentID("e1").
		WithCustomerID("c1").
		WithSubscriptionID("sub_1").
		WithPlanID(lo.ToPtr("plan_1")).
		WithProductID("prod_1").
		WithSegmentStart(start).
		WithSegmentEnd(&end).
		WithCurrency("USD").
		WithGrossAmount(decimal.NewFromInt(1200)).
		WithDiscountApplied(decimal.NewFromInt(200)).
		Build()

	copyFact := NewBuilder(orig).
		WithGrossAmount(decimal.NewFromInt(2400)).
		WithSegmentEnd(nil).
		Build()

	assert.Equal(t, "arr_1", copyFact.ID())
	assert.Equal(t, "t1", copyFact.TenantID())
	assert.Equal(t, "e1", copyFact.EnvironmentID())
	assert.Equal(t, "c1", copyFact.CustomerID())
	assert.Equal(t, "sub_1", copyFact.SubscriptionID())
	assert.Equal(t, "plan_1", lo.FromPtr(copyFact.PlanID()))
	assert.Equal(t, "prod_1", copyFact.ProductID())
	assert.Equal(t, start, copyFact.SegmentStart())
	assert.Nil(t, copyFact.SegmentEnd())
	assert.Equal(t, "USD", copyFact.Currency())
	assert.True(t, copyFact.GrossAmount().Equal(decimal.NewFromInt(2400)))
	assert.True(t, copyFact.DiscountApplied().Equal(decimal.NewFromInt(200)))

	assert.True(t, orig.GrossAmount().Equal(decimal.NewFromInt(1200)))
	assert.NotNil(t, orig.SegmentEnd())
}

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
		WithDiscountApplied(decimal.NewFromInt(100)).
		Build()

	tests := []struct {
		name string
		a    *ARRFact
		b    *ARRFact
		want bool
	}{
		{
			name: "both nil",
			a:    nil,
			b:    nil,
			want: true,
		},
		{
			name: "left nil",
			a:    nil,
			b:    base,
			want: false,
		},
		{
			name: "right nil",
			a:    base,
			b:    nil,
			want: false,
		},
		{
			name: "identical with different id and decimal scale",
			a:    base,
			b: NewBuilder(base).
				WithID("arr_other").
				WithGrossAmount(decimal.RequireFromString("1200.000000000")).
				WithDiscountApplied(decimal.RequireFromString("100.00")).
				Build(),
			want: true,
		},
		{
			name: "both open ended with nil plan and empty product",
			a:    NewBuilder(base).WithSegmentEnd(nil).WithPlanID(nil).WithProductID("").Build(),
			b:    NewBuilder(base).WithSegmentEnd(nil).WithPlanID(nil).WithProductID("").Build(),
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
			name: "discountApplied differs",
			a:    base,
			b:    NewBuilder(base).WithDiscountApplied(decimal.Zero).Build(),
			want: false,
		},
		{
			name: "planID nil vs non-nil",
			a:    base,
			b:    NewBuilder(base).WithPlanID(nil).Build(),
			want: false,
		},
		{
			name: "planID differs",
			a:    base,
			b:    NewBuilder(base).WithPlanID(lo.ToPtr("plan_2")).Build(),
			want: false,
		},
		{
			name: "productID empty vs non-empty",
			a:    base,
			b:    NewBuilder(base).WithProductID("").Build(),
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
