//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"entgo.io/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type planPricingFixture struct {
	client                                          postgres.IClient
	log                                             *logger.Logger
	sr                                              subscription.Repository
	lr                                              subscription.LineItemRepository
	tenant, env, planID, manual, latest, old, newID string
	start, end                                      time.Time
}

func (p *planPricingFixture) exec(t *testing.T, ctx context.Context, query string, args ...any) {
	t.Helper()
	_, err := p.client.Writer(ctx).ExecContext(ctx, query, args...)
	require.NoError(t, err)
}

func newPlanPricingFixture(t *testing.T) (*planPricingFixture, context.Context) {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	tenant, env := types.DefaultTenantID, "env_"+types.GenerateUUID()
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), env), "user_test")
	fixture := &planPricingFixture{client: client, log: log, tenant: tenant, env: env}
	t.Cleanup(func() {
		for _, table := range []string{"entitlements", "subscription_line_items", "subscriptions", "prices", "plans"} {
			fixture.exec(t, context.WithoutCancel(ctx), "DELETE FROM "+table+" WHERE tenant_id=$1 AND environment_id=$2", tenant, env)
		}
	})
	planID := "plan_" + types.GenerateUUID()
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mid, end := start.AddDate(0, 0, 15), start.AddDate(0, 1, 0)
	fixture.exec(t, ctx, "INSERT INTO plans (id, tenant_id, environment_id, status, created_at, updated_at, name) VALUES ($1,$2,$3,'published',now(),now(),'Growth')", planID, tenant, env)
	old, newID := types.GenerateUUIDWithPrefix("price"), types.GenerateUUIDWithPrefix("price")
	for _, rate := range []struct {
		id     string
		amount int
		start  time.Time
		end    *time.Time
		parent *string
	}{{old, 100, start, &mid, nil}, {newID, 160, mid, nil, &old}} {
		fixture.exec(t, ctx, `INSERT INTO prices (id,tenant_id,environment_id,status,created_at,updated_at,amount,currency,type,billing_period,billing_period_count,billing_model,entity_type,entity_id,start_date,end_date,invoice_cadence,parent_price_id)
 VALUES ($1,$2,$3,'published',now(),now(),$4,'usd','FIXED','MONTHLY',1,'FLAT_FEE','PLAN',$5,$6,$7,'ADVANCE',$8)`, rate.id, tenant, env, rate.amount, planID, rate.start, rate.end, rate.parent)
	}
	manual, latest := types.GenerateUUIDWithPrefix("subs"), types.GenerateUUIDWithPrefix("subs")
	for id, mode := range map[string]types.SubscriptionPricingMode{manual: types.SubscriptionPricingManual, latest: types.SubscriptionPricingLatest} {
		fixture.exec(t, ctx, `INSERT INTO subscriptions (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,plan_id,currency,billing_anchor,start_date,current_period_start,current_period_end,billing_cadence,billing_period,billing_period_count,subscription_status,subscription_type,pricing_mode)
 VALUES ($1,$2,$3,'published',now(),now(),'cust_x',$4,'usd',$5,$5,$5,$6,'RECURRING','MONTHLY',1,'active','standalone',$7)`, id, tenant, env, planID, start, end, mode)
	}
	fixture.exec(t, ctx, `INSERT INTO subscription_line_items (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,price_id,quantity,currency,billing_period,subscription_id) VALUES ($1,$2,$3,'published',now(),now(),'cust_x',$4,3,'usd','MONTHLY',$5)`, types.GenerateUUIDWithPrefix("subsli"), tenant, env, old, manual)
	fixture.sr = NewSubscriptionRepository(client, log, nil)
	fixture.lr = NewSubscriptionLineItemRepository(client, log)
	fixture.planID, fixture.manual, fixture.latest = planID, manual, latest
	fixture.old, fixture.newID = old, newID
	fixture.start, fixture.end = start, end
	return fixture, ctx
}

func TestPlanPricingReadAndSyncIsolation(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*planPricingFixture, *testing.T, context.Context)
	}{
		{"projection and isolation", (*planPricingFixture).projection},
		{"mixed pagination", (*planPricingFixture).pagination},
		{"price filter and single subscription pages", (*planPricingFixture).filters},
		{"bounded search", (*planPricingFixture).limits},
		{"price and meter eligibility before limit", (*planPricingFixture).rateOwners},
		{"grant eligibility by plan and add-on", (*planPricingFixture).grantOwners},
		{"sync maintains both modes", (*planPricingFixture).sync},
		{"stored sync rows stay out of Latest reads", (*planPricingFixture).hiddenLines},
		{"signup fee leaves active charges but stays in history", (*planPricingFixture).signupFee},
		{"price end becomes visible outside the transaction only after commit", (*planPricingFixture).cache},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, ctx := newPlanPricingFixture(t)
			tc.run(fixture, t, ctx)
		})
	}
}

