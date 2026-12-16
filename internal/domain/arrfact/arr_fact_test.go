package arrfact

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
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
	assert.Nil(t, nilFact.ProductID())
	assert.Empty(t, nilFact.LineType())
	assert.Empty(t, nilFact.LineID())
	assert.True(t, nilFact.SegStart().IsZero())
	assert.Nil(t, nilFact.SegEnd())
	assert.Empty(t, nilFact.Currency())
	assert.True(t, nilFact.GrossARR().Equal(decimal.Zero))
	assert.True(t, nilFact.DiscountARR().Equal(decimal.Zero))

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	orig := NewBuilder(nil).
		WithID("arr_1").
		WithTenantID("t1").
		WithEnvironmentID("e1").
		WithCustomerID("c1").
		WithSubscriptionID("sub_1").
		WithPlanID(lo.ToPtr("plan_1")).
		WithProductID(lo.ToPtr("prod_1")).
		WithLineType(types.ARRLineTypeSubscriptionLineItem).
		WithLineID("sli_1").
		WithSegStart(start).
		WithSegEnd(&end).
		WithCurrency("USD").
		WithGrossARR(decimal.NewFromInt(1200)).
		WithDiscountARR(decimal.NewFromInt(200)).
		Build()

	copyFact := NewBuilder(orig).
		WithGrossARR(decimal.NewFromInt(2400)).
		WithSegEnd(nil).
		Build()

	assert.Equal(t, "arr_1", copyFact.ID())
	assert.Equal(t, "t1", copyFact.TenantID())
	assert.Equal(t, "e1", copyFact.EnvironmentID())
	assert.Equal(t, "c1", copyFact.CustomerID())
	assert.Equal(t, "sub_1", copyFact.SubscriptionID())
	assert.Equal(t, "plan_1", lo.FromPtr(copyFact.PlanID()))
	assert.Equal(t, "prod_1", lo.FromPtr(copyFact.ProductID()))
	assert.Equal(t, types.ARRLineTypeSubscriptionLineItem, copyFact.LineType())
	assert.Equal(t, "sli_1", copyFact.LineID())
	assert.Equal(t, start, copyFact.SegStart())
	assert.Nil(t, copyFact.SegEnd())
	assert.Equal(t, "USD", copyFact.Currency())
	assert.True(t, copyFact.GrossARR().Equal(decimal.NewFromInt(2400)))
	assert.True(t, copyFact.DiscountARR().Equal(decimal.NewFromInt(200)))

	assert.True(t, orig.GrossARR().Equal(decimal.NewFromInt(1200)))
	assert.NotNil(t, orig.SegEnd())
}

func TestARRFact_SameRate(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end1 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end2 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	base := NewBuilder(nil).
		WithID("arr_1").
		WithPlanID(lo.ToPtr("plan_1")).
		WithProductID(lo.ToPtr("prod_1")).
		WithLineType(types.ARRLineTypeSubscriptionLineItem).
		WithLineID("sli_1").
		WithSegStart(start).
		WithSegEnd(&end1).
		WithCurrency("USD").
		WithGrossARR(decimal.NewFromInt(1200)).
		WithDiscountARR(decimal.NewFromInt(100)).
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
				WithGrossARR(decimal.RequireFromString("1200.000000000")).
				WithDiscountARR(decimal.RequireFromString("100.00")).
				Build(),
			want: true,
		},
		{
			name: "both open ended with nil plan and product",
			a:    NewBuilder(base).WithSegEnd(nil).WithPlanID(nil).WithProductID(nil).Build(),
			b:    NewBuilder(base).WithSegEnd(nil).WithPlanID(nil).WithProductID(nil).Build(),
			want: true,
		},
		{
			name: "segEnd nil vs non-nil",
			a:    base,
			b:    NewBuilder(base).WithSegEnd(nil).Build(),
			want: false,
		},
		{
			name: "segEnd differs",
			a:    base,
			b:    NewBuilder(base).WithSegEnd(&end2).Build(),
			want: false,
		},
		{
			name: "grossARR differs",
			a:    base,
			b:    NewBuilder(base).WithGrossARR(decimal.NewFromInt(1500)).Build(),
			want: false,
		},
		{
			name: "discountARR differs",
			a:    base,
			b:    NewBuilder(base).WithDiscountARR(decimal.Zero).Build(),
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
			name: "productID nil vs non-nil",
			a:    base,
			b:    NewBuilder(base).WithProductID(nil).Build(),
			want: false,
		},
		{
			name: "productID differs",
			a:    base,
			b:    NewBuilder(base).WithProductID(lo.ToPtr("prod_2")).Build(),
			want: false,
		},
		{
			name: "lineType differs",
			a:    base,
			b:    NewBuilder(base).WithLineType(types.ARRLineTypeCommitment).Build(),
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
