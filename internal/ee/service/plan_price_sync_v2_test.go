package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/planversion"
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

// planSyncRuns are the sequence sync and the publish run of a plan's first version. Both bring
// existing subscriptions up to the plan's prices from their own synced sequence through the same
// line item rules, so the shared cases run through each. The publish adds only prices still active,
// the sync also adds a price that has already ended to a subscription that never had it.
var planSyncRuns = []struct {
	name            string
	sync            func(*planService, context.Context, string) (*dto.SyncPlanPricesResponse, error)
	wantPlanVersion int
	addsEndedPrices bool
}{
	{"v2", (*planService).SyncPlanPricesV2, 0, true},
	{"publish", (*planService).ApplyPlanVersion, 1, false},
}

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

func (s *PlanPriceSyncV2Suite) createVersion(version int, audience types.PlanVersionAudience, priceSeq int64, publishedAt time.Time) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PlanVersionRepo.Create(ctx, &planversion.PlanVersion{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN_VERSION),
		PlanID:        "plan_sync",
		Version:       version,
		Audience:      audience,
		PriceSequence: priceSeq,
		PublishedAt:   publishedAt,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
}

func (s *PlanPriceSyncV2Suite) lineItemEnds(subID string) map[string]time.Time {
	_, items, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), subID)
	s.Require().NoError(err)
	return lo.SliceToMap(items, func(li *subscription.SubscriptionLineItem) (string, time.Time) {
		return li.PriceID, li.EndDate
	})
}