func (p *planPricingFixture) projection(t *testing.T, ctx context.Context) {
	_, lines, err := p.sr.GetWithLineItems(ctx, p.latest)
	require.NoError(t, err)
	require.Len(t, lines, 2)
	require.Equal(t, p.latest, subscription.ProjectedLineItemOwnerID(lines[0].ID))
	require.Equal(t, p.old, lines[0].PriceID)
	require.True(t, lines[0].EndDate.Equal(p.end))
	require.True(t, lines[1].StartDate.Equal(p.end))
	item, err := p.lr.Get(ctx, lines[0].ID)
	require.NoError(t, err)
	require.Equal(t, p.old, item.PriceID)
	_, err = p.lr.Get(types.SetEnvironmentID(ctx, "another"), item.ID)
	require.Error(t, err)
	_, err = p.lr.Get(types.SetTenantID(ctx, "another"), item.ID)
	require.Error(t, err)
	sf := types.NewNoLimitSubscriptionFilter()
	sf.PlanID = p.planID
	sf.WithLineItems = true
	subs, err := p.sr.List(ctx, sf)
	require.NoError(t, err)
	require.Len(t, subs, 2)
	for _, owner := range subs {
		require.Len(t, owner.LineItems, map[string]int{p.manual: 1, p.latest: 2}[owner.ID])
	}

	missingEnv := types.SetEnvironmentID(ctx, "")
	subs, err = p.sr.List(missingEnv, sf)
	require.NoError(t, err)
	require.Empty(t, subs)
	count, err := p.sr.Count(missingEnv, sf)
	require.NoError(t, err)
	require.Zero(t, count)
}

func (p *planPricingFixture) pagination(t *testing.T, ctx context.Context) {
	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{p.manual, p.latest}
	all, err := p.lr.List(ctx, f)
	require.NoError(t, err)
	require.Len(t, all, 3)
	count, err := p.lr.Count(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 3, count)
	f.Filters = []*types.FilterCondition{{
		Field: new("price_id"), Operator: new(types.EQUAL), DataType: new(types.DataTypeString),
		Value: &types.Value{String: &p.old},
	}}
	f.QueryFilter.Sort = new("quantity")
	f.QueryFilter.Order = new("asc")
	f.Limit, f.Offset = new(1), new(0)
	page, total, err := p.lr.ListWithCount(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, p.latest, page[0].SubscriptionID)
	f.Offset = new(1)
	page, err = p.lr.List(ctx, f)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, p.manual, page[0].SubscriptionID)
	count, err = p.lr.Count(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 2, count)
}

func (p *planPricingFixture) filters(t *testing.T, ctx context.Context) {
	search := types.NewSubscriptionLineItemFilter()
	search.PriceIDs = []string{p.old}
	page, total, err := p.lr.ListWithCount(ctx, search)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, total)
	search.PriceIDs = []string{"missing"}
	page, total, err = p.lr.ListWithCount(ctx, search)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, page)

	// A scoped Latest search has exactly one source even when no price matches.
	storedReads := 0
	p.client.Reader(ctx).SubscriptionLineItem.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			storedReads++
			return next.Query(ctx, query)
		})
	}))
	search.SubscriptionIDs = []string{p.latest}
	page, total, err = p.lr.ListWithCount(ctx, search)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, page)
	require.Zero(t, storedReads)

	search.PriceIDs = nil
	search.Offset, search.Limit = new(1), new(1)
	page, total, err = p.lr.ListWithCount(ctx, search)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.NotNil(t, page[0].Price)
	require.Zero(t, storedReads)
}

