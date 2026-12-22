package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type PlanPriceSyncV2Suite struct {
	testutil.BaseServiceTestSuite
	svc *planService
}

func TestPlanPriceSyncV2(t *testing.T) {
	suite.Run(t, new(PlanPriceSyncV2Suite))
}

func (s *PlanPriceSyncV2Suite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.svc = NewPlanService(fullServiceParams(&s.BaseServiceTestSuite)).(*planService)
}

var (
	syncStart   = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	oldPriceEnd = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	newPriceEnd = time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
)

func (s *PlanPriceSyncV2Suite) createPrice(id string, priceType types.PriceType, seq int64, end *time.Time) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID:                 id,
		Amount:             decimal.NewFromInt(1),
		Currency:           "usd",
		Type:               priceType,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           "plan_sync",
		MeterID:            "meter_sync",
		StartDate:          lo.ToPtr(syncStart),
		EndDate:            end,
		Sequence:           seq,
		EnvironmentID:      types.GetEnvironmentID(ctx),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))
}

// createSub creates a sub at the given synced sequence with a live line item for each price.
func (s *PlanPriceSyncV2Suite) createSub(id string, syncedSeq int64, priceIDs ...string) {
	ctx := s.GetContext()
	sub := &subscription.Subscription{
		ID:                  id,
		CustomerID:          "cust_" + id,
		PlanID:              "plan_sync",
		SubscriptionStatus:  types.SubscriptionStatusActive,
		SubscriptionType:    types.SubscriptionTypeStandalone,
		Currency:            "usd",
		BillingAnchor:       syncStart,
		StartDate:           syncStart,
		CurrentPeriodStart:  syncStart,
		CurrentPeriodEnd:    syncStart.AddDate(0, 1, 0),
		BillingPeriod:       types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:  1,
		SyncedPriceSequence: syncedSeq,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	items := lo.Map(priceIDs, func(priceID string, _ int) *subscription.SubscriptionLineItem {
		p, err := s.GetStores().PriceRepo.Get(ctx, priceID)
		s.Require().NoError(err)
		return &subscription.SubscriptionLineItem{
			ID:             "subsli_" + id + "_" + priceID,
			SubscriptionID: id,
			CustomerID:     sub.CustomerID,
			EntityID:       "plan_sync",
			EntityType:     types.SubscriptionLineItemEntityTypePlan,
			PriceID:        priceID,
			PriceType:      p.Type,
			Quantity:       decimal.Zero,
			Currency:       "usd",
			BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
			StartDate:      syncStart,
			EnvironmentID:  types.GetEnvironmentID(ctx),
			BaseModel:      types.GetDefaultBaseModel(ctx),
		}
	})
	s.Require().NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, items))
}

func (s *PlanPriceSyncV2Suite) lineItemEnds(subID string) map[string]time.Time {
	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), subID)
	s.Require().NoError(err)
	return lo.SliceToMap(items, func(li *subscription.SubscriptionLineItem) (string, time.Time) {
		return li.PriceID, li.EndDate
	})
}