func (s *PlanPriceSyncV2Suite) TestSync_TerminatesOnlyPricesEndedSinceSyncedSequence() {
	for _, run := range planSyncRuns {
		s.Run(run.name, func() {
			s.SetupTest()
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
			s.createVersion(1, types.PlanVersionAudienceEveryone, 13, syncStart)

			resp, err := run.sync(s.svc, ctx, "plan_sync")
			s.Require().NoError(err)
			// price_added for both subs, plus, in the sync, the ended price_at_synced_seq for sub_b,
			// which never had it.
			wantCreated := 2
			if run.addsEndedPrices {
				wantCreated = 3
			}
			s.Equal(wantCreated, resp.Summary.LineItemsCreated)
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
			if run.addsEndedPrices {
				s.True(b["price_at_synced_seq"].Equal(oldPriceEnd))
			} else {
				s.NotContains(b, "price_at_synced_seq", "an ended price is not added to a sub that never had it")
			}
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
				s.Equal(run.wantPlanVersion, sub.PlanVersion)
			}
		})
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

	s.createVersion(1, types.PlanVersionAudienceEveryone, 1, syncStart)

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
		{"publish", s.svc.ApplyPlanVersion},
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
	for _, run := range planSyncRuns {
		s.Run(run.name, func() {
			s.SetupTest()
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
			s.createVersion(1, types.PlanVersionAudienceEveryone, 12, syncStart)

			resp, err := run.sync(s.svc, ctx, "plan_sync")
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
			sub.PlanVersion = 0
			s.Require().NoError(subs.Update(ctx, sub))

			resp, err = run.sync(s.svc, ctx, "plan_sync")
			s.Require().NoError(err)
			s.Equal(0, resp.Summary.LineItemsCreated)
			s.Len(copiesOfV2(), 1)
		})
	}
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
	s.createVersion(1, types.PlanVersionAudienceEveryone, 1, syncStart)
	for _, tc := range []struct {
		name string
		sync func(context.Context, string) (*dto.SyncPlanPricesResponse, error)
	}{
		{"v1", s.svc.SyncPlanPrices},
		{"v2", s.svc.SyncPlanPricesV2},
		{"publish", s.svc.ApplyPlanVersion},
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

var (
	v1PublishedAt = time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	v2PricesAt    = v1PublishedAt.Add(time.Hour)
	// futurePriceEnd is after the clock, so a price ending then is still active at a publish.
	futurePriceEnd = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
)

// seedVersionTwoEndingP2 publishes v1 with p1 and p2, then records v2, which ends p2 and adds p2_1
// and a p3 created with an end date. Every sub starts on v1: sub_p1 holds p1 only, sub_p1_p2 and the
// draft sub_draft hold p1 and p2, sub_override holds p1 and its own override of p2, and sub_inherited
// is an inherited child with no line items.
func (s *PlanPriceSyncV2Suite) seedVersionTwoEndingP2(audience types.PlanVersionAudience) {
	ctx := s.GetContext()
	prices := s.GetStores().PriceRepo
	subs := s.GetStores().SubscriptionRepo
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{
		ID:            "plan_sync",
		Name:          "Plan",
		Version:       2,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	createPriceAt := func(id string, seq int64, end *time.Time, createdAt time.Time, parentPriceID string) {
		s.createPrice(id, types.PRICE_TYPE_USAGE, seq, end)
		p, err := prices.Get(ctx, id)
		s.Require().NoError(err)
		p.CreatedAt = createdAt
		p.ParentPriceID = parentPriceID
		s.Require().NoError(prices.Update(ctx, p, false))
	}
	createPriceAt("p1", 1, nil, syncStart, "")
	createPriceAt("p2", 2, nil, syncStart, "")
	s.createVersion(1, types.PlanVersionAudienceEveryone, 2, v1PublishedAt)

	p2, err := prices.Get(ctx, "p2")
	s.Require().NoError(err)
	override := *p2
	override.ID, override.EntityType, override.EntityID, override.ParentPriceID = "override_p2", types.PRICE_ENTITY_TYPE_SUBSCRIPTION, "sub_override", "p2"
	s.Require().NoError(prices.Create(ctx, &override))

	s.createSub("sub_p1", 2, "p1")
	s.createSub("sub_p1_p2", 2, "p1", "p2")
	s.createSub("sub_draft", 2, "p1", "p2")
	s.createSub("sub_override", 2, "p1", "override_p2")
	s.createSub("sub_inherited", 2)
	for _, id := range []string{"sub_p1", "sub_p1_p2", "sub_draft", "sub_override", "sub_inherited"} {
		sub, err := subs.Get(ctx, id)
		s.Require().NoError(err)
		sub.PlanVersion = 1
		switch id {
		case "sub_draft":
			sub.SubscriptionStatus = types.SubscriptionStatusDraft
		case "sub_inherited":
			sub.SubscriptionType = types.SubscriptionTypeInherited
		}
		s.Require().NoError(subs.Update(ctx, sub))
	}

	// Ending p2 moves its sequence; the prices v2 creates are created after v1 was published.
	p2.EndDate = lo.ToPtr(oldPriceEnd)
	p2.Sequence = 3
	s.Require().NoError(prices.Update(ctx, p2, false))
	createPriceAt("p2_1", 4, nil, v2PricesAt, "p2")
	createPriceAt("p3", 5, &futurePriceEnd, v2PricesAt, "")
	s.createVersion(2, audience, 5, v2PricesAt.Add(time.Hour))
}

func (s *PlanPriceSyncV2Suite) TestApplyPlanVersion_EveryoneAppliesVersionChanges() {
	ctx := s.GetContext()
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceEveryone)

	resp, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)
	s.Equal(7, resp.Summary.LineItemsCreated, "p2_1 and p3 for sub_p1, sub_p1_p2 and sub_draft, p3 for sub_override")
	s.Equal(2, resp.Summary.LineItemsTerminated, "p2 on sub_p1_p2 and sub_draft")

	s.ElementsMatch([]string{"p1", "p2_1", "p3"}, s.openPriceIDs("sub_p1"))
	s.NotContains(s.lineItemEnds("sub_p1"), "p2", "an ended price is not added to a sub that never had it")
	s.ElementsMatch([]string{"p1", "p2_1", "p3"}, s.openPriceIDs("sub_p1_p2"))
	s.ElementsMatch([]string{"p1", "p2_1", "p3"}, s.openPriceIDs("sub_draft"))
	s.ElementsMatch([]string{"p1", "override_p2", "p3"}, s.openPriceIDs("sub_override"), "the override stays and blocks p2's replacement")
	s.True(s.lineItemEnds("sub_p1_p2")["p2"].Equal(oldPriceEnd))
	s.True(s.lineItemEnds("sub_p1_p2")["p3"].Equal(futurePriceEnd), "a price created with an end date is added with it")

	s.requireOnVersion(seededSubIDs, 2, 5)
	s.Empty(s.lineItemEnds("sub_inherited"), "an inherited child bills through its parent")
	s.requireOnVersion([]string{"sub_inherited"}, 1, 2)
}

// A New contracts version moves every subscription it targets to the version without touching its
// line items, including a subscription created on the version while its changes were unpublished.
func (s *PlanPriceSyncV2Suite) TestApplyPlanVersion_NewContractsStampsWithoutLineItemChanges() {
	ctx := s.GetContext()
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceNewContracts)
	// Created on v2 after p2 ended, before p2_1 and p3 were added.
	s.createSub("sub_on_v2", 3, "p1")
	s.setPlanVersion("sub_on_v2", 2)

	resp, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)
	s.Zero(resp.Summary.LineItemsCreated)
	s.Zero(resp.Summary.LineItemsTerminated)
	s.NotContains(s.lineItemEnds("sub_p1"), "p2")

	s.ElementsMatch([]string{"p1"}, s.openPriceIDs("sub_on_v2"))
	p1p2 := s.lineItemEnds("sub_p1_p2")
	s.Len(p1p2, 2)
	s.True(p1p2["p2"].IsZero(), "existing subs keep the ended price")
	s.requireOnVersion(append([]string{"sub_on_v2"}, seededSubIDs...), 2, 5)
	s.requireOnVersion([]string{"sub_inherited"}, 1, 2)
}