func (p *planPricingFixture) limits(t *testing.T, ctx context.Context) {
	prefix := types.GenerateUUIDWithPrefix("subs")
	p.exec(t, ctx, `INSERT INTO subscriptions (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,plan_id,currency,billing_anchor,start_date,current_period_start,current_period_end,billing_cadence,billing_period,subscription_status,subscription_type,pricing_mode)
 SELECT $1 || lpad(n::text,3,'0'),$2,$3,'published',now(),now(),'cust_bulk',$4,'usd',$5,$5,$5,$6,'RECURRING','MONTHLY','active','standalone','latest'
 FROM generate_series(1,500) AS n`, prefix[:len(prefix)-3], p.tenant, p.env, p.planID, p.start, p.end)

	search := types.NewSubscriptionLineItemFilter()
	search.Limit = new(1)
	search.BillingPeriods = []string{string(types.BILLING_PERIOD_QUARTER)}
	empty, err := p.lr.List(ctx, search)
	require.NoError(t, err)
	require.Empty(t, empty)
	search.BillingPeriods = []string{string(types.BILLING_PERIOD_ONETIME)}
	_, err = p.lr.List(ctx, search)
	require.True(t, ierr.IsValidation(err), "expected validation error, got %v", err)
	_, err = p.lr.Count(ctx, search)
	require.True(t, ierr.IsValidation(err), "expected validation error, got %v", err)
	search.BillingPeriods = nil
	search.CustomerIDs = []string{"cust_bulk"}
	total, err := p.lr.Count(ctx, search)
	require.NoError(t, err)
	require.Equal(t, 1000, total)

	batch := types.NewNoLimitSubscriptionLineItemFilter()
	batch.PriceIDs = []string{p.old}
	batch.CustomerIDs = []string{"cust_bulk"}
	bulk, err := p.lr.List(ctx, batch)
	require.NoError(t, err)
	require.Len(t, bulk, 500)
	batch.CustomerIDs = nil
	batch.SubscriptionIDs = []string{p.latest}
	single, err := p.lr.List(ctx, batch)
	require.NoError(t, err)
	require.Len(t, single, 1)

	bySubscription := types.NewSubscriptionLineItemFilter()
	byLine := types.NewSubscriptionLineItemFilter()
	for _, item := range bulk {
		bySubscription.SubscriptionIDs = append(bySubscription.SubscriptionIDs, item.SubscriptionID)
		byLine.SubscriptionLineItemIDs = append(byLine.SubscriptionLineItemIDs, item.ID)
	}
	bySubscription.Limit = new(1)
	page, total, err := p.lr.ListWithCount(ctx, bySubscription)
	require.NoError(t, err)
	require.Equal(t, 1000, total)
	require.Len(t, page, 1)
	require.NotNil(t, page[0].Price)

	bySubscription.SubscriptionIDs = append(bySubscription.SubscriptionIDs, p.manual)
	_, total, err = p.lr.ListWithCount(ctx, bySubscription)
	require.NoError(t, err)
	require.Equal(t, 1001, total)

	bySubscription.SubscriptionIDs = append(bySubscription.SubscriptionIDs, p.latest)
	byLine.SubscriptionLineItemIDs = append(byLine.SubscriptionLineItemIDs, single[0].ID)
	for name, filter := range map[string]*types.SubscriptionLineItemFilter{
		"subscription IDs": bySubscription,
		"line item IDs":    byLine,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := p.lr.ListWithCount(ctx, filter)
			require.True(t, ierr.IsValidation(err), "expected validation error, got %v", err)
		})
	}
}

