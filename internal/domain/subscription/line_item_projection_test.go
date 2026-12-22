package subscription

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestLineItemsFromPlanPricesUseServiceTime(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mid, end := start.AddDate(0, 0, 15), start.AddDate(0, 1, 0)
	sub := Subscription{BaseModel: types.BaseModel{Status: types.StatusPublished}, ID: types.GenerateUUIDWithPrefix("subs"), PlanID: "plan", Currency: "usd", StartDate: start, BillingAnchor: start, BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, Timezone: "UTC", ProrationBehavior: types.ProrationBehaviorCreateProrations}
	minimum := decimal.NewFromInt(3)
	for _, tc := range []struct {
		name     string
		kind     types.PriceType
		cadence  types.InvoiceCadence
		switchAt time.Time
		qty      int64
	}{
		{"prepaid service", types.PRICE_TYPE_FIXED, types.InvoiceCadenceAdvance, end, 3},
		{"prorated arrears", types.PRICE_TYPE_FIXED, types.InvoiceCadenceArrear, mid, 3},
		{"metered calls", types.PRICE_TYPE_USAGE, types.InvoiceCadenceArrear, mid, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := price.Price{ID: types.GenerateUUIDWithPrefix("price"), EntityID: sub.PlanID, EntityType: types.PRICE_ENTITY_TYPE_PLAN, Currency: "usd", BillingPeriod: sub.BillingPeriod, BillingPeriodCount: 1, Type: tc.kind, InvoiceCadence: tc.cadence, EndDate: &mid, BillingModel: types.BILLING_MODEL_FLAT_FEE, BaseModel: types.BaseModel{Status: types.StatusPublished}}
			if tc.kind == types.PRICE_TYPE_FIXED {
				a.MinQuantity = &minimum
			}
			b := a
			b.ID, b.ParentPriceID, b.StartDate, b.EndDate = types.GenerateUUIDWithPrefix("price"), a.ID, &mid, nil
			decoy := b
			decoy.EnvironmentID = "another"
			lines, err := sub.LineItemsFromPlanPrices([]*price.Price{&b, &decoy, &a}, "Growth", nil)
			require.NoError(t, err)
			require.Len(t, lines, 2)
			require.Equal(t, tc.switchAt, lines[0].EndDate)
			require.Equal(t, tc.switchAt, lines[1].StartDate)
			require.False(t, lines[0].IsActive(tc.switchAt))
			require.True(t, lines[1].IsActive(tc.switchAt))
			require.True(t, lines[0].Quantity.Equal(decimal.NewFromInt(tc.qty)))
			require.Equal(t, lines[0].ID, *lines[1].PredecessorLineItemID)
			require.Len(t, lines[0].ID, 48)
			require.Equal(t, sub.ID, ProjectedLineItemOwnerID(lines[0].ID))
			require.NotEqual(t, lines[1].ID, lines[0].ID)
			replay, err := sub.LineItemsFromPlanPrices([]*price.Price{&a, &b}, "Growth", nil)
			require.NoError(t, err)
			require.Equal(t, lines[0].ID, replay[0].ID)
			other := sub
			other.ID = types.GenerateUUIDWithPrefix("subs")
			other.BillingAnchor, other.StartDate = mid, mid
			newSignup, err := other.LineItemsFromPlanPrices([]*price.Price{&a, &b}, "Growth", nil)
			require.NoError(t, err)
			require.Len(t, newSignup, 1)
			require.Equal(t, b.ID, newSignup[0].PriceID)
			require.NotEqual(t, lines[1].ID, newSignup[0].ID)
		})
	}
}

func TestPlanSetupFeeIsFixedAtSignup(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mid := start.AddDate(0, 0, 15)
	sub := Subscription{BaseModel: types.BaseModel{Status: types.StatusPublished}, ID: types.GenerateUUIDWithPrefix("subs"), PlanID: "plan", Currency: "usd", StartDate: start, BillingAnchor: start, BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, Timezone: "UTC"}
	a := price.Price{ID: types.GenerateUUIDWithPrefix("price"), EntityID: sub.PlanID, EntityType: types.PRICE_ENTITY_TYPE_PLAN, Currency: "usd", BillingPeriod: types.BILLING_PERIOD_ONETIME, Type: types.PRICE_TYPE_FIXED, EndDate: &mid, BaseModel: types.BaseModel{Status: types.StatusPublished}}
	b := a
	b.ID, b.ParentPriceID, b.StartDate, b.EndDate = types.GenerateUUIDWithPrefix("price"), a.ID, &mid, nil
	extra := b
	extra.ID, extra.ParentPriceID = types.GenerateUUIDWithPrefix("price"), ""
	lines, err := sub.LineItemsFromPlanPrices([]*price.Price{&a, &b, &extra}, "Growth", nil)
	require.NoError(t, err)
	require.Len(t, lines, 1)
	require.Equal(t, a.ID, lines[0].PriceID)
	require.Equal(t, start, lines[0].StartDate)
	require.Equal(t, start.Add(time.Second), lines[0].EndDate)
	require.False(t, lines[0].IsActive(mid))
	require.Equal(t, types.InvoiceCadenceAdvance, lines[0].InvoiceCadence)
}