// A subscription stamped by a New contracts v2 gets an Everyone v3's price changes only.
func (s *PlanPriceSyncV2Suite) TestApplyPlanVersion_SkippedVersionGetsOnlyTheNextVersionsChanges() {
	ctx := s.GetContext()
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceNewContracts)
	_, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)
	s.seedVersionThreeEndingP1()

	resp, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)
	s.Equal(4, resp.Summary.LineItemsCreated, "p4 for sub_p1, sub_p1_p2, sub_draft and sub_override")
	s.Equal(4, resp.Summary.LineItemsTerminated, "p1 on the same four")

	p1p2 := s.lineItemEnds("sub_p1_p2")
	s.True(p1p2["p1"].Equal(newPriceEnd))
	s.True(p1p2["p2"].IsZero(), "v2 ended p2 for new contracts only")
	s.Contains(p1p2, "p4")
	s.NotContains(p1p2, "p2_1", "v2 added p2_1 for new contracts only")
	s.NotContains(p1p2, "p3")
	s.requireOnVersion(seededSubIDs, 3, 7)
}

// A paused subscription is not a target, as in the sync. Once it resumes, the next Everyone run
// catches it up from its own synced sequence, as the sync does, including the changes of a New
// contracts version it missed while paused.
func (s *PlanPriceSyncV2Suite) TestApplyPlanVersion_ResumedSubCatchesUpFromItsSyncedSequence() {
	tests := []struct {
		name          string
		v2Audience    types.PlanVersionAudience
		wantEnds      map[string]time.Time
		wantCreated   int
		wantTerminate int
	}{
		{
			name:       "everyone v2 then everyone v3",
			v2Audience: types.PlanVersionAudienceEveryone,
			wantEnds: map[string]time.Time{
				"p1": newPriceEnd, "p2": oldPriceEnd, "p2_1": {}, "p3": futurePriceEnd, "p4": {},
			},
			wantCreated:   3,
			wantTerminate: 2,
		},
		{
			name:       "new contracts v2 missed while paused, then everyone v3",
			v2Audience: types.PlanVersionAudienceNewContracts,
			wantEnds: map[string]time.Time{
				"p1": newPriceEnd, "p2": oldPriceEnd, "p2_1": {}, "p3": futurePriceEnd, "p4": {},
			},
			wantCreated:   3,
			wantTerminate: 2,
		},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			s.seedVersionTwoEndingP2(tc.v2Audience)
			s.setStatus("sub_p1_p2", types.SubscriptionStatusPaused)

			_, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
			s.Require().NoError(err)
			s.requireOnVersion([]string{"sub_p1_p2"}, 1, 2)
			s.seedVersionThreeEndingP1()
			_, err = s.svc.ApplyPlanVersion(ctx, "plan_sync")
			s.Require().NoError(err)
			s.requireOnVersion([]string{"sub_p1_p2"}, 1, 2)

			s.setStatus("sub_p1_p2", types.SubscriptionStatusActive)
			s.Equal(int64(1), s.versionStatus().SubscriptionsBehindCount, "a resumed sub is behind the latest version")
			resp, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
			s.Require().NoError(err)
			s.Equal(tc.wantCreated, resp.Summary.LineItemsCreated)
			s.Equal(tc.wantTerminate, resp.Summary.LineItemsTerminated)

			ends := s.lineItemEnds("sub_p1_p2")
			s.Require().Len(ends, len(tc.wantEnds))
			for priceID, wantEnd := range tc.wantEnds {
				s.Require().Contains(ends, priceID)
				s.True(ends[priceID].Equal(wantEnd), "%s ends at %s, want %s", priceID, ends[priceID], wantEnd)
			}
			s.requireOnVersion([]string{"sub_p1_p2"}, 3, 7)
		})
	}
}