func (p *planPricingFixture) rateOwners(t *testing.T, ctx context.Context) {
	rate, meter := types.GenerateUUIDWithPrefix("price"), types.GenerateUUIDWithPrefix("meter")
	fee := types.GenerateUUIDWithPrefix("price")
	p.exec(t, ctx, `INSERT INTO prices (id,tenant_id,environment_id,status,created_at,updated_at,amount,currency,type,billing_period,billing_period_count,billing_model,entity_type,entity_id,start_date,invoice_cadence,meter_id)
 VALUES ($1,$2,$3,'published',now(),now(),10,'USD','USAGE','MONTHLY',0,'FLAT_FEE','PLAN',$4,$5,'ARREAR',$6),
        ($7,$2,$3,'published',now(),now(),30,'USD','FIXED','ONETIME',1,'FLAT_FEE','PLAN',$4,$5,'ADVANCE',NULL)`,
		rate, p.tenant, p.env, p.planID, p.start, meter, fee)
	for _, group := range []struct {
		currency string
		period   types.BillingPeriod
		count    int
	}{
		{"eur", types.BILLING_PERIOD_MONTHLY, 1},
		{"usd", types.BILLING_PERIOD_QUARTER, 1},
		{"usd", types.BILLING_PERIOD_MONTHLY, 2},
	} {
		prefix := types.GenerateUUIDWithPrefix("subs")
		p.exec(t, ctx, `INSERT INTO subscriptions (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,plan_id,currency,billing_anchor,start_date,current_period_start,current_period_end,billing_cadence,billing_period,billing_period_count,subscription_status,subscription_type,pricing_mode)
 SELECT $1 || lpad(n::text,3,'0'),$2,$3,'published',now(),now(),'cust_bulk',$4,$5,$6,$6,$6,$7,'RECURRING',$8,$9,'active','standalone','latest'
 FROM generate_series(1,500) AS n`, prefix[:len(prefix)-3], p.tenant, p.env, p.planID, group.currency, p.start, p.end, group.period, group.count)
	}
	for _, tc := range []struct {
		name   string
		filter *types.SubscriptionLineItemFilter
	}{
		{"price", &types.SubscriptionLineItemFilter{PriceIDs: []string{rate}}},
		{"meter", &types.SubscriptionLineItemFilter{MeterIDs: []string{meter}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, total, err := p.lr.ListWithCount(ctx, tc.filter)
			require.NoError(t, err)
			require.Equal(t, 1, total)
			require.Len(t, page, 1)
			require.Equal(t, p.latest, page[0].SubscriptionID)
			require.Equal(t, rate, page[0].PriceID)
		})
	}

	t.Run("ARR product assignment includes stored and projected prices", func(t *testing.T) {
		ids, err := p.sr.ListIDsForARRScope(ctx, types.ARRComputeScopePrice, p.old, "", 10)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{p.manual, p.latest}, ids)

		ids, err = p.sr.ListIDsForARRScope(ctx, types.ARRComputeScopePrice, p.newID, "", 10)
		require.NoError(t, err)
		require.Equal(t, []string{p.latest}, ids)

		productID := types.GenerateUUIDWithPrefix("prod")
		for _, tc := range []struct {
			priceID string
			want    []string
		}{
			{p.newID, []string{p.latest}},
			{p.old, []string{p.manual, p.latest}},
		} {
			p.exec(t, ctx, `UPDATE prices SET product_id = $1 WHERE id = $2`, productID, tc.priceID)
			ids, err = p.sr.ListIDsForARRScope(ctx, types.ARRComputeScopeProduct, productID, "", 10)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, ids)
		}
	})

	t.Run("ARR excludes uncommitted usage from a Latest subscription", func(t *testing.T) {
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{p.latest}
		filter.PriceTypes = []types.PriceType{types.PRICE_TYPE_FIXED}
		filter.IncludeCommitted = true

		items, total, err := p.lr.ListWithCount(ctx, filter)
		require.NoError(t, err)
		require.Equal(t, 3, total)
		require.Len(t, items, total)
		for _, item := range items {
			require.Equal(t, types.PRICE_TYPE_FIXED, item.PriceType)
		}
	})

	// Setup fees match all USD cadences, so the same limit still applies.
	search := types.NewSubscriptionLineItemFilter()
	search.PriceIDs = []string{fee}
	_, err := p.lr.Count(ctx, search)
	require.True(t, ierr.IsValidation(err), "expected scope error, got %v", err)
}

