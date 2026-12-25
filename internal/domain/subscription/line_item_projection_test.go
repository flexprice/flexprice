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

func TestLineItemsStartWithThePlan(t *testing.T) {
	signup := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	moved := signup.AddDate(0, 0, 10)
	sub := Subscription{
		PricingMode: types.SubscriptionPricingLatest, ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		PlanID: "plan", PlanStartedAt: &moved, Currency: "usd", Timezone: "UTC",
		StartDate: signup, BillingAnchor: signup, CurrentPeriodStart: signup, CurrentPeriodEnd: signup.AddDate(0, 1, 0),
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
	}
	daysIn := func(days int) *time.Time { return new(signup.AddDate(0, 0, days)) }

	for _, tc := range []struct {
		name       string
		period     types.BillingPeriod
		cadence    types.InvoiceCadence
		start, end *time.Time
		wantStart  *time.Time
		wantEnd    *time.Time
	}{
		{"fee published before the change", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceAdvance, nil, nil, &moved, nil},
		{"fee replaced before the change", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceAdvance, nil, daysIn(5), nil, nil},
		{"fee replaced after the change stays until renewal", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceAdvance, nil, daysIn(20), &moved, daysIn(30)},
		{"fee published after the change waits for renewal", types.BILLING_PERIOD_MONTHLY, types.InvoiceCadenceAdvance, daysIn(20), nil, daysIn(30), nil},
		{"setup fee on sale at the change", types.BILLING_PERIOD_ONETIME, types.InvoiceCadenceAdvance, daysIn(5), nil, &moved, new(moved.Add(time.Second))},
		{"setup fee added after the change", types.BILLING_PERIOD_ONETIME, types.InvoiceCadenceAdvance, daysIn(20), nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := sub.LineItemsFromPlanPrices([]*price.Price{{
				ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
				EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: sub.PlanID, Currency: sub.Currency,
				Type: types.PRICE_TYPE_FIXED, BillingPeriod: tc.period, BillingPeriodCount: 1, InvoiceCadence: tc.cadence,
				StartDate: tc.start, EndDate: tc.end, BaseModel: types.BaseModel{Status: types.StatusPublished},
			}}, "Growth", nil)
			require.NoError(t, err)
			if tc.wantStart == nil {
				require.Empty(t, lines)
				return
			}
			require.Len(t, lines, 1)
			require.Equal(t, *tc.wantStart, lines[0].StartDate)
			require.Equal(t, types.ToNillableTime(lines[0].EndDate), tc.wantEnd)
		})
	}
}

// The same rate on the same subscription is a different charge each time the plan starts.
func TestProjectedLineItemIDDiffersPerPlanStart(t *testing.T) {
	first := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	second := first.Add(time.Microsecond)
	rate := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	owner := Subscription{ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION)}

	seen := make(map[string]bool)
	for _, startedAt := range []*time.Time{nil, &first, &second} {
		owner.PlanStartedAt = startedAt
		id, err := owner.ProjectedLineItemID(rate)
		require.NoError(t, err)
		require.Len(t, id, 48)
		require.Equal(t, owner.ID, ProjectedLineItemOwnerID(id))
		seen[id] = true

		inAnotherZone := owner
		if startedAt != nil {
			inAnotherZone.PlanStartedAt = new(startedAt.In(time.FixedZone("IST", 19800)))
		}
		again, err := inAnotherZone.ProjectedLineItemID(rate)
		require.NoError(t, err)
		require.Equal(t, id, again)
	}
	require.Len(t, seen, 3)
}

func TestBillingPeriodAnchorAfterAPlanChange(t *testing.T) {
	signup := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	at := func(day, hour int) time.Time { return time.Date(2026, 4, day, hour, 0, 0, 0, time.UTC) }
	moved := at(8, 15)
	betweenSeconds := moved.Add(500 * time.Millisecond)
	for _, tc := range []struct {
		name                       string
		period                     types.BillingPeriod
		count                      int
		moved, anchor, periodStart time.Time
		renewals                   []time.Time
	}{
		{"cycle kept", types.BILLING_PERIOD_DAILY, 3, moved, signup, at(7, 9), []time.Time{at(10, 9), at(13, 9)}},
		{"cycle restarted at the change", types.BILLING_PERIOD_DAILY, 3, moved, moved, moved, []time.Time{at(11, 15), at(14, 15)}},
		{"daily cycle restarted between two seconds", types.BILLING_PERIOD_DAILY, 1, betweenSeconds, betweenSeconds, betweenSeconds, []time.Time{at(9, 15), at(10, 15)}},
		{"weekly cycle restarted between two seconds", types.BILLING_PERIOD_WEEKLY, 1, betweenSeconds, betweenSeconds, betweenSeconds, []time.Time{at(15, 15), at(22, 15)}},
		{"monthly cycle restarted between two seconds", types.BILLING_PERIOD_MONTHLY, 1, betweenSeconds, betweenSeconds, betweenSeconds, []time.Time{at(8, 15).AddDate(0, 1, 0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := Subscription{
				PricingMode: types.SubscriptionPricingLatest, StartDate: signup, PlanStartedAt: &tc.moved, Timezone: "UTC",
				BillingAnchor: tc.anchor, CurrentPeriodStart: tc.periodStart,
				BillingPeriod: tc.period, BillingPeriodCount: tc.count,
			}
			anchor, err := sub.BillingPeriodAnchor()
			require.NoError(t, err)
			grid, err := types.NewBillingPeriodGrid(anchor, sub.BillingPeriod, sub.BillingPeriodCount, sub.Timezone)
			require.NoError(t, err)

			periodStart := tc.periodStart
			for _, renewal := range tc.renewals {
				billedAt, err := types.NextBillingDate(&types.NextBillingDateParams{
					CurrentPeriodStart: periodStart, BillingAnchor: tc.anchor, Unit: tc.count, Period: tc.period, Timezone: "UTC",
				})
				require.NoError(t, err)
				require.Equal(t, renewal, billedAt)
				require.Equal(t, renewal, types.FullBillingPeriod(renewal, grid).Start)
				periodStart = billedAt
			}
		})
	}
}

func TestPlanChargesUntil(t *testing.T) {
	signup := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return signup.AddDate(0, 0, n) }
	sub := Subscription{StartDate: signup, PlanStartedAt: new(day(10))}
	next := "slp1_next"
	history := []*SubscriptionLineItem{
		{ID: "previous plan", StartDate: signup, EndDate: day(10)},
		{ID: "ended earlier", StartDate: day(10), EndDate: day(15), SuccessorLineItemID: &next},
		{ID: "open", StartDate: day(15), SuccessorLineItemID: &next},
		{ID: "ends later", StartDate: day(10), EndDate: day(30), SuccessorLineItemID: &next},
		{ID: "ends at the change", StartDate: day(10), EndDate: day(20), SuccessorLineItemID: &next},
		{ID: "starts at the change", StartDate: day(20)},
	}

	closed := sub.PlanChargesUntil(history, day(20))
	require.Equal(t, []*SubscriptionLineItem{
		{ID: "ended earlier", StartDate: day(10), EndDate: day(15), SuccessorLineItemID: &next},
		{ID: "open", StartDate: day(15), EndDate: day(20)},
		{ID: "ends later", StartDate: day(10), EndDate: day(20)},
		{ID: "ends at the change", StartDate: day(10), EndDate: day(20)},
	}, closed)
	require.True(t, history[2].EndDate.IsZero(), "the history itself must not change")
}