// seedVersionThreeEndingP1 records an Everyone v3 after v2 that ends p1 and adds p4.
func (s *PlanPriceSyncV2Suite) seedVersionThreeEndingP1() {
	ctx := s.GetContext()
	prices := s.GetStores().PriceRepo
	p1, err := prices.Get(ctx, "p1")
	s.Require().NoError(err)
	p1.EndDate = lo.ToPtr(newPriceEnd)
	p1.Sequence = 6
	s.Require().NoError(prices.Update(ctx, p1, false))

	v3PricesAt := v2PricesAt.Add(2 * time.Hour)
	s.createPrice("p4", types.PRICE_TYPE_USAGE, 7, nil)
	p4, err := prices.Get(ctx, "p4")
	s.Require().NoError(err)
	p4.CreatedAt = v3PricesAt
	s.Require().NoError(prices.Update(ctx, p4, false))
	s.createVersion(3, types.PlanVersionAudienceEveryone, 7, v3PricesAt.Add(time.Hour))
}

func (s *PlanPriceSyncV2Suite) setStatus(subID string, status types.SubscriptionStatus) {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), subID)
	s.Require().NoError(err)
	sub.SubscriptionStatus = status
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
}

// seededSubIDs are the subs seedVersionTwoEndingP2 creates that a publish targets; sub_inherited is not one.
var seededSubIDs = []string{"sub_p1", "sub_p1_p2", "sub_draft", "sub_override"}

// openPriceIDs lists the prices of the sub's line items that are open or end at futurePriceEnd.
func (s *PlanPriceSyncV2Suite) openPriceIDs(subID string) []string {
	var priceIDs []string
	for priceID, end := range s.lineItemEnds(subID) {
		if end.IsZero() || end.Equal(futurePriceEnd) {
			priceIDs = append(priceIDs, priceID)
		}
	}
	return priceIDs
}

func (s *PlanPriceSyncV2Suite) setPlanVersion(subID string, version int) {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), subID)
	s.Require().NoError(err)
	sub.PlanVersion = version
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
}

