//go:build pgintegration

package contract

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Run with:
//
//	go test -tags pgintegration ./internal/repository/contract -run TestContractProductFilter
func TestContractProductFilter(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("cpf")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_"+runID)
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	otherEnv, otherTenant := "env_other_"+runID, "tenant_other_"+runID
	db := client.Writer(ctx)
	exec := func(q string, args ...any) {
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}

	p1, p2 := "prod_1"+runID, "prod_2"+runID
	id := func(name string) string { return name + "_" + runID }

	for _, c := range []struct{ name, tenant, env, contractStatus string }{
		{"two_obligations", tenantID, envID, "active"},
		{"ended", tenantID, envID, "ended"},
		{"second_product", tenantID, envID, "active"},
		{"archived_obligation", tenantID, envID, "active"},
		{"no_obligation", tenantID, envID, "active"},
		{"other_env", tenantID, otherEnv, "active"},
		{"other_tenant", otherTenant, envID, "active"},
	} {
		exec(`INSERT INTO contracts (id, tenant_id, environment_id, status, created_at, updated_at, contract_status)
		      VALUES ($1, $2, $3, 'published', now(), now(), $4)`, id(c.name), c.tenant, c.env, c.contractStatus)
	}

	for i, o := range []struct{ contract, tenant, env, status, product string }{
		{"two_obligations", tenantID, envID, "published", p1},
		{"two_obligations", tenantID, envID, "published", p1},
		{"ended", tenantID, envID, "published", p1},
		{"second_product", tenantID, envID, "published", p2},
		{"second_product", tenantID, envID, "published", ""},
		{"archived_obligation", tenantID, envID, "archived", p1},
		{"other_env", tenantID, otherEnv, "published", p1},
		{"other_tenant", otherTenant, envID, "published", p1},
		// An obligation of another environment must not pull in this environment's contract.
		{"no_obligation", tenantID, otherEnv, "published", p1},
	} {
		exec(`INSERT INTO performance_obligations (id, tenant_id, environment_id, status, created_at, updated_at, contract_id,
		        name, recognition_method, amortization_method, service_start, pob_status, product_id, allocated_amount)
		      VALUES ($1, $2, $3, $4, now(), now(), $5, 'obligation', 'ratable', 'daily', now(), 'active', NULLIF($6, ''), 100)`,
			id("pob")+string(rune('a'+i)), o.tenant, o.env, o.status, id(o.contract), o.product)
	}

	for i, l := range []struct{ contract, lineStatus, assocStatus string }{
		{"two_obligations", "published", "published"},
		{"ended", "deleted", "published"},
		{"second_product", "published", "deleted"},
	} {
		subscriptionID := id("s_" + l.contract)
		exec(`INSERT INTO contract_associations (id, tenant_id, environment_id, status, created_at, updated_at, contract_id, entity_type, entity_id)
		      VALUES ($1, $2, $3, $6, now(), now(), $4, 'subscription', $5)`, id("assoc")+string(rune('a'+i)), tenantID, envID, id(l.contract), subscriptionID, l.assocStatus)
		exec(`INSERT INTO subscriptions (id, tenant_id, environment_id, created_at, updated_at, customer_id, plan_id, currency, billing_anchor, start_date,
		        current_period_start, current_period_end, billing_cadence, billing_period)
		      VALUES ($1, $2, $3, now(), now(), 'cust_1', 'plan_1', 'usd', now(), now(), now(), now(), 'RECURRING', 'MONTHLY')`, subscriptionID, tenantID, envID)
		exec(`INSERT INTO subscription_line_items (id, tenant_id, environment_id, status, created_at, updated_at, subscription_id, customer_id, price_id, quantity, currency, billing_period)
		      VALUES ($1, $2, $3, $4, now(), now(), $5, 'cust_1', $6, 1, 'usd', 'MONTHLY')`, id("sli")+string(rune('a'+i)), tenantID, envID, l.lineStatus, subscriptionID, id("p_"+l.contract))
	}

	t.Cleanup(func() {
		for _, table := range []string{"contracts", "performance_obligations", "contract_associations", "subscription_line_items", "subscriptions"} {
			_, _ = db.ExecContext(ctx, `DELETE FROM `+table+` WHERE environment_id IN ($1, $2) OR tenant_id = $3`, envID, otherEnv, otherTenant)
		}
	})

	repo := NewRepository(client, log)
	for _, tc := range []struct {
		name      string
		filter    Filter
		want      []string
		byProduct map[string]int
	}{
		{"two obligations on one product return the contract once, at any contract status",
			Filter{ProductIDs: []string{p1}}, []string{id("two_obligations"), id("ended")}, map[string]int{p1: 2}},
		{"several products", Filter{ProductIDs: []string{p1, p2}},
			[]string{id("two_obligations"), id("ended"), id("second_product")}, map[string]int{p1: 2, p2: 1}},
		{"product with another filter",
			Filter{ProductIDs: []string{p1, p2}, ContractStatuses: []types.ContractStatus{types.ContractStatusEnded}},
			[]string{id("ended")}, map[string]int{p1: 1}},
		{"unknown product", Filter{ProductIDs: []string{"prod_missing"}}, nil, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := tc.filter
			filter.QueryFilter = types.NewNoLimitQueryFilter()
			got, err := repo.List(ctx, &filter)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, lo.Map(got, func(c *domainContract.Contract, _ int) string { return c.ID() }))

			count, err := repo.Count(ctx, &filter)
			require.NoError(t, err)
			require.Equal(t, len(tc.want), count)

			grouped, err := repo.CountByProduct(ctx, &filter)
			require.NoError(t, err)
			require.Equal(t, tc.byProduct, grouped)
		})
	}

	values, err := repo.ProductValuesByContract(ctx, []string{
		id("two_obligations"), id("second_product"), id("archived_obligation"), id("no_obligation"), id("other_env"), id("other_tenant"),
	})
	require.NoError(t, err)
	require.Len(t, values, 2)
	require.Len(t, values[id("two_obligations")], 1)
	require.Len(t, values[id("second_product")], 1)
	require.Equal(t, "200", values[id("two_obligations")][p1].String())
	require.Equal(t, "100", values[id("second_product")][p2].String())

	priceIDs, err := repo.ListPriceIDs(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{id("p_two_obligations")}, priceIDs)
}
