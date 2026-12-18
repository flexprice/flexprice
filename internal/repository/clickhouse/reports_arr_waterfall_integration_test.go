package clickhouse

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func arrDate(y, m, d int) time.Time {
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
}

func dec(s string) decimal.Decimal {
	return decimal.RequireFromString(s)
}

func setupARRWaterfallRepo(t *testing.T, inserts ...string) *ReportsRepository {
	t.Helper()
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("arr_wf_it_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })

	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.arr_facts (
		id String,
		tenant_id String,
		environment_id String,
		customer_id String,
		subscription_id String,
		plan_id Nullable(String),
		product_id String DEFAULT '',
		segment_start Date32,
		segment_end Nullable(Date32),
		currency String,
		gross_amount Decimal(38, 9),
		discount Decimal(38, 9),
		_peerdb_is_deleted UInt8,
		_peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))

	cols := `(id, tenant_id, environment_id, customer_id, subscription_id, plan_id, product_id, segment_start, segment_end, currency, gross_amount, discount, _peerdb_is_deleted, _peerdb_version)`
	for _, values := range inserts {
		require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.arr_facts `+cols+` VALUES `+values))
	}

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 1000},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)
	return repo
}

func scopedARRCtx(tenantID, envID string) context.Context {
	ctx := context.WithValue(context.Background(), types.CtxTenantID, tenantID)
	return context.WithValue(ctx, types.CtxEnvironmentID, envID)
}

func setupAcmeARRRepo(t *testing.T) (*ReportsRepository, context.Context) {
	t.Helper()
	// Intentionally skip OPTIMIZE TABLE FINAL to prove latestRows deduplicates
	// duplicate _peerdb_version rows and drops _peerdb_is_deleted = 1 rows.
	// Also use 1970-01-01 on f_seats_2 to verify the PeerDB epoch sentinel is treated as open-ended.
	repo := setupARRWaterfallRepo(t,
		`('f_plat','t1','e1','cus_acme','sub_1','plan_ent','prod_platform','2025-06-01',NULL,'usd',1000,0,0,1),`+
			`('f_plat','t1','e1','cus_acme','sub_1','plan_ent','prod_platform','2025-06-01',NULL,'usd',12000,2400,0,2),`+
			`('f_seats_1','t1','e1','cus_acme','sub_1','plan_ent','prod_seats','2025-06-01','2026-03-15','usd',6000,0,0,1),`+
			`('f_seats_2','t1','e1','cus_acme','sub_1','plan_ent','prod_seats','2026-03-15','1970-01-01','usd',12000,0,0,1),`+
			`('f_comp','t1','e1','cus_acme','sub_1','plan_ent','prod_compute','2025-06-01','2027-06-01','usd',60000,0,0,1),`+
			`('f_del','t1','e1','cus_acme','sub_1','plan_ent','prod_deleted','2025-06-01',NULL,'usd',99999,0,0,1),`+
			`('f_del','t1','e1','cus_acme','sub_1','plan_ent','prod_deleted','2025-06-01',NULL,'usd',99999,0,1,2),`+
			`('f_eur','t1','e1','cus_eu','sub_eu','plan_std','prod_platform','2026-01-01',NULL,'eur',5000,0,0,1),`+
			`('f_other_t','t2','e1','cus_x','sub_x','plan_ent','prod_platform','2025-01-01',NULL,'usd',500000,0,0,1),`+
			`('f_other_e','t1','e2','cus_y','sub_y','plan_ent','prod_platform','2025-01-01',NULL,'usd',500000,0,0,1)`,
	)
	return repo, scopedARRCtx("t1", "e1")
}

func acmeBaseQuery() *analytics.ARRWaterfallQuery {
	return &analytics.ARRWaterfallQuery{
		StartDate:    arrDate(2026, 3, 1),
		EndDate:      arrDate(2026, 3, 31),
		Granularity:  types.ARRWaterfallGranularityMonth,
		Metric:       types.ARRWaterfallMetricARR,
		Discounts:    types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:   types.ARRWaterfallClassifyByCustomer,
		IncludeItems: true,
		Limit:        50,
	}
}

func TestReportsRepository_ARRWaterfall_AcmeAndPeerDB(t *testing.T) {
	repo, ctx := setupAcmeARRRepo(t)

	t.Run("month ARR included customer", func(t *testing.T) {
		res, err := repo.QueryARRWaterfall(ctx, acmeBaseQuery())
		require.NoError(t, err)
		assert.Equal(t, "usd", res.Currency)
		assert.Equal(t, []string{"usd", "eur"}, res.Currencies)
		require.Len(t, res.Totals, 1)
		tot := res.Totals[0]
		assert.Equal(t, arrDate(2026, 3, 1), tot.PeriodStart)
		assert.Equal(t, arrDate(2026, 3, 31), tot.PeriodEnd)
		assert.True(t, dec("75600").Equal(tot.Opening), tot.Opening)
		assert.True(t, dec("6000").Equal(tot.Movements.Expansion), tot.Movements.Expansion)
		assert.True(t, dec("81600").Equal(tot.Closing), tot.Closing)
		assert.Equal(t, analytics.ARRWaterfallCustomerCounts{Opening: 1, Closing: 1}, tot.Customers)
		require.NotNil(t, tot.NDR)
		assert.Equal(t, "1.0794", tot.NDR.String())
		require.Len(t, res.Items, 1)
		assert.Equal(t, 1, res.TotalItems)
		assert.Equal(t, "cus_acme", res.Items[0].CustomerID)
		assert.Equal(t, "", res.Items[0].ProductID)
		assert.Equal(t, types.ARRWaterfallMovementExpansion, res.Items[0].Movement)
	})

	t.Run("month MRR", func(t *testing.T) {
		q := acmeBaseQuery()
		q.Metric = types.ARRWaterfallMetricMRR
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		assert.True(t, dec("6300").Equal(res.Totals[0].Opening), res.Totals[0].Opening)
		assert.True(t, dec("500").Equal(res.Totals[0].Movements.Expansion), res.Totals[0].Movements.Expansion)
		assert.True(t, dec("6800").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
	})

	t.Run("discounts excluded", func(t *testing.T) {
		q := acmeBaseQuery()
		q.Discounts = types.ARRWaterfallDiscountsExcluded
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		assert.True(t, dec("78000").Equal(res.Totals[0].Opening), res.Totals[0].Opening)
		assert.True(t, dec("6000").Equal(res.Totals[0].Movements.Expansion), res.Totals[0].Movements.Expansion)
		assert.True(t, dec("84000").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
	})
}

func TestReportsRepository_ARRWaterfall_GranularityAndFilters(t *testing.T) {
	repo, ctx := setupAcmeARRRepo(t)

	t.Run("week granularity", func(t *testing.T) {
		q := acmeBaseQuery()
		q.StartDate = arrDate(2026, 3, 2)
		q.EndDate = arrDate(2026, 3, 15)
		q.Granularity = types.ARRWaterfallGranularityWeek
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		require.Len(t, res.Totals, 2)
		assert.Equal(t, arrDate(2026, 3, 2), res.Totals[0].PeriodStart)
		assert.Equal(t, arrDate(2026, 3, 8), res.Totals[0].PeriodEnd)
		assert.True(t, dec("75600").Equal(res.Totals[0].Closing))
		assert.Equal(t, arrDate(2026, 3, 9), res.Totals[1].PeriodStart)
		assert.Equal(t, arrDate(2026, 3, 15), res.Totals[1].PeriodEnd)
		assert.True(t, dec("6000").Equal(res.Totals[1].Movements.Expansion))
		assert.True(t, dec("81600").Equal(res.Totals[1].Closing))
	})

	t.Run("day granularity", func(t *testing.T) {
		q := acmeBaseQuery()
		q.StartDate = arrDate(2026, 3, 14)
		q.EndDate = arrDate(2026, 3, 15)
		q.Granularity = types.ARRWaterfallGranularityDay
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		require.Len(t, res.Totals, 2)
		assert.True(t, res.Totals[0].Movements.Expansion.IsZero())
		assert.True(t, dec("6000").Equal(res.Totals[1].Movements.Expansion))
	})

	t.Run("classify by product", func(t *testing.T) {
		q := acmeBaseQuery()
		q.ClassifyBy = types.ARRWaterfallClassifyByProduct
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		require.Len(t, res.Items, 1)
		assert.Equal(t, "prod_seats", res.Items[0].ProductID)
		assert.True(t, dec("6000").Equal(res.Items[0].Opening))
		assert.True(t, dec("12000").Equal(res.Items[0].Closing))
	})

	t.Run("explicit uppercase currency", func(t *testing.T) {
		q := acmeBaseQuery()
		q.Currency = "EUR"
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		assert.Equal(t, "eur", res.Currency)
		assert.True(t, dec("5000").Equal(res.Totals[0].Opening))
		assert.True(t, dec("5000").Equal(res.Totals[0].Closing))
	})

	t.Run("optional filters", func(t *testing.T) {
		q := acmeBaseQuery()
		q.ProductIDs = []string{"prod_platform"}
		res, err := repo.QueryARRWaterfall(ctx, q)
		require.NoError(t, err)
		assert.True(t, dec("9600").Equal(res.Totals[0].Opening), res.Totals[0].Opening)
		assert.True(t, dec("9600").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
		assert.Empty(t, res.Items)

		qPlan := acmeBaseQuery()
		qPlan.PlanIDs = []string{"plan_missing"}
		resPlan, err := repo.QueryARRWaterfall(ctx, qPlan)
		require.NoError(t, err)
		assert.True(t, resPlan.Totals[0].Opening.IsZero())
		assert.Nil(t, resPlan.Totals[0].NDR)

		qCust := acmeBaseQuery()
		qCust.CustomerIDs = []string{"cus_acme"}
		resCust, err := repo.QueryARRWaterfall(ctx, qCust)
		require.NoError(t, err)
		assert.True(t, dec("81600").Equal(resCust.Totals[0].Closing))
	})
}

func TestReportsRepository_ARRWaterfall_ContractionAndSecondProduct(t *testing.T) {
	repo := setupARRWaterfallRepo(t,
		`('e1','t1','e1','cus_e','se','p1','prod_a','2026-01-01','2026-02-01','usd',200,0,0,1),`+
			`('e2','t1','e1','cus_e','se','p1','prod_a','2026-02-01',NULL,'usd',120,0,0,1),`+
			`('f1','t1','e1','cus_f','sf','p1','prod_a','2026-01-01',NULL,'usd',100,0,0,1),`+
			`('f2','t1','e1','cus_f','sf','p1','prod_b','2026-02-10',NULL,'usd',50,0,0,1)`,
	)
	ctx := scopedARRCtx("t1", "e1")

	byCust, err := repo.QueryARRWaterfall(ctx, &analytics.ARRWaterfallQuery{
		StartDate:    arrDate(2026, 2, 1),
		EndDate:      arrDate(2026, 2, 28),
		Granularity:  types.ARRWaterfallGranularityMonth,
		Metric:       types.ARRWaterfallMetricARR,
		Discounts:    types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:   types.ARRWaterfallClassifyByCustomer,
		IncludeItems: true,
		Limit:        10,
	})
	require.NoError(t, err)
	assert.True(t, dec("-80").Equal(byCust.Totals[0].Movements.Contraction))
	assert.True(t, dec("50").Equal(byCust.Totals[0].Movements.Expansion))
	assert.True(t, byCust.Totals[0].Movements.New.IsZero())

	byProd, err := repo.QueryARRWaterfall(ctx, &analytics.ARRWaterfallQuery{
		StartDate:    arrDate(2026, 2, 1),
		EndDate:      arrDate(2026, 2, 28),
		Granularity:  types.ARRWaterfallGranularityMonth,
		Metric:       types.ARRWaterfallMetricARR,
		Discounts:    types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:   types.ARRWaterfallClassifyByProduct,
		IncludeItems: true,
		Limit:        10,
	})
	require.NoError(t, err)
	assert.True(t, dec("-80").Equal(byProd.Totals[0].Movements.Contraction))
	assert.True(t, dec("50").Equal(byProd.Totals[0].Movements.New))
	assert.True(t, byProd.Totals[0].Movements.Expansion.IsZero())
}

func TestReportsRepository_ARRWaterfall_MovementsNDRAndPaging(t *testing.T) {
	// ERD §7 NDR cohort: A 100->120, B 50->0, C 30->30, D 0->40.
	// Cohort opening = 180, closing = 150, NDR = 150/180 = 0.8333.
	repo := setupARRWaterfallRepo(t,
		`('a1','t1','e1','cus_a','sa','p1','prod_1','2026-01-01','2026-02-01','usd',100,0,0,1),`+
			`('a2','t1','e1','cus_a','sa','p1','prod_1','2026-02-01',NULL,'usd',120,0,0,1),`+
			`('b1','t1','e1','cus_b','sb','p1','prod_1','2026-01-01','2026-02-01','usd',50,0,0,1),`+
			`('c1','t1','e1','cus_c','sc','p1','prod_1','2026-01-01',NULL,'usd',30,0,0,1),`+
			`('d1','t1','e1','cus_d','sd','p1','prod_1','2026-02-01',NULL,'usd',40,0,0,1)`,
	)
	ctx := scopedARRCtx("t1", "e1")

	res, err := repo.QueryARRWaterfall(ctx, &analytics.ARRWaterfallQuery{
		StartDate:    arrDate(2026, 2, 1),
		EndDate:      arrDate(2026, 2, 28),
		Granularity:  types.ARRWaterfallGranularityMonth,
		Metric:       types.ARRWaterfallMetricARR,
		Discounts:    types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:   types.ARRWaterfallClassifyByCustomer,
		IncludeItems: true,
		Limit:        2,
		Offset:       0,
	})
	require.NoError(t, err)
	require.Len(t, res.Totals, 1)
	tot := res.Totals[0]
	assert.True(t, dec("180").Equal(tot.Opening))
	assert.True(t, dec("40").Equal(tot.Movements.New))
	assert.True(t, dec("20").Equal(tot.Movements.Expansion))
	assert.True(t, dec("-50").Equal(tot.Movements.Churn))
	assert.True(t, dec("190").Equal(tot.Closing))
	assert.True(t, tot.Opening.Add(tot.Movements.New).Add(tot.Movements.Expansion).Add(tot.Movements.Contraction).Add(tot.Movements.Churn).Equal(tot.Closing))
	assert.Equal(t, analytics.ARRWaterfallCustomerCounts{Opening: 3, New: 1, Churned: 1, Closing: 3}, tot.Customers)
	require.NotNil(t, tot.NDR)
	assert.Equal(t, "0.8333", tot.NDR.String())

	// Items ordered by abs(change) DESC: cus_b (-50), cus_d (+40), cus_a (+20).
	assert.Equal(t, 3, res.TotalItems)
	require.Len(t, res.Items, 2)
	assert.Equal(t, "cus_b", res.Items[0].CustomerID)
	assert.Equal(t, "cus_d", res.Items[1].CustomerID)

	// Out-of-range offset still reports accurate total.
	pagePast, err := repo.QueryARRWaterfall(ctx, &analytics.ARRWaterfallQuery{
		StartDate:    arrDate(2026, 2, 1),
		EndDate:      arrDate(2026, 2, 28),
		Granularity:  types.ARRWaterfallGranularityMonth,
		Metric:       types.ARRWaterfallMetricARR,
		Discounts:    types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:   types.ARRWaterfallClassifyByCustomer,
		IncludeItems: true,
		Limit:        10,
		Offset:       10,
	})
	require.NoError(t, err)
	assert.Empty(t, pagePast.Items)
	assert.Equal(t, 3, pagePast.TotalItems)

	// Movement filter limits totals[].movements and items to churn only.
	filtered, err := repo.QueryARRWaterfall(ctx, &analytics.ARRWaterfallQuery{
		StartDate:    arrDate(2026, 2, 1),
		EndDate:      arrDate(2026, 2, 28),
		Granularity:  types.ARRWaterfallGranularityMonth,
		Metric:       types.ARRWaterfallMetricARR,
		Discounts:    types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:   types.ARRWaterfallClassifyByCustomer,
		IncludeItems: true,
		Movement:     types.ARRWaterfallMovementChurn,
		Limit:        10,
	})
	require.NoError(t, err)
	assert.True(t, dec("-50").Equal(filtered.Totals[0].Movements.Churn))
	assert.True(t, filtered.Totals[0].Movements.New.IsZero())
	assert.True(t, filtered.Totals[0].Movements.Expansion.IsZero())
	require.Len(t, filtered.Items, 1)
	assert.Equal(t, "cus_b", filtered.Items[0].CustomerID)

	// January starts with zero opening ARR, so NDR is nil.
	jan, err := repo.QueryARRWaterfall(ctx, &analytics.ARRWaterfallQuery{
		StartDate:   arrDate(2026, 1, 1),
		EndDate:     arrDate(2026, 1, 31),
		Granularity: types.ARRWaterfallGranularityMonth,
		Metric:      types.ARRWaterfallMetricARR,
		Discounts:   types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:  types.ARRWaterfallClassifyByCustomer,
	})
	require.NoError(t, err)
	assert.True(t, jan.Totals[0].Opening.IsZero())
	assert.Nil(t, jan.Totals[0].NDR)
}