func (s *PlanPriceSyncV2Suite) requireOnVersion(subIDs []string, version int, priceSeq int64) {
	for _, id := range subIDs {
		sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), id)
		s.Require().NoError(err)
		s.Equal(version, sub.PlanVersion, id)
		s.Equal(priceSeq, sub.SyncedPriceSequence, id)
	}
}

func (s *PlanPriceSyncV2Suite) versionStatus() *dto.PlanVersionStatusResponse {
	filter := types.NewPlanFilter()
	filter.PlanIDs = []string{"plan_sync"}
	filter.Expand = lo.ToPtr(string(types.ExpandVersionStatus))
	plans, err := s.svc.GetPlans(s.GetContext(), filter)
	s.Require().NoError(err)
	s.Require().Len(plans.Items, 1)
	return plans.Items[0].VersionStatus
}

// With nothing unpublished, publishing returns the latest version unchanged so its run can be
// retried, and otherwise publishes the next version.
func (s *PlanPriceSyncV2Suite) TestPublishPlanVersion_RetriesLatestThenPublishes() {
	ctx := s.GetContext()
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceEveryone)
	newContracts := dto.PublishPlanVersionRequest{Audience: types.PlanVersionAudienceNewContracts}

	s.Equal(&dto.PlanVersionStatusResponse{Version: 2, LatestVersion: 2, SubscriptionsBehindCount: 4}, s.versionStatus())
	retried, err := s.svc.PublishPlanVersion(ctx, "plan_sync", newContracts)
	s.Require().NoError(err)
	s.Equal(2, retried.Version, "nothing is unpublished, so the latest version is returned")
	s.Equal(types.PlanVersionAudienceEveryone, retried.Audience, "the retried run keeps the latest version's audience")
	s.Equal(&dto.PlanVersionStatusResponse{Version: 2, LatestVersion: 2, SubscriptionsBehindCount: 4}, s.versionStatus(),
		"no version is created")

	s.createPrice("p4", types.PRICE_TYPE_USAGE, 6, nil)
	s.Require().NoError(movePlanToNextVersion(ctx, s.svc.ServiceParams, "plan_sync"))
	s.Equal(&dto.PlanVersionStatusResponse{Version: 3, LatestVersion: 2, HasUnpublishedChanges: true, SubscriptionsBehindCount: 4}, s.versionStatus())

	published, err := s.svc.PublishPlanVersion(ctx, "plan_sync", newContracts)
	s.Require().NoError(err)
	s.Equal(3, published.Version)
	s.Equal(types.PlanVersionAudienceNewContracts, published.Audience)
	s.Equal(int64(6), published.PriceSequence)
	s.Equal(&dto.PlanVersionStatusResponse{Version: 3, LatestVersion: 3, SubscriptionsBehindCount: 4}, s.versionStatus(),
		"a New contracts v3 still stamps every subscription on v2")
}

// Unpublished changes publish the next version even while the latest one has not reached every
// subscription it targets: the run of the new version catches those up too.
func (s *PlanPriceSyncV2Suite) TestPublishPlanVersion_PublishesChangesBeforeTheLatestVersionFinished() {
	ctx := s.GetContext()
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceEveryone)
	s.createPrice("p4", types.PRICE_TYPE_USAGE, 6, nil)
	s.Require().NoError(movePlanToNextVersion(ctx, s.svc.ServiceParams, "plan_sync"))

	published, err := s.svc.PublishPlanVersion(ctx, "plan_sync", dto.PublishPlanVersionRequest{Audience: types.PlanVersionAudienceEveryone})
	s.Require().NoError(err)
	s.Equal(3, published.Version)

	resp, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)
	s.Equal(11, resp.Summary.LineItemsCreated, "v2's 7 and p4 for each of the four subs")
	s.Equal(2, resp.Summary.LineItemsTerminated, "p2 on sub_p1_p2 and sub_draft")
	s.ElementsMatch([]string{"p1", "p2_1", "p3", "p4"}, s.openPriceIDs("sub_p1_p2"))
	s.requireOnVersion(seededSubIDs, 3, 6)
}