func (p *planPricingFixture) sync(t *testing.T, ctx context.Context) {
	sync := NewPlanPriceSyncRepository(p.client, p.log)
	params := planpricesync.ListPlanLineItemsToCreateParams{PlanID: p.planID}
	last, err := sync.GetLastSubscriptionIDInBatch(ctx, params)
	require.NoError(t, err)
	require.Equal(t, max(p.manual, p.latest), *last)
	p.exec(t, ctx, `INSERT INTO prices (id,tenant_id,environment_id,status,created_at,updated_at,amount,currency,type,billing_period,billing_period_count,billing_model,entity_type,entity_id,start_date,invoice_cadence)
 VALUES ($1,$2,$3,'published',now(),now(),1,'usd','USAGE','MONTHLY',1,'FLAT_FEE','PLAN',$4,$5,'ARREAR')`, types.GenerateUUIDWithPrefix("price"), p.tenant, p.env, p.planID, p.start)
	missing, err := sync.ListPlanLineItemsToCreate(ctx, params)
	require.NoError(t, err)
	require.Len(t, missing, 2)
	require.ElementsMatch(t, []string{p.manual, p.latest}, []string{missing[0].SubscriptionID, missing[1].SubscriptionID})
	terminated, err := sync.TerminateExpiredPlanPricesLineItems(ctx, planpricesync.TerminateExpiredPlanPricesLineItemsParams{PlanID: p.planID})
	require.NoError(t, err)
	require.Zero(t, terminated)

	n, err := sync.CountUnsyncedSubscriptions(ctx, p.planID, 10)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	_, stale, err := sync.ListPlanLineItemsToCreateV2(ctx, planpricesync.ListPlanLineItemsToCreateV2Params{PlanID: p.planID, TargetSeq: 10})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{p.manual, p.latest}, stale)
	updated, err := sync.StampSubsAsSynced(ctx, planpricesync.StampSubsAsSyncedParams{SubIDs: []string{p.manual, p.latest}, TargetSeq: 10})
	require.NoError(t, err)
	require.Equal(t, 2, updated)

	// The sequence stamp leaves plan_version alone, so both subs are still behind v1 of either audience.
	v1 := &planversion.PlanVersion{PlanID: p.planID, Version: 1, Audience: types.PlanVersionAudienceEveryone, PriceSequence: 10}
	behind, err := sync.CountSubscriptionsBehindVersion(ctx, v1)
	require.NoError(t, err)
	require.EqualValues(t, 2, behind)

	// Both subs synced through 10, so a first version through 10 has nothing left to add or end.
	toCreate, behindIDs, err := sync.ListPlanVersionLineItemsToCreate(ctx, planpricesync.ListPlanVersionLineItemsToCreateParams{Version: v1})
	require.NoError(t, err)
	require.Empty(t, toCreate)
	require.ElementsMatch(t, []string{p.manual, p.latest}, behindIDs)
	versionEnded, err := sync.TerminatePlanVersionLineItems(ctx, planpricesync.TerminatePlanVersionLineItemsParams{Version: v1, SubIDs: behindIDs})
	require.NoError(t, err)
	require.Zero(t, versionEnded)

	published, err := sync.StampSubsAsPublished(ctx, planpricesync.StampSubsAsPublishedParams{Version: v1, SubIDs: behindIDs})
	require.NoError(t, err)
	require.Equal(t, 2, published)
	behind, err = sync.CountSubscriptionsBehindVersion(ctx, v1)
	require.NoError(t, err)
	require.Zero(t, behind)
}

func (p *planPricingFixture) signupFee(t *testing.T, ctx context.Context) {
	p.exec(t, ctx, "UPDATE subscriptions SET created_at=$1 WHERE id=$2 AND tenant_id=$3 AND environment_id=$4", p.start.Add(500*time.Millisecond), p.latest, p.tenant, p.env)
	fee := types.GenerateUUIDWithPrefix("price")
	p.exec(t, ctx, `INSERT INTO prices (id,tenant_id,environment_id,status,created_at,updated_at,amount,currency,type,billing_period,billing_period_count,billing_model,entity_type,entity_id,start_date,invoice_cadence)
 VALUES ($1,$2,$3,'published',now(),now(),25,'usd','FIXED','ONETIME',1,'FLAT_FEE','PLAN',$4,$5,'ADVANCE')`, fee, p.tenant, p.env, p.planID, p.start.Add(100*time.Millisecond))
	_, opening, err := p.sr.GetWithLineItems(ctx, p.latest)
	require.NoError(t, err)
	var reference string
	for _, line := range opening {
		if line.PriceID == fee {
			reference = line.ID
		}
	}
	require.NotEmpty(t, reference)
	p.exec(t, ctx, "UPDATE subscriptions SET current_period_start=$1 WHERE id=$2 AND tenant_id=$3 AND environment_id=$4", p.end, p.latest, p.tenant, p.env)
	_, renewed, err := p.sr.GetWithLineItems(ctx, p.latest)
	require.NoError(t, err)
	require.Len(t, renewed, 1)
	require.Equal(t, p.newID, renewed[0].PriceID)
	historical, err := p.lr.Get(ctx, reference)
	require.NoError(t, err)
	require.Equal(t, fee, historical.PriceID)
}

func (p *planPricingFixture) cache(t *testing.T, ctx context.Context) {
	prices := NewPriceRepository(p.client, p.log, newFakeRedisCache())
	current, err := prices.Get(ctx, p.newID)
	require.NoError(t, err)
	require.Nil(t, current.EndDate)

	err = p.client.WithTx(ctx, func(txCtx context.Context) error {
		ended := *current
		ended.EndDate = &p.end
		if err := prices.Update(txCtx, &ended, true); err != nil {
			return err
		}
		inside, err := prices.Get(txCtx, p.newID)
		require.NoError(t, err)
		require.NotNil(t, inside.EndDate)
		require.True(t, inside.EndDate.Equal(p.end))
		batch, err := prices.ListByIDs(txCtx, []string{p.newID})
		require.NoError(t, err)
		require.Len(t, batch, 1)
		require.NotNil(t, batch[0].EndDate)
		require.True(t, batch[0].EndDate.Equal(p.end))
		outside, err := prices.Get(ctx, p.newID)
		require.NoError(t, err)
		require.Nil(t, outside.EndDate)
		return nil
	})
	require.NoError(t, err)
	committed, err := prices.Get(ctx, p.newID)
	require.NoError(t, err)
	require.NotNil(t, committed.EndDate)
	require.True(t, committed.EndDate.Equal(p.end))
}

