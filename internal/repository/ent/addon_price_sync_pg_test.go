//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/addonpricesync"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// Run with:
//
//	go test -tags pgintegration ./internal/repository/ent -run TestTerminateEndedAddonLineItems
func TestTerminateEndedAddonLineItems(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("aps")
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID), "user_test")
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	addonID := "addon_" + runID
	subID := "subs_" + runID
	db := client.Writer(ctx)
	exec := func(q string, args ...any) {
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}

	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	priceEnd := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)
	later := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	exec(`INSERT INTO subscriptions (id, tenant_id, environment_id, status, created_at, updated_at, customer_id, plan_id,
	        currency, billing_anchor, start_date, current_period_start, current_period_end, billing_cadence, billing_period)
	      VALUES ($1, $2, $3, 'published', now(), now(), 'cust_x', 'plan_x', 'usd', $4, $4, $4, $4, 'RECURRING', 'MONTHLY')`,
		subID, tenantID, envID, start)
	exec(`INSERT INTO prices (id, tenant_id, environment_id, status, created_at, updated_at, amount, currency, type,
	        billing_period, billing_period_count, billing_model, entity_type, entity_id, start_date, end_date, sequence)
	      VALUES ($1, $2, $3, 'published', now(), now(), 1, 'usd', 'USAGE', 'MONTHLY', 1, 'FLAT_FEE', 'ADDON', $4, $5, $6, 2)`,
		"price_ended"+runID, tenantID, envID, addonID, start, priceEnd)

	// The subscription's marked-up copy of the ended addon price, and a hand-typed override of it.
	for _, cp := range []struct {
		id     string
		source any
	}{{"copy", "price_ended" + runID}, {"override", nil}} {
		exec(`INSERT INTO prices (id, tenant_id, environment_id, status, created_at, updated_at, amount, currency, type,
		        billing_period, billing_period_count, billing_model, entity_type, entity_id, parent_price_id,
		        overridden_price_id, override_source, start_date, sequence)
		      VALUES ($1, $2, $3, 'published', now(), now(), 1.25, 'usd', 'USAGE', 'MONTHLY', 1, 'FLAT_FEE', 'SUBSCRIPTION', $4, $5, $6, $7, $8, 0)`,
			"price_"+cp.id+runID, tenantID, envID, subID, "price_ended"+runID, cp.source, overrideSourceOf(cp.source), start)
	}

	// An active association and one cancelled at period end, which outlives the ended price.
	for _, aa := range []struct {
		id  string
		end *time.Time
	}{{"active", nil}, {"cancelled", &later}} {
		exec(`INSERT INTO addon_associations (id, tenant_id, environment_id, status, created_at, updated_at, entity_id,
		        entity_type, addon_id, start_date, end_date, addon_status)
		      VALUES ($1, $2, $3, 'published', now(), now(), $4, 'subscription', $5, $6, $7, 'active')`,
			"aa_"+aa.id+runID, tenantID, envID, subID, addonID, start, aa.end)
	}

	for _, li := range []struct {
		id, priceID, association string
		end                      *time.Time
	}{
		{"open", "copy", "active", nil},
		{"bounded", "copy", "active", &later},
		{"cancelled", "copy", "cancelled", &later},
		{"override", "override", "active", nil},
	} {
		exec(`INSERT INTO subscription_line_items (id, tenant_id, environment_id, status, created_at, updated_at,
		        customer_id, entity_id, entity_type, price_id, quantity, currency, billing_period, start_date, end_date,
		        subscription_id, addon_association_id)
		      VALUES ($1, $2, $3, 'published', now(), now(), 'cust_x', $4, 'addon', $5, 0, 'usd', 'MONTHLY', $6, $7, $8, $9)`,
			"subsli_"+li.id+runID, tenantID, envID, addonID, "price_"+li.priceID+runID, start, li.end, subID,
			"aa_"+li.association+runID)
	}

	repo := NewAddonPriceSyncRepository(client, log)
	n, err := repo.TerminateEndedAddonLineItems(ctx, addonpricesync.TerminateEndedAddonLineItemsParams{
		AddonID:        addonID,
		AssociationIDs: []string{"aa_active" + runID, "aa_cancelled" + runID},
	})
	require.NoError(t, err)
	require.Equal(t, 2, n)

	endDates := map[string]*time.Time{}
	rows, err := db.QueryContext(ctx, `SELECT id, end_date FROM subscription_line_items WHERE tenant_id = $1 AND environment_id = $2`, tenantID, envID)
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
	require.WithinDuration(t, priceEnd, *ended("open"), 0, "a marked-up copy's open line ends with its addon price")
	require.WithinDuration(t, priceEnd, *ended("cancelled"), 0, "a cancelled association's copy line is shortened")
	require.WithinDuration(t, later, *ended("bounded"), 0, "an active association's bounded line is left alone")
	require.Nil(t, ended("override"), "a hand-typed override's line is left alone")
}