// A listed version's added and ended prices come from the version before it, even when the filter or page leaves that one out.
func (s *PlanPriceSyncV2Suite) TestListPlanVersions_Filters() {
	ctx := s.GetContext()
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceNewContracts)

	tests := []struct {
		name         string
		filter       *types.PlanVersionFilter
		wantVersions []int
		wantTotal    int
	}{
		{"no filter lists newest first", nil, []int{2, 1}, 2},
		{"audience leaves out the previous version", &types.PlanVersionFilter{Audiences: []types.PlanVersionAudience{types.PlanVersionAudienceNewContracts}}, []int{2}, 1},
		{"page of one leaves out the previous version", &types.PlanVersionFilter{QueryFilter: &types.QueryFilter{Limit: lo.ToPtr(1)}}, []int{2}, 2},
		{"versions", &types.PlanVersionFilter{Versions: []int{2}}, []int{2}, 1},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			resp, err := s.svc.ListPlanVersions(ctx, "plan_sync", tc.filter)
			s.Require().NoError(err)
			s.Equal(tc.wantTotal, resp.Pagination.Total)
			s.Equal(tc.wantVersions, lo.Map(resp.Items, func(v *dto.PlanVersionResponse, _ int) int { return v.Version }))

			v2 := resp.Items[0]
			s.ElementsMatch([]string{"p2_1", "p3"}, lo.Map(v2.AddedPrices, func(p *dto.PriceResponse, _ int) string { return p.ID }))
			s.ElementsMatch([]string{"p2"}, lo.Map(v2.EndedPrices, func(p *dto.PriceResponse, _ int) string { return p.ID }))
		})
	}
}

// A subscription that kept p2 through a New contracts v2 moves to the price an Everyone v3 replaces
// p2_1 with, so one line bills the charge.
func (s *PlanPriceSyncV2Suite) TestApplyPlanVersion_EveryoneEndsTheChargeASkippedVersionReplaced() {
	ctx := s.GetContext()
	prices := s.GetStores().PriceRepo
	s.seedVersionTwoEndingP2(types.PlanVersionAudienceNewContracts)
	_, err := s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)

	p21, err := prices.Get(ctx, "p2_1")
	s.Require().NoError(err)
	p21.EndDate = lo.ToPtr(newPriceEnd)
	p21.Sequence = 6
	s.Require().NoError(prices.Update(ctx, p21, false))
	s.createPrice("p2_2", types.PRICE_TYPE_USAGE, 7, nil)
	p22, err := prices.Get(ctx, "p2_2")
	s.Require().NoError(err)
	p22.ParentPriceID = "p2"
	p22.StartDate = lo.ToPtr(newPriceEnd)
	p22.CreatedAt = v2PricesAt.Add(2 * time.Hour)
	s.Require().NoError(prices.Update(ctx, p22, false))
	s.createVersion(3, types.PlanVersionAudienceEveryone, 7, v2PricesAt.Add(3*time.Hour))

	_, err = s.svc.ApplyPlanVersion(ctx, "plan_sync")
	s.Require().NoError(err)

	for _, id := range []string{"sub_p1_p2", "sub_draft"} {
		s.ElementsMatch([]string{"p1", "p2_2"}, s.openPriceIDs(id), id)
		s.True(s.lineItemEnds(id)["p2"].Equal(newPriceEnd), "%s's p2 line ends where p2_2 starts", id)
	}
	s.ElementsMatch([]string{"p1", "p2_2"}, s.openPriceIDs("sub_p1"))
	s.ElementsMatch([]string{"p1", "override_p2"}, s.openPriceIDs("sub_override"), "the override stays and blocks p2_2")
	s.requireOnVersion(seededSubIDs, 3, 7)
}