func (s *PlanPriceSyncV2Suite) TestSync_TerminatesOnlyPricesEndedSinceSyncedSequence() {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{
		ID:            "plan_sync",
		Name:          "Plan",
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	s.createPrice("price_old", types.PRICE_TYPE_USAGE, 5, &oldPriceEnd)
	s.createPrice("price_at_synced_seq", types.PRICE_TYPE_USAGE, 10, &oldPriceEnd)
	s.createPrice("price_live", types.PRICE_TYPE_USAGE, 11, nil)
	s.createPrice("price_new", types.PRICE_TYPE_USAGE, 12, &newPriceEnd)
	s.createPrice("price_added", types.PRICE_TYPE_USAGE, 13, nil)
	// A fixed price edited into a new version: existing subs keep the old one.
	s.createPrice("price_fixed_old", types.PRICE_TYPE_FIXED, 14, &newPriceEnd)
	s.createPrice("price_fixed_new", types.PRICE_TYPE_FIXED, 15, nil)
	// sub_a already saw price_old end (synced at 10); sub_b saw neither end (synced at 3).
	s.createSub("sub_a", 10, "price_old", "price_at_synced_seq", "price_live", "price_new", "price_fixed_old")
	s.createSub("sub_b", 3, "price_old", "price_live", "price_new", "price_fixed_old")

	resp, err := s.svc.SyncPlanPricesV2(ctx, "plan_sync")
	s.Require().NoError(err)
	// price_added for both subs, plus price_at_synced_seq for sub_b, which never had it.
	s.Equal(3, resp.Summary.LineItemsCreated)
	s.Equal(3, resp.Summary.LineItemsTerminated)

	a := s.lineItemEnds("sub_a")
	s.True(a["price_old"].IsZero(), "price ended before sub_a's synced sequence is not re-applied")
	s.True(a["price_at_synced_seq"].IsZero(), "a sequence equal to the synced sequence is already applied")
	s.True(a["price_new"].Equal(newPriceEnd))
	s.True(a["price_live"].IsZero())
	s.Require().Contains(a, "price_added")
	s.True(a["price_added"].IsZero())
	s.True(a["price_fixed_old"].IsZero(), "fixed prices stay on existing subs")
	s.NotContains(a, "price_fixed_new")

	b := s.lineItemEnds("sub_b")
	s.True(b["price_old"].Equal(oldPriceEnd))
	s.True(b["price_new"].Equal(newPriceEnd))
	s.Require().Contains(b, "price_added")
	s.True(b["price_added"].IsZero())
	s.True(b["price_fixed_old"].IsZero(), "fixed prices stay on existing subs")
	s.NotContains(b, "price_fixed_new")

	for _, id := range []string{"sub_a", "sub_b"} {
		sub, err := s.GetStores().SubscriptionRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(int64(13), sub.SyncedPriceSequence)
	}
}

func (s *PlanPriceSyncV2Suite) TestSync_BulkCreatesUsageLinesWithoutCommitments() {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{
		ID:            "plan_sync",
		Name:          "Plan",
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	s.createPrice("price_usage", types.PRICE_TYPE_USAGE, 1, nil)

	var events []string
	s.svc.SubscriptionLineItemRepo = &recordingLineItemRepo{
		LineItemRepository: s.GetStores().SubscriptionLineItemRepo,
		events:             &events,
	}
	for _, tc := range []struct {
		name string
		sync func(context.Context, string) (*dto.SyncPlanPricesResponse, error)
	}{
		{"v1", s.svc.SyncPlanPrices},
		{"v2", s.svc.SyncPlanPricesV2},
	} {
		s.Run(tc.name, func() {
			pub := s.GetWebhookPublisher().(*testutil.InMemoryWebhookPublisher)
			pub.Reset()
			events = nil
			s.createSub(tc.name+"_a", 0)
			s.createSub(tc.name+"_b", 0)

			resp, err := tc.sync(ctx, "plan_sync")
			s.Require().NoError(err)
			s.Equal(2, resp.Summary.LineItemsCreated)
			s.Equal([]string{"create_bulk:price_usage", "create_bulk:price_usage"}, events)
			s.Contains(s.lineItemEnds(tc.name+"_a"), "price_usage")
			s.Contains(s.lineItemEnds(tc.name+"_b"), "price_usage")

			emitted := pub.Events()
			s.Require().Len(emitted, 1)
			s.Equal(types.WebhookEventPriceSyncCompleted, emitted[0].EventName)
			s.Equal(types.SystemEntityTypePlan, emitted[0].EntityType)
			s.Equal("plan_sync", emitted[0].EntityID)
			var payload webhookDto.InternalPriceSyncEvent
			s.Require().NoError(json.Unmarshal(emitted[0].Payload, &payload))
			s.Equal(webhookDto.InternalPriceSyncEvent{EntityType: types.SystemEntityTypePlan, EntityID: "plan_sync"}, payload)

			pub.Reset()
			retry, err := tc.sync(ctx, "plan_sync")
			s.Require().NoError(err)
			s.Zero(retry.Summary.LineItemsCreated)
			s.Empty(pub.Events())
		})
	}
}

// A marked-up copy is replaced when its plan price gets a new version; a hand-typed override is left alone.
func (s *PlanPriceSyncV2Suite) TestSync_ReplacesMarkupCopies() {
	ctx := s.GetContext()
	prices := s.GetStores().PriceRepo
	subs := s.GetStores().SubscriptionRepo
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{
		ID:            "plan_sync",
		Name:          "Plan",
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, &meter.Meter{
		ID:            "meter_sync",
		Name:          "Sync meter",
		EventName:     "sync_event",
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	s.createPrice("price_v1", types.PRICE_TYPE_USAGE, 11, &oldPriceEnd)

	v1, err := prices.Get(ctx, "price_v1")
	s.Require().NoError(err)
	v2 := *v1
	v2.ID, v2.ParentPriceID, v2.Sequence = "price_v2", "price_v1", 12
	v2.Amount, v2.StartDate, v2.EndDate = decimal.RequireFromString("1.2"), lo.ToPtr(oldPriceEnd), nil
	s.Require().NoError(prices.Create(ctx, &v2))

	contractPrice := func(id, subID, source string) {
		p := *v1
		p.ID, p.EntityType, p.EntityID = id, types.PRICE_ENTITY_TYPE_SUBSCRIPTION, subID
		p.ParentPriceID, p.OverriddenPriceID, p.EndDate = "price_v1", source, nil
		if source != "" {
			p.OverrideSource = types.PriceOverrideSourceMarkup
		}
		s.Require().NoError(prices.Create(ctx, &p))
	}
	contractPrice("copy_v1", "sub_markup", "price_v1")
	contractPrice("override_v1", "sub_override", "")

	s.createSub("sub_markup", 10, "copy_v1")
	s.createSub("sub_override", 10, "override_v1")
	s.createSub("sub_plain", 10, "price_v1")
	for _, id := range []string{"sub_markup", "sub_override"} {
		sub, err := subs.Get(ctx, id)
		s.Require().NoError(err)
		sub.MarkupPercent = lo.ToPtr(decimal.NewFromInt(25))
		s.Require().NoError(subs.Update(ctx, sub))
	}

	resp, err := s.svc.SyncPlanPricesV2(ctx, "plan_sync")
	s.Require().NoError(err)
	s.Equal(2, resp.Summary.LineItemsCreated, "sub_markup and sub_plain each get a line for price_v2")
	s.Equal(2, resp.Summary.LineItemsTerminated, "the lines on copy_v1 and price_v1 end")

	copiesOfV2 := func() []*price.Price {
		all, err := prices.List(ctx, types.NewNoLimitPriceFilter().
			WithEntityType(types.PRICE_ENTITY_TYPE_SUBSCRIPTION).
			WithEntityIDs([]string{"sub_markup"}))
		s.Require().NoError(err)
		return lo.Filter(all, func(p *price.Price, _ int) bool { return p.OverriddenPriceID == "price_v2" })
	}
	copies := copiesOfV2()
	s.Require().Len(copies, 1)
	s.Equal("1.5", copies[0].Amount.String())
	s.Equal("price_v1", copies[0].ParentPriceID)

	_, items, err := subs.GetWithLineItems(ctx, "sub_markup")
	s.Require().NoError(err)
	byPrice := lo.KeyBy(items, func(li *subscription.SubscriptionLineItem) string { return li.PriceID })
	s.Require().Len(byPrice, 2)
	s.True(byPrice["copy_v1"].EndDate.Equal(oldPriceEnd))
	s.True(byPrice[copies[0].ID].StartDate.Equal(oldPriceEnd))
	s.True(byPrice[copies[0].ID].EndDate.IsZero())

	override := s.lineItemEnds("sub_override")
	s.Require().Len(override, 1)
	s.True(override["override_v1"].IsZero())

	plain := s.lineItemEnds("sub_plain")
	s.True(plain["price_v1"].Equal(oldPriceEnd))
	s.Require().Contains(plain, "price_v2")

	// A re-run from the old sequence finds the copy of price_v2 and writes nothing.
	sub, err := subs.Get(ctx, "sub_markup")
	s.Require().NoError(err)
	sub.SyncedPriceSequence = 10
	s.Require().NoError(subs.Update(ctx, sub))

	resp, err = s.svc.SyncPlanPricesV2(ctx, "plan_sync")
	s.Require().NoError(err)
	s.Equal(0, resp.Summary.LineItemsCreated)
	s.Len(copiesOfV2(), 1)
}

func (s *PlanPriceSyncV2Suite) TestSyncLatestKeepsStoredCopiesOutOfReads() {
	ctx := s.GetContext()
	stores := s.GetStores()
	s.Require().NoError(stores.PlanRepo.Create(ctx, &plan.Plan{
		ID: "plan_sync", Name: "Plan",
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	priceID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	s.createPrice(priceID, types.PRICE_TYPE_USAGE, 1, nil)
	for _, tc := range []struct {
		name string
		sync func(context.Context, string) (*dto.SyncPlanPricesResponse, error)
	}{
		{"v1", s.svc.SyncPlanPrices},
		{"v2", s.svc.SyncPlanPricesV2},
	} {
		s.Run(tc.name, func() {
			id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION)
			sub := &subscription.Subscription{
				ID: id, CustomerID: "cust_" + id, PlanID: "plan_sync",
				SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: types.SubscriptionTypeStandalone,
				PricingMode: types.SubscriptionPricingLatest, Currency: "usd", Timezone: "UTC",
				BillingAnchor: syncStart, StartDate: syncStart, CurrentPeriodStart: syncStart, CurrentPeriodEnd: oldPriceEnd,
				BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
				EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
			}
			s.Require().NoError(stores.SubscriptionRepo.Create(ctx, sub))
			wantID, err := subscription.ProjectedLineItemID(id, priceID)
			s.Require().NoError(err)
			for _, wantCreated := range []int{1, 0} {
				result, err := tc.sync(ctx, "plan_sync")
				s.Require().NoError(err)
				s.Equal(wantCreated, result.Summary.LineItemsCreated)
				_, lines, err := stores.SubscriptionRepo.GetWithLineItems(ctx, id)
				s.Require().NoError(err)
				s.Require().Len(lines, 1)
				s.Equal(wantID, lines[0].ID)
			}
		})
	}
}
