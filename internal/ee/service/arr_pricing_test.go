package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/meter"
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

func TestCommitmentGrossARR(t *testing.T) {
	priceSvc := NewPriceService(ServiceParams{Logger: logger.NewNoopLogger()})
	ctx := context.Background()

	monthlySub := &subscription.Subscription{
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
	}
	quarterlySub := &subscription.Subscription{
		BillingPeriod:      types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1,
	}

	unitPrice := &price.Price{
		ID:           "price_unit",
		Type:         types.PRICE_TYPE_USAGE,
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
		Amount:       decimal.NewFromInt(2),
		Currency:     "usd",
	}
	hourlyPrice := &price.Price{
		ID:           "price_hourly",
		Type:         types.PRICE_TYPE_USAGE,
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
		BucketSize:   types.WindowSizeHour,
		Amount:       decimal.NewFromInt(10),
		Currency:     "usd",
	}
	meterBucketPrice := &price.Price{
		ID:           "price_meter_bucket",
		Type:         types.PRICE_TYPE_USAGE,
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
		Amount:       decimal.NewFromInt(5),
		Currency:     "usd",
	}
	dailyMeter := &meter.Meter{
		ID:          "mtr_daily",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, BucketSize: types.WindowSizeDay},
	}

	pricesByID := map[string]*price.Price{
		unitPrice.ID:        unitPrice,
		hourlyPrice.ID:      hourlyPrice,
		meterBucketPrice.ID: meterBucketPrice,
	}
	metersByID := map[string]*meter.Meter{
		dailyMeter.ID: dailyMeter,
	}
	lines := []*subscription.SubscriptionLineItem{
		{ID: "li_hourly", PriceID: hourlyPrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: "mtr_hourly", StartDate: arrDate(2026, 1, 1)},
		{ID: "li_daily", PriceID: meterBucketPrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: dailyMeter.ID, StartDate: arrDate(2026, 1, 1)},
	}

	tests := []struct {
		name   string
		sub    *subscription.Subscription
		c      *commitment.Commitment
		wantOK bool
		want   string
	}{
		{
			name: "binding monthly amount commitment",
			sub:  monthlySub,
			c: &commitment.Commitment{
				Binding:     true,
				Type:        types.COMMITMENT_TYPE_AMOUNT,
				Measurement: types.CommitmentMeasurementBillingPeriod,
				Value:       decimal.NewFromInt(5000),
			},
			wantOK: true,
			want:   "60000",
		},
		{
			name: "binding quarterly quantity commitment with committed price",
			sub:  quarterlySub,
			c: &commitment.Commitment{
				Binding:          true,
				Type:             types.COMMITMENT_TYPE_QUANTITY,
				Measurement:      types.CommitmentMeasurementBillingPeriod,
				Value:            decimal.NewFromInt(100), // 100 * $2 = $200/qtr -> $800/yr
				CommittedPriceID: lo.ToPtr(unitPrice.ID),
			},
			wantOK: true,
			want:   "800",
		},
		{
			name: "binding window commitment with 8h active windows (ERD example)",
			sub:  monthlySub,
			c: &commitment.Commitment{
				Binding:         true,
				Type:            types.COMMITMENT_TYPE_AMOUNT,
				Measurement:     types.CommitmentMeasurementWindow,
				ScopeEntityType: types.CommitmentScopePrice,
				ScopeEntityID:   hourlyPrice.ID,
				Value:           decimal.NewFromInt(10),
				StartDate:       arrDate(2026, 1, 1),
				ActiveWindows:   types.ActiveWindows{{Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 17}}},
			},
			wantOK: true,
			want:   "29200",
		},
		{
			name: "binding window commitment resolves bucket from meter",
			sub:  monthlySub,
			c: &commitment.Commitment{
				Binding:         true,
				Type:            types.COMMITMENT_TYPE_AMOUNT,
				Measurement:     types.CommitmentMeasurementWindow,
				ScopeEntityType: types.CommitmentScopeMeter,
				ScopeEntityID:   dailyMeter.ID,
				Value:           decimal.NewFromInt(100), // $100/day * 365 = 36500
				StartDate:       arrDate(2026, 1, 1),
			},
			wantOK: true,
			want:   "36500",
		},
		{
			name: "non-binding commitment excluded",
			sub:  monthlySub,
			c: &commitment.Commitment{
				Binding:     false,
				Type:        types.COMMITMENT_TYPE_AMOUNT,
				Measurement: types.CommitmentMeasurementBillingPeriod,
				Value:       decimal.NewFromInt(5000),
			},
			wantOK: false,
		},
		{
			name: "deleted commitment excluded",
			sub:  monthlySub,
			c: &commitment.Commitment{
				Binding:     true,
				Type:        types.COMMITMENT_TYPE_AMOUNT,
				Measurement: types.CommitmentMeasurementBillingPeriod,
				Value:       decimal.NewFromInt(5000),
				BaseModel:   types.BaseModel{Status: types.StatusDeleted},
			},
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := commitmentGrossARR(ctx, priceSvc, tc.sub, tc.c, lines, pricesByID, metersByID)
			require.Equal(t, tc.wantOK, ok)
			if !ok {
				return
			}
			require.True(t, got.Equal(decimal.RequireFromString(tc.want)), "got %s, want %s", got, tc.want)
		})
	}

	t.Run("window commitment ignores ended usage line before term start", func(t *testing.T) {
		jan1 := arrDate(2026, 1, 1)
		mar1 := arrDate(2026, 3, 1)
		replacedLines := []*subscription.SubscriptionLineItem{
			{ID: "li_old_hourly", PriceID: hourlyPrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: "mtr_hourly", StartDate: jan1, EndDate: mar1},
			{ID: "li_new_daily", PriceID: meterBucketPrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: dailyMeter.ID, StartDate: mar1},
		}
		c := &commitment.Commitment{
			Binding:         true,
			Type:            types.COMMITMENT_TYPE_AMOUNT,
			Measurement:     types.CommitmentMeasurementWindow,
			ScopeEntityType: types.CommitmentScopeSubscription,
			ScopeEntityID:   "sub_1",
			Value:           decimal.NewFromInt(10),
			StartDate:       mar1,
		}
		got, ok := commitmentGrossARR(ctx, priceSvc, monthlySub, c, replacedLines, pricesByID, metersByID)
		require.True(t, ok)
		require.True(t, got.Equal(decimal.NewFromInt(3650)), "expected $10/day * 365 = 3650, got %s", got)
	})
}

