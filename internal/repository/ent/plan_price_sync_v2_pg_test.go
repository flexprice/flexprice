//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// Run with:
//
//	go test -tags pgintegration ./internal/repository/ent -run TestTerminatePlanPricesLineItemsV2
func TestTerminatePlanPricesLineItemsV2(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("pps")
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID), "user_test")
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	planID := "plan_" + runID
	db := client.Writer(ctx)
	exec := func(q string, args ...any) {
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}

	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	oldEnd := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	newEnd := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)

	// Ended long ago (seq 5), ended recently (seq 12), still live (seq 11), and a fixed price ended recently (seq 13).
	for _, p := range []struct {
		id        string
		seq       int64
		end       *time.Time
		priceType types.PriceType
	}{
		{"old", 5, &oldEnd, types.PRICE_TYPE_USAGE},
		{"new", 12, &newEnd, types.PRICE_TYPE_USAGE},
		{"live", 11, nil, types.PRICE_TYPE_USAGE},
		{"fixed", 13, &newEnd, types.PRICE_TYPE_FIXED},
	} {
		exec(`INSERT INTO prices (id, tenant_id, environment_id, status, created_at, updated_at, amount, currency, type,
		        billing_period, billing_period_count, billing_model, entity_type, entity_id, start_date, end_date, sequence)
		      VALUES ($1, $2, $3, 'published', now(), now(), 1, 'usd', $8, 'MONTHLY', 1, 'FLAT_FEE', 'PLAN', $4, $5, $6, $7)`,
			"price_"+p.id+runID, tenantID, envID, planID, start, p.end, p.seq, string(p.priceType))
	}

	// subA was last stamped at 10, so it already saw "old" ended; subB (at 3) saw neither.
	for _, s := range []struct {
		id  string
		seq int64
	}{{"a", 10}, {"b", 3}} {
		exec(`INSERT INTO subscriptions (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, plan_id,
		        currency, billing_anchor, start_date, current_period_start, current_period_end, billing_cadence,
		        billing_period, synced_price_sequence)
		      VALUES ($1, $2, $3, 'published', now(), now(), 'cust_x', $4, 'usd', $5, $5, $5, $5, 'RECURRING', 'MONTHLY', $6)`,
			"subs_"+s.id+runID, tenantID, envID, planID, start, s.seq)
		for _, p := range []string{"old", "new", "live", "fixed"} {
			exec(`INSERT INTO subscription_line_items (id, tenant_id, environment_id, status, created_at, updated_at,
			        customer_id, entity_id, entity_type, price_id, quantity, currency, billing_period, start_date, subscription_id)
			      VALUES ($1, $2, $3, 'published', now(), now(), 'cust_x', $4, 'plan', $5, 0, 'usd', 'MONTHLY', $6, $7)`,
				"subsli_"+s.id+p+runID, tenantID, envID, planID, "price_"+p+runID, start, "subs_"+s.id+runID)
		}
	}

	// subB also bills a marked-up copy of "new", a copy whose line already ends at a later subscription end,
	// and a hand-typed override of it.
	subEnd := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, cp := range []struct {
		id      string
		source  any
		lineEnd *time.Time
	}{{"copy", "price_new" + runID, nil}, {"boundedcopy", "price_new" + runID, &subEnd}, {"override", nil, nil}} {
		exec(`INSERT INTO prices (id, tenant_id, environment_id, status, created_at, updated_at, amount, currency, type,
		        billing_period, billing_period_count, billing_model, entity_type, entity_id, parent_price_id,
		        overridden_price_id, override_source, start_date, sequence)
		      VALUES ($1, $2, $3, 'published', now(), now(), 1, 'usd', 'USAGE', 'MONTHLY', 1, 'FLAT_FEE', 'SUBSCRIPTION', $4, $5, $6, $7, $8, 0)`,
			"price_"+cp.id+runID, tenantID, envID, "subs_b"+runID, "price_new"+runID, cp.source, overrideSourceOf(cp.source), start)
		exec(`INSERT INTO subscription_line_items (id, tenant_id, environment_id, status, created_at, updated_at,
		        customer_id, entity_id, entity_type, price_id, quantity, currency, billing_period, start_date, end_date,
		        subscription_id)
		      VALUES ($1, $2, $3, 'published', now(), now(), 'cust_x', $4, 'plan', $5, 0, 'usd', 'MONTHLY', $6, $8, $7)`,
			"subsli_b"+cp.id+runID, tenantID, envID, planID, "price_"+cp.id+runID, start, "subs_b"+runID, cp.lineEnd)
	}

	repo := NewPlanPriceSyncRepository(client, log)
	n, err := repo.TerminatePlanPricesLineItemsV2(ctx, planpricesync.TerminatePlanPricesLineItemsV2Params{
		PlanID: planID,
		SubIDs: []string{"subs_a" + runID, "subs_b" + runID},
	})
	require.NoError(t, err)
	require.Equal(t, 5, n)

	endDates := map[string]*time.Time{}
	rows, err := db.QueryContext(ctx, `SELECT id, end_date FROM subscription_line_items WHERE environment_id = $1`, envID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id string
		var end *time.Time
		require.NoError(t, rows.Scan(&id, &end))
		endDates[id] = end
	}
	require.NoError(t, rows.Err())

	ended := func(id string) *time.Time { return endDates["subsli_"+id+runID] }
	require.Nil(t, ended("aold"), "price ended before subA's synced sequence is not re-applied")
	require.WithinDuration(t, newEnd, *ended("anew"), 0)
	require.Nil(t, ended("alive"))
	require.WithinDuration(t, oldEnd, *ended("bold"), 0)
	require.WithinDuration(t, newEnd, *ended("bnew"), 0)
	require.Nil(t, ended("blive"))
	require.WithinDuration(t, newEnd, *ended("bcopy"), 0, "a marked-up copy's line ends with its plan price")
	require.WithinDuration(t, newEnd, *ended("bboundedcopy"), 0, "a copy's line bounded by a later sub end is shortened")
	require.Nil(t, ended("boverride"), "a hand-typed override's line is left alone")
	require.Nil(t, ended("afixed"), "fixed prices stay on existing subs")
	require.Nil(t, ended("bfixed"), "fixed prices stay on existing subs")
}

// overrideSourceOf is MARKUP for a marked-up copy (one with a source) and null for a hand-typed override.
func overrideSourceOf(source any) any {
	if source == nil {
		return nil
	}
	return string(types.PriceOverrideSourceMarkup)
}
