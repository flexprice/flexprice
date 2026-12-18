//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestPlanPricingReadAndSyncIsolation(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	tenant, env := types.DefaultTenantID, "env_"+types.GenerateUUID()
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(t.Context(), tenant), env), "user_test")
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := client.Writer(ctx).ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}
	planID := "plan_" + types.GenerateUUID()
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mid, end := start.AddDate(0, 0, 15), start.AddDate(0, 1, 0)
	exec("INSERT INTO plans (id, tenant_id, environment_id, status, created_at, updated_at, name) VALUES ($1,$2,$3,'published',now(),now(),'Growth')", planID, tenant, env)
	old, newID := types.GenerateUUIDWithPrefix("price"), types.GenerateUUIDWithPrefix("price")
	for _, rate := range []struct {
		id     string
		amount int
		start  time.Time
		end    *time.Time
		parent *string
	}{{old, 100, start, &mid, nil}, {newID, 160, mid, nil, &old}} {
		exec(`INSERT INTO prices (id,tenant_id,environment_id,status,created_at,updated_at,amount,currency,type,billing_period,billing_period_count,billing_model,entity_type,entity_id,start_date,end_date,invoice_cadence,parent_price_id)
 VALUES ($1,$2,$3,'published',now(),now(),$4,'usd','FIXED','MONTHLY',1,'FLAT_FEE','PLAN',$5,$6,$7,'ADVANCE',$8)`, rate.id, tenant, env, rate.amount, planID, rate.start, rate.end, rate.parent)
	}
	manual, latest := types.GenerateUUIDWithPrefix("subs"), types.GenerateUUIDWithPrefix("subs")
	for id, mode := range map[string]string{manual: "manual", latest: "latest"} {
		exec(`INSERT INTO subscriptions (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,plan_id,currency,billing_anchor,start_date,current_period_start,current_period_end,billing_cadence,billing_period,subscription_status,subscription_type,pricing_mode)
 VALUES ($1,$2,$3,'published',now(),now(),'cust_x',$4,'usd',$5,$5,$5,$6,'RECURRING','MONTHLY','active','standalone',$7)`, id, tenant, env, planID, start, end, mode)
	}
	exec(`INSERT INTO subscription_line_items (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,price_id,quantity,currency,billing_period,subscription_id) VALUES ($1,$2,$3,'published',now(),now(),'cust_x',$4,3,'usd','MONTHLY',$5)`, types.GenerateUUIDWithPrefix("subsli"), tenant, env, old, manual)
	sr := NewSubscriptionRepository(client, log, nil)
	lr := NewSubscriptionLineItemRepository(client, log)
	_, lines, err := sr.GetWithLineItems(ctx, latest)
	require.NoError(t, err)
	require.Len(t, lines, 2)
	require.Equal(t, latest, subscription.PlanLineOwner(lines[0].ID))
	require.Equal(t, old, lines[0].PriceID)
	require.True(t, lines[0].EndDate.Equal(end))
	require.True(t, lines[1].StartDate.Equal(end))
	item, err := lr.Get(ctx, lines[0].ID)
	require.NoError(t, err)
	require.Equal(t, old, item.PriceID)
	_, err = lr.Get(types.SetEnvironmentID(ctx, "another"), item.ID)
	require.Error(t, err)
	_, err = lr.Get(types.SetTenantID(ctx, "another"), item.ID)
	require.Error(t, err)
	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{manual, latest}
	all, err := lr.List(ctx, f)
	require.NoError(t, err)
	require.Len(t, all, 3)
	count, err := lr.Count(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 3, count)
	f.Filters = []*types.FilterCondition{{
		Field: new("price_id"), Operator: new(types.EQUAL), DataType: new(types.DataTypeString),
		Value: &types.Value{String: &old},
	}}
	f.QueryFilter.Sort = new("quantity")
	f.QueryFilter.Order = new("asc")
	f.Limit, f.Offset = new(1), new(0)
	page, total, err := lr.ListWithCount(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, latest, page[0].SubscriptionID)
	f.Offset = new(1)
	page, err = lr.List(ctx, f)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, manual, page[0].SubscriptionID)
	count, err = lr.Count(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	t.Run("price filter and single subscription pages", func(t *testing.T) {
		search := types.NewSubscriptionLineItemFilter()
		search.PriceIDs = []string{old}
		page, total, err := lr.ListWithCount(ctx, search)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.Len(t, page, total)
		search.PriceIDs = []string{"missing"}
		page, total, err = lr.ListWithCount(ctx, search)
		require.NoError(t, err)
		require.Zero(t, total)
		require.Empty(t, page)

		search.PriceIDs = nil
		search.SubscriptionIDs = []string{latest}
		search.Offset, search.Limit = new(1), new(1)
		page, total, err = lr.ListWithCount(ctx, search)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.Len(t, page, 1)
		require.NotNil(t, page[0].Price)
	})

	t.Run("bounded search", func(t *testing.T) {
		prefix := types.GenerateUUIDWithPrefix("subs")
		exec(`INSERT INTO subscriptions (id,tenant_id,environment_id,status,created_at,updated_at,customer_id,plan_id,currency,billing_anchor,start_date,current_period_start,current_period_end,billing_cadence,billing_period,subscription_status,subscription_type,pricing_mode)
 SELECT $1 || lpad(n::text,3,'0'),$2,$3,'published',now(),now(),'cust_bulk',$4,'usd',$5,$5,$5,$6,'RECURRING','MONTHLY','active','standalone','latest'
 FROM generate_series(1,500) AS n`, prefix[:len(prefix)-3], tenant, env, planID, start, end)
		t.Cleanup(func() {
			exec("DELETE FROM subscriptions WHERE tenant_id=$1 AND environment_id=$2 AND customer_id='cust_bulk'", tenant, env)
		})

		search := types.NewSubscriptionLineItemFilter()
		search.Limit = new(1)
		search.BillingPeriods = []string{string(types.BILLING_PERIOD_QUARTER)}
		empty, err := lr.List(ctx, search)
		require.NoError(t, err)
		require.Empty(t, empty)
		search.BillingPeriods = []string{string(types.BILLING_PERIOD_ONETIME)}
		_, err = lr.List(ctx, search)
		require.True(t, ierr.IsValidation(err), "expected validation error, got %v", err)
		_, err = lr.Count(ctx, search)
		require.True(t, ierr.IsValidation(err), "expected validation error, got %v", err)
		search.BillingPeriods = nil
		search.CustomerIDs = []string{"cust_bulk"}
		total, err := lr.Count(ctx, search)
		require.NoError(t, err)
		require.Equal(t, 1000, total)
	})

	sf := types.NewNoLimitSubscriptionFilter()
	sf.PlanID = planID
	sf.WithLineItems = true
	subs, err := sr.List(ctx, sf)
	require.NoError(t, err)
	require.Len(t, subs, 2)
	for _, owner := range subs {
		require.Len(t, owner.LineItems, map[string]int{manual: 1, latest: 2}[owner.ID])
	}
	sync := NewPlanPriceSyncRepository(client, log)
	n, err := sync.CountUnsyncedSubscriptions(ctx, planID, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, stale, err := sync.ListPlanLineItemsToCreateV2(ctx, planpricesync.ListPlanLineItemsToCreateV2Params{PlanID: planID, TargetSeq: 10})
	require.NoError(t, err)
	require.Equal(t, []string{manual}, stale)
	updated, err := sync.StampSubsAsSynced(ctx, planpricesync.StampSubsAsSyncedParams{SubIDs: []string{manual, latest}, TargetSeq: 10})
	require.NoError(t, err)
	require.Equal(t, 1, updated)

	t.Run("signup fee leaves active charges but stays in history", func(t *testing.T) {
		fee := types.GenerateUUIDWithPrefix("price")
		exec(`INSERT INTO prices (id,tenant_id,environment_id,status,created_at,updated_at,amount,currency,type,billing_period,billing_period_count,billing_model,entity_type,entity_id,start_date,invoice_cadence)
 VALUES ($1,$2,$3,'published',now(),now(),25,'usd','FIXED','ONETIME',1,'FLAT_FEE','PLAN',$4,$5,'ADVANCE')`, fee, tenant, env, planID, start)
		_, opening, err := sr.GetWithLineItems(ctx, latest)
		require.NoError(t, err)
		var reference string
		for _, line := range opening {
			if line.PriceID == fee {
				reference = line.ID
			}
		}
		require.NotEmpty(t, reference)
		exec("UPDATE subscriptions SET current_period_start=$1 WHERE id=$2 AND tenant_id=$3 AND environment_id=$4", end, latest, tenant, env)
		_, renewed, err := sr.GetWithLineItems(ctx, latest)
		require.NoError(t, err)
		require.Len(t, renewed, 1)
		require.Equal(t, newID, renewed[0].PriceID)
		historical, err := lr.Get(ctx, reference)
		require.NoError(t, err)
		require.Equal(t, fee, historical.PriceID)
	})

	t.Run("price end becomes visible outside the transaction only after commit", func(t *testing.T) {
		prices := NewPriceRepository(client, log, newFakeRedisCache())
		current, err := prices.Get(ctx, newID)
		require.NoError(t, err)
		require.Nil(t, current.EndDate)

		err = client.WithTx(ctx, func(txCtx context.Context) error {
			ended := *current
			ended.EndDate = &end
			if err := prices.Update(txCtx, &ended, true); err != nil {
				return err
			}
			inside, err := prices.Get(txCtx, newID)
			require.NoError(t, err)
			require.NotNil(t, inside.EndDate)
			require.True(t, inside.EndDate.Equal(end))
			batch, err := prices.ListByIDs(txCtx, []string{newID})
			require.NoError(t, err)
			require.Len(t, batch, 1)
			require.NotNil(t, batch[0].EndDate)
			require.True(t, batch[0].EndDate.Equal(end))
			outside, err := prices.Get(ctx, newID)
			require.NoError(t, err)
			require.Nil(t, outside.EndDate)
			return nil
		})
		require.NoError(t, err)
		committed, err := prices.Get(ctx, newID)
		require.NoError(t, err)
		require.NotNil(t, committed.EndDate)
		require.True(t, committed.EndDate.Equal(end))
	})
}