func TestLegacySubCommitmentGrossARR(t *testing.T) {
	tests := []struct {
		name   string
		sub    *subscription.Subscription
		wantOK bool
		want   string
	}{
		{
			name: "true-up on with monthly cadence",
			sub: &subscription.Subscription{
				EnableTrueUp:       true,
				CommitmentAmount:   lo.ToPtr(decimal.NewFromInt(1000)),
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
			},
			wantOK: true,
			want:   "12000",
		},
		{
			name: "true-up on with annual CommitmentDuration override",
			sub: &subscription.Subscription{
				EnableTrueUp:       true,
				CommitmentAmount:   lo.ToPtr(decimal.NewFromInt(10000)),
				CommitmentDuration: lo.ToPtr(types.BILLING_PERIOD_ANNUAL),
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
			},
			wantOK: true,
			want:   "10000",
		},
		{
			name: "true-up off excluded",
			sub: &subscription.Subscription{
				EnableTrueUp:       false,
				CommitmentAmount:   lo.ToPtr(decimal.NewFromInt(1000)),
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
			},
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := legacySubCommitmentGrossARR(tc.sub)
			require.Equal(t, tc.wantOK, ok)
			if !ok {
				return
			}
			require.True(t, got.Equal(decimal.RequireFromString(tc.want)), "got %s, want %s", got, tc.want)
		})
	}
}