func (p *planPricingFixture) hiddenLines(t *testing.T, ctx context.Context) {
	id := types.GenerateUUIDWithPrefix("subsli")
	p.exec(t, ctx, `INSERT INTO subscription_line_items (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,price_id,quantity,currency,billing_period,subscription_id)
 VALUES ($1,$2,$3,'published',now(),now(),'cust_x',$4,1,'usd','MONTHLY',$5)`, id, p.tenant, p.env, p.old, p.latest)
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{p.latest, p.manual}
	items, total, err := p.lr.ListWithCount(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Len(t, items, 3)
	for _, item := range items {
		require.NotEqual(t, id, item.ID)
	}
	filter.SubscriptionLineItemIDs = []string{id}
	count, err := p.lr.Count(ctx, filter)
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = p.lr.Get(ctx, id)
	require.True(t, ierr.IsNotFound(err), "%v", err)
	_, err = p.lr.GetForUpdate(ctx, id)
	require.True(t, ierr.IsNotFound(err), "%v", err)
}

func (p *planPricingFixture) grantOwners(t *testing.T, ctx context.Context) {
	otherTenant, otherEnv := types.GenerateUUID(), types.GenerateUUID()
	addonID := types.GenerateUUID()
	t.Cleanup(func() {
		for _, table := range []string{"entitlements", "addon_associations"} {
			p.exec(t, context.WithoutCancel(ctx), "DELETE FROM "+table+" WHERE tenant_id IN ($1,$2) AND environment_id IN ($3,$4) AND entity_id IN ($5,$6)",
				p.tenant, otherTenant, p.env, otherEnv, p.latest, p.manual)
		}
	})

	grant := func(tenant, env, subscriptionID, scope, status string) {
		p.exec(t, ctx, `INSERT INTO entitlements
			(id,tenant_id,environment_id,created_at,updated_at,entity_type,entity_id,grant_scope,status,end_date)
			VALUES ($1,$2,$3,now(),now(),'SUBSCRIPTION',$4,$5,$6,$7)`,
			types.GenerateUUID(), tenant, env, subscriptionID, scope, status, p.start.AddDate(0, 0, 5))
	}

	// An allowance earned earlier in a covered cycle still counts.
	grant(p.tenant, p.env, p.latest, "subscription", "published")
	grant(otherTenant, p.env, p.manual, "subscription", "published")
	grant(p.tenant, otherEnv, p.manual, "subscription", "published")
	grant(p.tenant, p.env, p.manual, "subscription", "archived")
	grant(p.tenant, p.env, p.manual, "feature", "published")

	filter := types.NewNoLimitSubscriptionFilter()
	filter.HasSubscriptionGrant = true
	filter.PlanID = p.planID
	subs, err := p.sr.List(ctx, filter)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	require.Equal(t, p.latest, subs[0].ID)

	grant(p.tenant, p.env, p.manual, "subscription", "published")
	attach := func(tenant, env, subscriptionID, status string) {
		p.exec(t, ctx, `INSERT INTO addon_associations
			(id,tenant_id,environment_id,created_at,updated_at,entity_type,entity_id,addon_id,status)
			VALUES ($1,$2,$3,now(),now(),'subscription',$4,$5,$6)`,
			types.GenerateUUID(), tenant, env, subscriptionID, addonID, status)
	}
	attach(p.tenant, p.env, p.manual, "published")
	attach(otherTenant, p.env, p.latest, "published")
	attach(p.tenant, otherEnv, p.latest, "published")
	attach(p.tenant, p.env, p.latest, "archived")

	filter.PlanID = ""
	filter.AddonID = addonID
	subs, err = p.sr.List(ctx, filter)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	require.Equal(t, p.manual, subs[0].ID)

	filter.AddonID = types.GenerateUUID()
	count, err := p.sr.Count(ctx, filter)
	require.NoError(t, err)
	require.Zero(t, count)
}
