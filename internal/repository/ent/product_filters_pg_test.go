//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Run with:
//
//	go test -tags pgintegration ./internal/repository/ent -run TestProductFilters
func TestProductFilters(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	runID := types.GenerateUUIDWithPrefix("pf")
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
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ended := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	seq := 0
	nextCreated := func() time.Time {
		seq++
		return created.Add(time.Duration(seq) * time.Second)
	}

	type priceRow struct {
		name, tenant, env    string
		entityType, entityID string
		parent, product      any
		end                  *time.Time
	}
	in := func(name, entityType, entityID string, parent, product any) priceRow {
		return priceRow{name: name, tenant: tenantID, env: envID, entityType: entityType, entityID: entityID, parent: parent, product: product}
	}
	prices := []priceRow{
		in("plan_p1", "PLAN", "plan_a", nil, p1),
		in("plan_none", "PLAN", "plan_a", nil, nil),
		in("plan_v2", "PLAN", "plan_a", id("plan_none"), nil),
		in("ovr_p1", "SUBSCRIPTION", id("sub_1"), id("plan_p1"), p1),
		in("ovr_none", "SUBSCRIPTION", id("sub_1"), id("plan_none"), nil),
		in("ovr_of_ended", "SUBSCRIPTION", id("sub_1"), id("plan_ended"), nil),
		in("subonly", "SUBSCRIPTION", id("sub_2"), nil, nil),
		in("subonly_v2", "SUBSCRIPTION", id("sub_2"), id("subonly"), p2),
		in("addon_p2", "ADDON", "addon_a", nil, p2),
		in("ovr_addon", "SUBSCRIPTION", id("sub_2"), id("addon_p2"), nil),
		in("contract_charge", "SUBSCRIPTION", id("sub_contract"), nil, p1),
		in("former_charge", "SUBSCRIPTION", id("sub_former"), nil, p1),
		{name: "plan_ended", tenant: tenantID, env: envID, entityType: "PLAN", entityID: "plan_a", product: p1, end: &ended},
		{name: "ended_none", tenant: tenantID, env: envID, entityType: "PLAN", entityID: "plan_a", end: &ended},
		{name: "other_env", tenant: tenantID, env: otherEnv, entityType: "PLAN", entityID: "plan_a", product: p1},
		{name: "other_env_none", tenant: tenantID, env: otherEnv, entityType: "PLAN", entityID: "plan_a"},
		{name: "other_tenant", tenant: otherTenant, env: envID, entityType: "PLAN", entityID: "plan_a", product: p1},
	}
	for _, p := range prices {
		exec(`INSERT INTO prices (id, tenant_id, environment_id, status, created_at, updated_at, amount, currency, type,
		        billing_period, billing_period_count, billing_model, entity_type, entity_id, parent_price_id, product_id, end_date)
		      VALUES ($1, $2, $3, 'published', $4, $4, 1, 'usd', 'FIXED', 'MONTHLY', 1, 'FLAT_FEE', $5, $6, $7, $8, $9)`,
			id(p.name), p.tenant, p.env, nextCreated(), p.entityType, p.entityID, p.parent, p.product, p.end)
	}

	for _, a := range []struct{ sub, status, env string }{
		{"sub_contract", "published", envID},
		{"sub_former", "archived", envID},
		{"sub_1", "published", otherEnv},
	} {
		exec(`INSERT INTO contract_associations (id, tenant_id, environment_id, status, created_at, updated_at, contract_id, entity_type, entity_id)
		      VALUES ($1, $2, $3, $4, now(), now(), $5, 'subscription', $6)`,
			id("assoc_"+a.sub), tenantID, a.env, a.status, id("contract"), id(a.sub))
	}

	for _, f := range []struct {
		name, tenant, env, status string
		product                   any
	}{
		{"feat_p1", tenantID, envID, "published", p1},
		{"feat_p2", tenantID, envID, "published", p2},
		{"feat_none", tenantID, envID, "published", nil},
		{"feat_archived", tenantID, envID, "archived", p1},
		{"feat_other_env", tenantID, otherEnv, "published", p1},
		{"feat_other_env_none", tenantID, otherEnv, "published", nil},
		{"feat_other_tenant", otherTenant, envID, "published", p1},
	} {
		exec(`INSERT INTO features (id, tenant_id, environment_id, status, created_at, updated_at, lookup_key, name, type, product_id)
		      VALUES ($1, $2, $3, $4, $5, $5, $1, $6, 'boolean', $7)`,
			id(f.name), f.tenant, f.env, f.status, nextCreated(), f.name, f.product)
	}

	for _, c := range []struct {
		name, tenant, env, sub, commitmentStatus string
		product                                  any
	}{
		{"com_p1", tenantID, envID, "sub_1", "active", p1},
		{"com_p1_ended", tenantID, envID, "sub_1", "ended", p1},
		{"com_p2", tenantID, envID, "sub_1", "active", p2},
		{"com_none", tenantID, envID, "sub_1", "active", nil},
		{"com_contract", tenantID, envID, "sub_contract", "active", p1},
		{"com_former", tenantID, envID, "sub_former", "active", p1},
		{"com_other_env", tenantID, otherEnv, "sub_1", "active", p1},
		{"com_other_tenant", otherTenant, envID, "sub_1", "active", p1},
	} {
		exec(`INSERT INTO commitments (id, tenant_id, environment_id, status, created_at, updated_at, subscription_id, customer_id,
		        name, invoice_label, currency, scope_entity_type, scope_entity_id, type, value, measurement, timezone, start_date,
		        commitment_status, product_id)
		      VALUES ($1, $2, $3, 'published', $4, $4, $5, 'cust_x', $1, 'label', 'usd', 'subscription', $5, 'amount', 10,
		        'period', 'UTC', $4, $6, $7)`,
			id(c.name), c.tenant, c.env, nextCreated(), id(c.sub), c.commitmentStatus, c.product)
	}

	t.Cleanup(func() {
		for _, table := range []string{"prices", "features", "commitments", "contract_associations", "invoice_line_items", "invoices"} {
			_, _ = db.ExecContext(ctx, `DELETE FROM `+table+` WHERE environment_id IN ($1, $2) OR tenant_id = $3`, envID, otherEnv, otherTenant)
		}
	})

	ids := func(names ...string) []string {
		return lo.Map(names, func(name string, _ int) string { return id(name) })
	}

	t.Run("prices", func(t *testing.T) {
		repo := NewPriceRepository(client, log, noopRedisCache{})
		subscription := types.PRICE_ENTITY_TYPE_SUBSCRIPTION
		for _, tc := range []struct {
			name   string
			filter types.PriceFilter
			want   []string
		}{
			{"product returns its overrides too", types.PriceFilter{ProductIDs: []string{p1}},
				ids("plan_p1", "ovr_p1", "contract_charge", "former_charge")},
			{"product without overrides", types.PriceFilter{ProductIDs: []string{p1}, ExcludeOverrides: true},
				ids("plan_p1", "contract_charge", "former_charge")},
			{"several products match any of them", types.PriceFilter{ProductIDs: []string{p1, p2}, ExcludeOverrides: true},
				ids("plan_p1", "contract_charge", "former_charge", "subonly_v2", "addon_p2")},
			{"no_product", types.PriceFilter{NoProduct: true},
				ids("plan_none", "plan_v2", "ovr_none", "ovr_of_ended", "subonly", "ovr_addon")},
			{"no_product without overrides keeps plan versions and subscription-only prices",
				types.PriceFilter{NoProduct: true, ExcludeOverrides: true},
				ids("plan_none", "plan_v2", "subonly")},
			{"overrides only, with another filter", types.PriceFilter{NoProduct: true, ExcludeOverrides: true, EntityType: &subscription},
				ids("subonly")},
			{"contract charges left out, an archived link does not count",
				types.PriceFilter{ProductIDs: []string{p1}, ExcludeContractCharges: true},
				ids("plan_p1", "ovr_p1", "former_charge")},
			{"ended prices show only when asked", types.PriceFilter{NoProduct: true, ExcludeOverrides: true, AllowExpiredPrices: true},
				ids("plan_none", "plan_v2", "subonly", "ended_none")},
			{"unknown product", types.PriceFilter{ProductIDs: []string{"prod_missing"}}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				filter := tc.filter
				filter.QueryFilter = types.NewNoLimitQueryFilter()
				got, err := repo.List(ctx, &filter)
				require.NoError(t, err)
				require.ElementsMatch(t, tc.want, lo.Map(got, func(p *price.Price, _ int) string { return p.ID }))

				count, err := repo.Count(ctx, &filter)
				require.NoError(t, err)
				require.Equal(t, len(tc.want), count)

				grouped, err := repo.CountBy(ctx, &filter, "product_id")
				require.NoError(t, err)
				withProduct := lo.Filter(got, func(p *price.Price, _ int) bool { return p.ProductID != "" })
				require.Equal(t, lo.CountValuesBy(withProduct, func(p *price.Price) string { return p.ProductID }), grouped)
			})
		}

		t.Run("overrides per root price", func(t *testing.T) {
			filter := types.PriceFilter{
				QueryFilter: types.NewNoLimitQueryFilter(),
				EntityType:  &subscription,
				Filters: []*types.FilterCondition{{
					Field:    lo.ToPtr("parent_price_id"),
					Operator: lo.ToPtr(types.IN),
					DataType: lo.ToPtr(types.DataTypeArray),
					Value:    &types.Value{Array: ids("plan_p1", "plan_none", "addon_p2", "subonly")},
				}},
			}
			grouped, err := repo.CountBy(ctx, &filter, "parent_price_id")
			require.NoError(t, err)
			// plan_v2 is a new version of plan_none, not an override of it; subonly's edited version is on a subscription.
			require.Equal(t, map[string]int{id("plan_p1"): 1, id("plan_none"): 1, id("addon_p2"): 1, id("subonly"): 1}, grouped)
		})

		t.Run("pages cover the result once", func(t *testing.T) {
			var seen []string
			for offset := 0; offset < 4; offset += 2 {
				filter := types.PriceFilter{QueryFilter: types.NewDefaultQueryFilter(), NoProduct: true, ExcludeOverrides: true}
				filter.Limit, filter.Offset = lo.ToPtr(2), lo.ToPtr(offset)
				page, err := repo.List(ctx, &filter)
				require.NoError(t, err)
				seen = append(seen, lo.Map(page, func(p *price.Price, _ int) string { return p.ID })...)
			}
			require.Equal(t, ids("subonly", "plan_v2", "plan_none"), seen)
		})
	})

	t.Run("features", func(t *testing.T) {
		repo := NewFeatureRepository(client, log, nil, noopRedisCache{})
		published := types.QueryFilter{Status: lo.ToPtr(types.StatusPublished)}
		for _, tc := range []struct {
			name   string
			status types.QueryFilter
			filter types.FeatureFilter
			want   []string
		}{
			{"product", published, types.FeatureFilter{ProductIDs: []string{p1}}, ids("feat_p1")},
			{"the default status includes archived features", types.QueryFilter{}, types.FeatureFilter{ProductIDs: []string{p1}},
				ids("feat_p1", "feat_archived")},
			{"several products", published, types.FeatureFilter{ProductIDs: []string{p1, p2}}, ids("feat_p1", "feat_p2")},
			{"no_product", published, types.FeatureFilter{NoProduct: true}, ids("feat_none")},
			{"product with another filter", published, types.FeatureFilter{ProductIDs: []string{p1, p2}, NameContains: "p2"},
				ids("feat_p2")},
			{"unknown product", published, types.FeatureFilter{ProductIDs: []string{"prod_missing"}}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				filter := tc.filter
				filter.QueryFilter = types.NewNoLimitQueryFilter()
				filter.Status = tc.status.Status
				got, err := repo.List(ctx, &filter)
				require.NoError(t, err)
				require.ElementsMatch(t, tc.want, lo.Map(got, func(f *feature.Feature, _ int) string { return f.ID }))

				count, err := repo.Count(ctx, &filter)
				require.NoError(t, err)
				require.Equal(t, len(tc.want), count)

				grouped, err := repo.CountBy(ctx, &filter, "product_id")
				require.NoError(t, err)
				withProduct := lo.Filter(got, func(f *feature.Feature, _ int) bool { return f.ProductID != "" })
				require.Equal(t, lo.CountValuesBy(withProduct, func(f *feature.Feature) string { return f.ProductID }), grouped)
			})
		}
	})

	t.Run("commitments", func(t *testing.T) {
		repo := NewCommitmentRepository(client, log)
		for _, tc := range []struct {
			name   string
			filter commitment.Filter
			want   []string
		}{
			{"product, at any commitment status", commitment.Filter{ProductIDs: []string{p1}},
				ids("com_p1", "com_p1_ended", "com_contract", "com_former")},
			{"several products", commitment.Filter{ProductIDs: []string{p1, p2}},
				ids("com_p1", "com_p1_ended", "com_contract", "com_former", "com_p2")},
			{"no_product", commitment.Filter{NoProduct: true}, ids("com_none")},
			{"product with another filter",
				commitment.Filter{ProductIDs: []string{p1}, Statuses: []types.CommitmentStatus{types.CommitmentStatusEnded}},
				ids("com_p1_ended")},
			{"contract charges left out, an archived link does not count",
				commitment.Filter{ProductIDs: []string{p1}, ExcludeContractCharges: true},
				ids("com_p1", "com_p1_ended", "com_former")},
			{"unknown product", commitment.Filter{ProductIDs: []string{"prod_missing"}}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				filter := tc.filter
				filter.QueryFilter = types.NewNoLimitQueryFilter()
				got, err := repo.List(ctx, &filter)
				require.NoError(t, err)
				require.ElementsMatch(t, tc.want, lo.Map(got, func(c *commitment.Commitment, _ int) string { return c.ID }))

				count, err := repo.Count(ctx, &filter)
				require.NoError(t, err)
				require.Equal(t, len(tc.want), count)

				grouped, err := repo.CountBy(ctx, &filter, "product_id")
				require.NoError(t, err)
				withProduct := lo.Filter(got, func(c *commitment.Commitment, _ int) bool { return c.ProductID != nil })
				require.Equal(t, lo.CountValuesBy(withProduct, func(c *commitment.Commitment) string { return *c.ProductID }), grouped)
			})
		}
	})

	// Last, because it moves the rows the filters above read.
	t.Run("SetProduct writes only its own tenant and environment", func(t *testing.T) {
		for _, line := range []struct{ name, tenant, env string }{
			{"line", tenantID, envID}, {"line_other_env", tenantID, otherEnv}, {"line_other_tenant", otherTenant, envID},
		} {
			exec(`INSERT INTO invoices (id, tenant_id, environment_id, created_at, updated_at, customer_id, invoice_type, currency,
			        amount_due, amount_paid, amount_remaining)
			      VALUES ($1, $2, $3, now(), now(), 'cust_x', 'ONE_OFF', 'usd', 1, 0, 1)`, id(line.name), line.tenant, line.env)
			exec(`INSERT INTO invoice_line_items (id, tenant_id, environment_id, created_at, updated_at, customer_id, amount, quantity,
			        currency, invoice_id, product_id)
			      VALUES ($1, $2, $3, now(), now(), 'cust_x', 1, 1, 'usd', $1, $4)`, id(line.name), line.tenant, line.env, p1)
		}

		exec(`INSERT INTO invoice_line_items (id, tenant_id, environment_id, created_at, updated_at, customer_id, amount, quantity,
		        currency, invoice_id, price_id)
		      SELECT $1::text || n, $2, $3, now(), now(), 'cust_x', amount, 1, 'usd', $1, $4 FROM (VALUES (1, 1), (2, 1), (3, 0)) v(n, amount)`,
			id("line"), tenantID, envID, id("plan_p1"))
		exec(`INSERT INTO invoice_line_items (id, tenant_id, environment_id, created_at, updated_at, customer_id, amount, quantity,
		        currency, invoice_id, price_id)
		      VALUES ($1::text || 'off', $2, $3, now(), now(), 'cust_x', 1, 1, 'usd', $1, $4)`,
			id("line_other_env"), tenantID, otherEnv, id("plan_p1"))
		lineRepo := NewInvoiceLineItemRepository(client, log)
		planPrice := &types.InvoiceLineItemFilter{PriceIDs: ids("plan_p1")}
		invoiceIDs, err := lineRepo.ListInvoicesNotOnProduct(ctx, planPrice, p2)
		require.NoError(t, err)
		require.Equal(t, ids("line"), invoiceIDs, "an invoice is listed once, in its own environment")

		planPrice.InvoiceIDs = ids("line", "line_other_env", "line_other_tenant")
		moved, err := lineRepo.SetProduct(ctx, planPrice, p2)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{id("line") + "1", id("line") + "2"}, moved, "zero amounts, other prices and other environments stay")
		moved, err = lineRepo.SetProduct(ctx, planPrice, p2)
		require.NoError(t, err)
		require.Empty(t, moved, "a retry finds nothing left")

		require.NoError(t, client.WithTx(ctx, func(ctx context.Context) error {
			if err := client.LockWithWait(ctx, postgres.LockRequest{Keys: ids("line", "line_other_env")}); err != nil {
				return err
			}
			return NewInvoiceRepository(client, log).LockForUpdate(ctx, ids("line"))
		}))

		for _, tc := range []struct {
			table string
			repo  interface {
				SetProduct(ctx context.Context, ids []string, productID string) error
			}
			own, others []string
		}{
			{"prices", NewPriceRepository(client, log, noopRedisCache{}), ids("plan_p1"), ids("other_env", "other_tenant")},
			{"features", NewFeatureRepository(client, log, cache.NewInMemoryCache(), noopRedisCache{}), ids("feat_p1"), ids("feat_other_env", "feat_other_tenant")},
		} {
			require.NoError(t, tc.repo.SetProduct(ctx, append(tc.own, tc.others...), p2))

			rows, err := db.QueryContext(ctx, `SELECT id FROM `+tc.table+` WHERE product_id = $1 AND id = ANY($2)`, p2, pq.Array(append(tc.own, tc.others...)))
			require.NoError(t, err)
			var moved []string
			for rows.Next() {
				var rowID string
				require.NoError(t, rows.Scan(&rowID))
				moved = append(moved, rowID)
			}
			require.NoError(t, rows.Close())
			require.Equal(t, tc.own, moved, tc.table)
		}
	})
}