func TestLegacyLineItemCommitmentGrossARR(t *testing.T) {
	priceSvc := NewPriceService(ServiceParams{Logger: logger.NewNoopLogger()})
	ctx := context.Background()

	usagePrice := &price.Price{
		ID:            "price_usage",
		Type:          types.PRICE_TYPE_USAGE,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		BucketSize:    types.WindowSizeHour,
		Amount:        decimal.NewFromInt(5),
		Currency:      "usd",
	}
	bucketPrice := &price.Price{
		ID:           "price_bucket",
		Type:         types.PRICE_TYPE_USAGE,
		BillingModel: types.BILLING_MODEL_FLAT_FEE,
		Amount:       decimal.NewFromInt(4),
		Currency:     "usd",
	}
	pricesByID := map[string]*price.Price{
		usagePrice.ID:  usagePrice,
		bucketPrice.ID: bucketPrice,
	}

	tests := []struct {
		name   string
		li     *subscription.SubscriptionLineItem
		wantOK bool
		want   string
	}{
		{
			name: "amount commitment with true-up on",
			li: &subscription.SubscriptionLineItem{
				BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
				CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
				CommitmentAmount:        lo.ToPtr(decimal.NewFromInt(500)),
				CommitmentTrueUpEnabled: true,
			},
			wantOK: true,
			want:   "6000",
		},
		{
			name: "amount commitment with true-up off excluded",
			li: &subscription.SubscriptionLineItem{
				BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
				CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
				CommitmentAmount:        lo.ToPtr(decimal.NewFromInt(500)),
				CommitmentTrueUpEnabled: false,
			},
			wantOK: false,
		},
		{
			name: "quantity commitment with true-up on",
			li: &subscription.SubscriptionLineItem{
				BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
				CommitmentType:          types.COMMITMENT_TYPE_QUANTITY,
				CommitmentQuantity:      lo.ToPtr(decimal.NewFromInt(100)), // 100 * $5 = $500/mo -> $6000/yr
				CommitmentTrueUpEnabled: true,
			},
			wantOK: true,
			want:   "6000",
		},
		{
			name: "windowed commitment all day",
			li: &subscription.SubscriptionLineItem{
				CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
				CommitmentAmount:        lo.ToPtr(decimal.NewFromInt(10)), // $10/hr * 8760 = 87600
				CommitmentWindowed:      true,
				CommitmentTrueUpEnabled: true,
			},
			wantOK: true,
			want:   "87600",
		},
		{
			name: "time-of-day buckets count only true-up-enabled buckets",
			li: &subscription.SubscriptionLineItem{
				CommitmentTimeBuckets: types.TimeOfDayBuckets{
					{
						Start:           types.Bucket{Hour: 9},
						End:             types.Bucket{Hour: 17}, // 8h/day -> 2920 windows/yr
						PriceID:         bucketPrice.ID,
						CommitmentType:  types.COMMITMENT_TYPE_QUANTITY,
						CommitmentValue: decimal.NewFromInt(10), // 10 * $4 = $40/hr -> $116,800/yr
						TrueUpEnabled:   true,
					},
					{
						Start:           types.Bucket{Hour: 17},
						End:             types.Bucket{Hour: 24},
						PriceID:         bucketPrice.ID,
						CommitmentType:  types.COMMITMENT_TYPE_AMOUNT,
						CommitmentValue: decimal.NewFromInt(50),
						TrueUpEnabled:   false,
					},
				},
			},
			wantOK: true,
			want:   "116800",
		},
		{
			name: "time-of-day buckets plus default true-up covers uncovered windows",
			li: &subscription.SubscriptionLineItem{
				CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
				CommitmentAmount:        lo.ToPtr(decimal.NewFromInt(10)), // $10/hr for uncovered 12h/day -> 10*12*365 = 43800
				CommitmentWindowed:      true,
				CommitmentTrueUpEnabled: true,
				CommitmentTimeBuckets: types.TimeOfDayBuckets{
					{
						Start:           types.Bucket{Hour: 9},
						End:             types.Bucket{Hour: 17}, // 8h/day at $20/hr -> 58400
						PriceID:         bucketPrice.ID,
						CommitmentType:  types.COMMITMENT_TYPE_AMOUNT,
						CommitmentValue: decimal.NewFromInt(20),
						TrueUpEnabled:   true,
					},
					{
						Start:           types.Bucket{Hour: 17},
						End:             types.Bucket{Hour: 21}, // 4h/day covered with true-up off (not billed at default)
						PriceID:         bucketPrice.ID,
						CommitmentType:  types.COMMITMENT_TYPE_AMOUNT,
						CommitmentValue: decimal.NewFromInt(5),
						TrueUpEnabled:   false,
					},
				},
			},
			wantOK: true,
			want:   "102200", // 58400 + 43800
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := legacyLineItemCommitmentGrossARR(ctx, priceSvc, tc.li, usagePrice, nil, pricesByID)
			require.Equal(t, tc.wantOK, ok)
			if !ok {
				return
			}
			require.True(t, got.Equal(decimal.RequireFromString(tc.want)), "got %s, want %s", got, tc.want)
		})
	}
}

