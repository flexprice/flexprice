package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestFixedLineGrossARR(t *testing.T) {
	priceSvc := NewPriceService(ServiceParams{Logger: logger.NewNoopLogger()})
	ctx := context.Background()

	tiers := price.JSONBTiers{
		{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.NewFromInt(10)},
		{UpTo: nil, UnitAmount: decimal.NewFromInt(8)},
	}

	tests := []struct {
		name   string
		li     *subscription.SubscriptionLineItem
		p      *price.Price
		wantOK bool
		want   string
	}{
		{
			name: "flat monthly x10 seats",
			li: &subscription.SubscriptionLineItem{
				PriceType:          types.PRICE_TYPE_FIXED,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				Quantity:           decimal.NewFromInt(10),
				BaseModel:          types.BaseModel{Status: types.StatusPublished},
			},
			p: &price.Price{
				Type:          types.PRICE_TYPE_FIXED,
				BillingModel:  types.BILLING_MODEL_FLAT_FEE,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Amount:        decimal.NewFromInt(50),
				Currency:      "usd",
				EntityType:    types.PRICE_ENTITY_TYPE_PLAN,
			},
			wantOK: true,
			want:   "6000",
		},
		{
			name: "flat multi-period count (every 3 months)",
			li: &subscription.SubscriptionLineItem{
				PriceType:          types.PRICE_TYPE_FIXED,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 3,
				Quantity:           decimal.NewFromInt(1),
				BaseModel:          types.BaseModel{Status: types.StatusPublished},
			},
			p: &price.Price{
				Type:               types.PRICE_TYPE_FIXED,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 3,
				Amount:             decimal.NewFromInt(300),
				Currency:           "usd",
			},
			wantOK: true,
			want:   "1200",
		},
		{
			name: "flat biennial (annual x2)",
			li: &subscription.SubscriptionLineItem{
				PriceType:          types.PRICE_TYPE_FIXED,
				BillingPeriod:      types.BILLING_PERIOD_ANNUAL,
				BillingPeriodCount: 2,
				Quantity:           decimal.NewFromInt(1),
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_FIXED,
				BillingModel: types.BILLING_MODEL_FLAT_FEE,
				Amount:       decimal.NewFromInt(24000),
				Currency:     "usd",
			},
			wantOK: true,
			want:   "12000",
		},
		{
			name: "graduated tiered (SLAB) monthly",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(15), // 10*10 + 5*8 = 140/mo -> 1680/yr
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_FIXED,
				BillingModel: types.BILLING_MODEL_TIERED,
				TierMode:     types.BILLING_TIER_SLAB,
				Tiers:        tiers,
				Currency:     "usd",
			},
			wantOK: true,
			want:   "1680",
		},
		{
			name: "volume tiered (VOLUME) monthly",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(15), // 15*8 = 120/mo -> 1440/yr
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_FIXED,
				BillingModel: types.BILLING_MODEL_TIERED,
				TierMode:     types.BILLING_TIER_VOLUME,
				Tiers:        tiers,
				Currency:     "usd",
			},
			wantOK: true,
			want:   "1440",
		},
		{
			name: "package monthly (round up)",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(25), // ceil(25/10)=3 packs * $50 = $150/mo -> $1800/yr
			},
			p: &price.Price{
				Type:              types.PRICE_TYPE_FIXED,
				BillingModel:      types.BILLING_MODEL_PACKAGE,
				Amount:            decimal.NewFromInt(50),
				TransformQuantity: price.JSONBTransformQuantity{DivideBy: 10, Round: types.ROUND_UP},
				Currency:          "usd",
			},
			wantOK: true,
			want:   "1800",
		},
		{
			name: "falls back to price billing period and count when unset on line item",
			li: &subscription.SubscriptionLineItem{
				PriceType: types.PRICE_TYPE_FIXED,
				Quantity:  decimal.NewFromInt(1),
			},
			p: &price.Price{
				Type:               types.PRICE_TYPE_FIXED,
				BillingModel:       types.BILLING_MODEL_FLAT_FEE,
				BillingPeriod:      types.BILLING_PERIOD_QUARTER,
				BillingPeriodCount: 1,
				Amount:             decimal.NewFromInt(250),
				Currency:           "usd",
			},
			wantOK: true,
			want:   "1000",
		},
		{
			name: "skips usage line",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_USAGE,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(10),
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_USAGE,
				BillingModel: types.BILLING_MODEL_FLAT_FEE,
				Amount:       decimal.NewFromInt(50),
				Currency:     "usd",
			},
			wantOK: false,
		},
		{
			name: "skips one-time line",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_ONETIME,
				Quantity:      decimal.NewFromInt(1),
			},
			p: &price.Price{
				Type:          types.PRICE_TYPE_FIXED,
				BillingModel:  types.BILLING_MODEL_FLAT_FEE,
				BillingPeriod: types.BILLING_PERIOD_ONETIME,
				Amount:        decimal.NewFromInt(500),
				Currency:      "usd",
			},
			wantOK: false,
		},
		{
			name: "skips cost-sheet price",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(1),
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_FIXED,
				BillingModel: types.BILLING_MODEL_FLAT_FEE,
				EntityType:   types.PRICE_ENTITY_TYPE_COSTSHEET,
				Amount:       decimal.NewFromInt(100),
				Currency:     "usd",
			},
			wantOK: false,
		},
		{
			name: "skips deleted line item",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(1),
				BaseModel:     types.BaseModel{Status: types.StatusDeleted},
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_FIXED,
				BillingModel: types.BILLING_MODEL_FLAT_FEE,
				Amount:       decimal.NewFromInt(100),
				Currency:     "usd",
			},
			wantOK: false,
		},
		{
			name: "skips zero-cost free line",
			li: &subscription.SubscriptionLineItem{
				PriceType:     types.PRICE_TYPE_FIXED,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY,
				Quantity:      decimal.NewFromInt(5),
			},
			p: &price.Price{
				Type:         types.PRICE_TYPE_FIXED,
				BillingModel: types.BILLING_MODEL_FLAT_FEE,
				Amount:       decimal.Zero,
				Currency:     "usd",
			},
			wantOK: false,
		},
		{
			name:   "skips nil price",
			li:     &subscription.SubscriptionLineItem{PriceType: types.PRICE_TYPE_FIXED},
			p:      nil,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := fixedLineGrossARR(ctx, priceSvc, tc.li, tc.p)
			require.Equal(t, tc.wantOK, ok)
			if !ok {
				return
			}
			require.True(t, got.Equal(decimal.RequireFromString(tc.want)), "got %s, want %s", got, tc.want)
		})
	}
}