func TestProjectedLineItemHistorySkipsUnbilledAdvanceVersions(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	earlier, later := start.AddDate(0, 0, 5), start.AddDate(0, 0, 20)
	owner := Subscription{
		ID:     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		PlanID: "plan", Currency: "usd", Timezone: "UTC",
		StartDate: start, BillingAnchor: start, BillingPeriod: types.BILLING_PERIOD_MONTHLY,
	}
	root := price.Price{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: owner.PlanID,
		Currency: owner.Currency, BillingPeriod: owner.BillingPeriod,
		Type: types.PRICE_TYPE_FIXED, InvoiceCadence: types.InvoiceCadenceAdvance,
		EndDate: &earlier, BaseModel: types.BaseModel{Status: types.StatusPublished},
	}
	second := root
	second.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	second.ParentPriceID, second.StartDate, second.EndDate = root.ID, &earlier, &later
	third := second
	third.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	third.StartDate, third.EndDate = &later, nil
	catalogue := []*price.Price{&third, &root, &second}
	lines, err := owner.LineItemsFromPlanPrices(catalogue, "Growth", nil)
	require.NoError(t, err)
	require.Len(t, lines, 2)
	require.Equal(t, root.ID, lines[0].PriceID)
	require.Equal(t, third.ID, lines[1].PriceID)
	require.Equal(t, lines[0].ID, *lines[1].PredecessorLineItemID)
	require.Equal(t, lines[1].ID, *lines[0].SuccessorLineItemID)
	require.Equal(t, start.AddDate(0, 1, 0), lines[1].StartDate)
	owner.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION)
	owner.StartDate, owner.BillingAnchor = earlier, earlier
	lines, err = owner.LineItemsFromPlanPrices(catalogue, "Growth", nil)
	require.NoError(t, err)
	require.Len(t, lines, 2)
	require.Equal(t, second.ID, lines[0].PriceID)
	require.Nil(t, lines[0].PredecessorLineItemID)
	require.Equal(t, third.ID, lines[1].PriceID)
}

func TestLatestUsageTerms(t *testing.T) {
	for _, tc := range []struct {
		name    string
		period  types.BillingPeriod
		cadence types.InvoiceCadence
		minimum *decimal.Decimal
		valid   bool
	}{
		{"recurring in arrears", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceArrear, nil, true},
		{"prepaid usage", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceAdvance, nil, false},
		{"one-time usage has no metering window", types.BILLING_PERIOD_ONETIME, types.InvoiceCadenceAdvance, nil, false},
		{"legacy one-time arrears", types.BILLING_PERIOD_ONETIME, types.InvoiceCadenceArrear, nil, false},
		{"usage minimum", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceArrear, new(decimal.NewFromInt(2)), false},
		{"missing cadence", types.BILLING_PERIOD_MONTHLY, "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLatestPlanPrice(&price.Price{
				Type:           types.PRICE_TYPE_USAGE,
				BillingPeriod:  tc.period,
				InvoiceCadence: tc.cadence,
				MinQuantity:    tc.minimum,
			})
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.True(t, ierr.IsValidation(err), "%v", err)
		})
	}
}

func TestPlanAdvancePriceWaitsForActualMultiDayRenewal(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := time.Date(2027, time.March, 1, 12, 0, 0, 0, time.UTC)
	anniversary := time.Date(2027, time.March, 12, 2, 30, 0, 0, ny)
	for _, tc := range []struct {
		name                                string
		start, anchor, publication, renewal time.Time
	}{
		{"calendar phase", start, types.CalculateCalendarBillingAnchor(start, types.BILLING_PERIOD_DAILY, "UTC"),
			start.Add(time.Hour), time.Date(2027, time.March, 3, 0, 0, 0, 0, time.UTC)},
		{"missing clock on first renewal", anniversary, anniversary,
			time.Date(2027, time.March, 16, 1, 0, 0, 0, ny), time.Date(2027, time.March, 16, 2, 30, 0, 0, ny)},
		{"custom anniversary clock", anniversary.Add(-time.Hour), anniversary,
			time.Date(2027, time.March, 16, 1, 0, 0, 0, ny), time.Date(2027, time.March, 16, 2, 30, 0, 0, ny)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := Subscription{
				PricingMode: types.SubscriptionPricingLatest,
				ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
				PlanID:      "plan", Currency: "usd", Timezone: tc.start.Location().String(),
				StartDate: tc.start.UTC(), BillingPeriod: types.BILLING_PERIOD_DAILY, BillingPeriodCount: 2,
				BillingAnchor: tc.anchor.UTC(),
			}
			publication := tc.publication.UTC()
			charge := &price.Price{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: sub.PlanID,
				Currency: sub.Currency, BillingPeriod: sub.BillingPeriod, BillingPeriodCount: 2,
				Type: types.PRICE_TYPE_FIXED, InvoiceCadence: types.InvoiceCadenceAdvance,
				StartDate: &publication, BaseModel: types.BaseModel{Status: types.StatusPublished},
			}

			lines, err := sub.LineItemsFromPlanPrices([]*price.Price{charge}, "Growth", nil)
			require.NoError(t, err)
			require.Len(t, lines, 1)
			require.Equal(t, tc.renewal.UTC(), lines[0].StartDate)
		})
	}
}