func TestApplyRecurringCoupons(t *testing.T) {
	segStart := arrDate(2026, 2, 1)
	jan1 := arrDate(2026, 1, 1)
	feb1 := arrDate(2026, 2, 1)
	mar1 := arrDate(2026, 3, 1)

	pctCoupon := func(cadence types.CouponCadence, pct int64) *coupon.Coupon {
		return &coupon.Coupon{
			Type:          types.CouponTypePercentage,
			Cadence:       cadence,
			PercentageOff: lo.ToPtr(decimal.NewFromInt(pct)),
		}
	}
	fixedCoupon := func(cadence types.CouponCadence, amt int64) *coupon.Coupon {
		return &coupon.Coupon{
			Type:      types.CouponTypeFixed,
			Cadence:   cadence,
			AmountOff: lo.ToPtr(decimal.NewFromInt(amt)),
		}
	}

	tests := []struct {
		name      string
		lines     []*arrFixedLine
		coupons   []*coupon_association.CouponAssociation
		subPeriod types.BillingPeriod
		want      map[string]string
	}{
		{
			name: "line-level forever percentage coupon (Acme example)",
			lines: []*arrFixedLine{
				{lineID: "li_platform", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(12000)},
				{lineID: "li_seats", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(6000)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:                     "ca_1",
					SubscriptionLineItemID: lo.ToPtr("li_platform"),
					StartDate:              jan1,
					Coupon:                 pctCoupon(types.CouponCadenceForever, 20),
				},
			},
			subPeriod: types.BILLING_PERIOD_MONTHLY,
			want:      map[string]string{"li_platform": "2400", "li_seats": "0"},
		},
		{
			name: "line-level compounding: 20% then 10%",
			lines: []*arrFixedLine{
				{lineID: "li_1", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(10000)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:                     "ca_1",
					SubscriptionLineItemID: lo.ToPtr("li_1"),
					StartDate:              jan1,
					Coupon:                 pctCoupon(types.CouponCadenceForever, 20),
					BaseModel:              types.BaseModel{CreatedAt: jan1},
				},
				{
					ID:                     "ca_2",
					SubscriptionLineItemID: lo.ToPtr("li_1"),
					StartDate:              jan1,
					Coupon:                 pctCoupon(types.CouponCadenceRepeated, 10),
					BaseModel:              types.BaseModel{CreatedAt: jan1.Add(time.Hour)},
				},
			},
			subPeriod: types.BILLING_PERIOD_MONTHLY,
			want:      map[string]string{"li_1": "2800"}, // 2000 + 10% of 8000 = 2800
		},
		{
			name: "line-level fixed coupon annualized to line cadence",
			lines: []*arrFixedLine{
				{lineID: "li_1", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(1200)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:                     "ca_1",
					SubscriptionLineItemID: lo.ToPtr("li_1"),
					StartDate:              jan1,
					EndDate:                &mar1,
					Coupon:                 fixedCoupon(types.CouponCadenceRepeated, 25), // $25/mo -> $300/yr
				},
			},
			subPeriod: types.BILLING_PERIOD_MONTHLY,
			want:      map[string]string{"li_1": "300"},
		},
		{
			name: "subscription-level coupon spreads weighted by gross minus line discount",
			lines: []*arrFixedLine{
				{lineID: "li_a", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(10000)},
				{lineID: "li_b", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(6000)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:                     "ca_line",
					SubscriptionLineItemID: lo.ToPtr("li_a"),
					StartDate:              jan1,
					Coupon:                 pctCoupon(types.CouponCadenceForever, 40),
				},
				{
					ID:        "ca_sub",
					StartDate: jan1,
					Coupon:    fixedCoupon(types.CouponCadenceForever, 100), // $100/mo = $1200/yr -> 600 each
				},
			},
			subPeriod: types.BILLING_PERIOD_MONTHLY,
			want:      map[string]string{"li_a": "4600", "li_b": "600"},
		},
		{
			name: "subscription-level fixed coupon rounding remainder lands on last line",
			lines: []*arrFixedLine{
				{lineID: "li_c", billingPeriod: types.BILLING_PERIOD_ANNUAL, billingCount: 1, gross: decimal.NewFromInt(1000)},
				{lineID: "li_a", billingPeriod: types.BILLING_PERIOD_ANNUAL, billingCount: 1, gross: decimal.NewFromInt(1000)},
				{lineID: "li_b", billingPeriod: types.BILLING_PERIOD_ANNUAL, billingCount: 1, gross: decimal.NewFromInt(1000)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:        "ca_sub",
					StartDate: jan1,
					Coupon:    fixedCoupon(types.CouponCadenceForever, 100), // $100/yr split 3 ways: 33.33, 33.33, 33.34
				},
			},
			subPeriod: types.BILLING_PERIOD_ANNUAL,
			want:      map[string]string{"li_a": "33.33", "li_b": "33.33", "li_c": "33.34"},
		},
		{
			name: "ONCE cadence, expired, future, and archived coupons skipped",
			lines: []*arrFixedLine{
				{lineID: "li_1", billingPeriod: types.BILLING_PERIOD_MONTHLY, billingCount: 1, gross: decimal.NewFromInt(1200)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:        "ca_once",
					StartDate: jan1,
					Coupon:    pctCoupon(types.CouponCadenceOnce, 50),
				},
				{
					ID:        "ca_expired",
					StartDate: jan1,
					EndDate:   &feb1, // ended on segStart -> inactive
					Coupon:    pctCoupon(types.CouponCadenceRepeated, 50),
				},
				{
					ID:        "ca_future",
					StartDate: mar1, // starts after segStart -> inactive
					Coupon:    pctCoupon(types.CouponCadenceForever, 50),
				},
				{
					ID:        "ca_archived",
					StartDate: jan1,
					Coupon:    pctCoupon(types.CouponCadenceForever, 50),
					BaseModel: types.BaseModel{Status: types.StatusArchived},
				},
			},
			subPeriod: types.BILLING_PERIOD_MONTHLY,
			want:      map[string]string{"li_1": "0"},
		},
		{
			name: "subscription coupon capped at line remaining amount",
			lines: []*arrFixedLine{
				{lineID: "li_1", billingPeriod: types.BILLING_PERIOD_ANNUAL, billingCount: 1, gross: decimal.NewFromInt(500)},
			},
			coupons: []*coupon_association.CouponAssociation{
				{
					ID:        "ca_huge",
					StartDate: jan1,
					Coupon:    fixedCoupon(types.CouponCadenceForever, 2000),
				},
			},
			subPeriod: types.BILLING_PERIOD_ANNUAL,
			want:      map[string]string{"li_1": "500"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sub := &subscription.Subscription{
				BillingPeriod:      tc.subPeriod,
				BillingPeriodCount: 1,
				Currency:           "usd",
				StartDate:          jan1,
				Timezone:           "UTC",
			}
			applyRecurringCoupons(tc.lines, tc.coupons, sub, segStart, time.UTC)
			for _, l := range tc.lines {
				want := decimal.RequireFromString(tc.want[l.lineID])
				require.True(t, l.discount.Equal(want), "line %s: got %s, want %s", l.lineID, l.discount, want)
			}
		})
	}

	t.Run("repeated coupon without EndDate expires via DurationInPeriods and 23:59:59 end is inclusive", func(t *testing.T) {
		sub := &subscription.Subscription{
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Currency:           "usd",
			StartDate:          jan1,
			BillingAnchor:      jan1,
			Timezone:           "UTC",
		}
		repNoEnd := &coupon_association.CouponAssociation{
			ID:        "ca_rep_no_end",
			StartDate: jan1,
			Coupon: &coupon.Coupon{
				Type:              types.CouponTypePercentage,
				Cadence:           types.CouponCadenceRepeated,
				PercentageOff:     lo.ToPtr(decimal.NewFromInt(10)),
				DurationInPeriods: lo.ToPtr(3),
			},
		}
		mar31End := time.Date(2026, 3, 31, 23, 59, 59, 0, time.UTC)
		repStoredEnd := &coupon_association.CouponAssociation{
			ID:        "ca_rep_stored",
			StartDate: jan1,
			EndDate:   &mar31End,
			Coupon: &coupon.Coupon{
				Type:              types.CouponTypePercentage,
				Cadence:           types.CouponCadenceRepeated,
				PercentageOff:     lo.ToPtr(decimal.NewFromInt(10)),
				DurationInPeriods: lo.ToPtr(3),
			},
		}
		for _, ca := range []*coupon_association.CouponAssociation{repNoEnd, repStoredEnd} {
			require.NoError(t, endRepeatedCoupons(sub, nil, []*coupon_association.CouponAssociation{ca}))
		}
		require.True(t, isRecurringCouponActive(repNoEnd, arrDate(2026, 3, 31), time.UTC))
		require.False(t, isRecurringCouponActive(repNoEnd, arrDate(2026, 4, 1), time.UTC))
		require.True(t, isRecurringCouponActive(repStoredEnd, arrDate(2026, 3, 31), time.UTC))
		require.False(t, isRecurringCouponActive(repStoredEnd, arrDate(2026, 4, 1), time.UTC))
	})

	t.Run("subscription coupon conserves total budget under rounding", func(t *testing.T) {
		sub := &subscription.Subscription{
			BillingPeriod:      types.BILLING_PERIOD_ANNUAL,
			BillingPeriodCount: 1,
			Currency:           "usd",
			StartDate:          jan1,
			Timezone:           "UTC",
		}
		fiveEqual := []*arrFixedLine{
			{lineID: "l1", gross: decimal.NewFromInt(1)},
			{lineID: "l2", gross: decimal.NewFromInt(1)},
			{lineID: "l3", gross: decimal.NewFromInt(1)},
			{lineID: "l4", gross: decimal.NewFromInt(1)},
			{lineID: "l5", gross: decimal.NewFromInt(1)},
		}
		threeCents := &coupon_association.CouponAssociation{
			ID:        "ca_3c",
			StartDate: jan1,
			Coupon: &coupon.Coupon{
				Type:      types.CouponTypeFixed,
				Cadence:   types.CouponCadenceForever,
				AmountOff: lo.ToPtr(decimal.RequireFromString("0.03")),
			},
		}
		applyRecurringCoupons(fiveEqual, []*coupon_association.CouponAssociation{threeCents}, sub, segStart, time.UTC)
		sum := decimal.Zero
		for _, l := range fiveEqual {
			sum = sum.Add(l.discount)
		}
		require.True(t, sum.Equal(decimal.RequireFromString("0.03")), "got %s", sum)

		skewed := []*arrFixedLine{
			{lineID: "a1", gross: decimal.RequireFromString("0.10")},
			{lineID: "a2", gross: decimal.RequireFromString("0.10")},
			{lineID: "a3", gross: decimal.RequireFromString("0.10")},
			{lineID: "a4", gross: decimal.RequireFromString("0.10")},
			{lineID: "a5", gross: decimal.RequireFromString("0.10")},
			{lineID: "a6", gross: decimal.RequireFromString("0.01")},
		}
		twoCents := &coupon_association.CouponAssociation{
			ID:        "ca_2c",
			StartDate: jan1,
			Coupon: &coupon.Coupon{
				Type:      types.CouponTypeFixed,
				Cadence:   types.CouponCadenceForever,
				AmountOff: lo.ToPtr(decimal.RequireFromString("0.02")),
			},
		}
		applyRecurringCoupons(skewed, []*coupon_association.CouponAssociation{twoCents}, sub, segStart, time.UTC)
		sum = decimal.Zero
		for _, l := range skewed {
			sum = sum.Add(l.discount)
		}
		require.True(t, sum.Equal(decimal.RequireFromString("0.02")), "got %s", sum)
	})
}
