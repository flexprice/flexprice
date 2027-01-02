package arrfact

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect/sql/schema"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/migrate"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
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

func setupWaterfallRepo(t *testing.T, values string, subscriptions ...string) (Repository, context.Context) {
	t.Helper()
	dsn := os.Getenv("FLEXPRICE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLEXPRICE_TEST_POSTGRES_DSN to run PostgreSQL repository tests")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	schemaName := strings.ToLower(types.GenerateUUIDWithPrefix("arr_wf_test"))
	_, err = db.Exec("CREATE SCHEMA " + pq.QuoteIdentifier(schemaName))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + pq.QuoteIdentifier(schemaName) + " CASCADE") })
	query := u.Query()
	query.Set("search_path", schemaName)
	u.RawQuery = query.Encode()
	client, err := ent.Open("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "t1"), "e1")
	require.NoError(t, migrate.Create(ctx, client.Schema, []*schema.Table{migrate.ArrFactsTable}))
	_, err = db.Exec(`INSERT INTO ` + pq.QuoteIdentifier(schemaName) + `.arr_facts (id, tenant_id, environment_id, customer_id, subscription_id, plan_id, product_id,
		segment_start, segment_end, currency, gross_amount, discount) VALUES ` + values)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE ` + pq.QuoteIdentifier(schemaName) + `.subscriptions (id text, tenant_id text, environment_id text,
		customer_id text, subscription_type text, parent_subscription_id text, status text)`)
	require.NoError(t, err)
	for _, v := range subscriptions {
		_, err = db.Exec(`INSERT INTO ` + pq.QuoteIdentifier(schemaName) + `.subscriptions (id, tenant_id, environment_id, customer_id, subscription_type, parent_subscription_id, status) VALUES ` + v)
		require.NoError(t, err)
	}

	log := logger.NewNoopLogger()
	return NewRepository(postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil), log), ctx
}

func setupAcme(t *testing.T) (Repository, context.Context) {
	return setupWaterfallRepo(t,
		`('f_plat','t1','e1','cus_acme','sub_1','plan_ent','prod_platform','2025-06-01',NULL,'usd',12000,2400),`+
			`('f_seats_1','t1','e1','cus_acme','sub_1','plan_ent','prod_seats','2025-06-01','2026-03-15','usd',6000,0),`+
			`('f_seats_2','t1','e1','cus_acme','sub_1','plan_ent','prod_seats','2026-03-15',NULL,'usd',12000,0),`+
			`('f_comp','t1','e1','cus_acme','sub_1','plan_ent','prod_compute','2025-06-01','2027-06-01','usd',60000,0),`+
			`('f_eur','t1','e1','cus_eu','sub_eu','plan_std','prod_platform','2026-01-01',NULL,'eur',5000,0),`+
			`('f_other_t','t2','e1','cus_x','sub_x','plan_ent','prod_platform','2025-01-01',NULL,'usd',500000,0),`+
			`('f_other_e','t1','e2','cus_y','sub_y','plan_ent','prod_platform','2025-01-01',NULL,'usd',500000,0)`)
}

func acmeQuery() *analytics.ARRWaterfallQuery {
	return &analytics.ARRWaterfallQuery{
		StartDate:   arrDate(2026, 3, 1),
		EndDate:     arrDate(2026, 3, 31),
		Granularity: types.ARRWaterfallGranularityMonth,
		Metric:      types.ARRWaterfallMetricARR,
		Discounts:   types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:  types.ARRWaterfallClassifyByCustomer,
		IncludeRows: true,
		Limit:       50,
	}
}

func febQuery(classifyBy types.ARRWaterfallClassifyBy, limit, offset int) *analytics.ARRWaterfallQuery {
	return &analytics.ARRWaterfallQuery{
		StartDate:   arrDate(2026, 2, 1),
		EndDate:     arrDate(2026, 2, 28),
		Granularity: types.ARRWaterfallGranularityMonth,
		Metric:      types.ARRWaterfallMetricARR,
		Discounts:   types.ARRWaterfallDiscountsIncluded,
		ClassifyBy:  classifyBy,
		IncludeRows: true,
		Limit:       limit,
		Offset:      offset,
	}
}

// rowSummary renders each row as "id closing/change closing/change ...", one pair per period.
func rowSummary(rows []analytics.ARRWaterfallRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		line := row.CustomerID + row.ProductID
		for _, p := range row.Periods {
			line += " " + p.Closing.String() + "/" + p.Change.String()
		}
		out = append(out, line)
	}
	return out
}

func TestQueryWaterfall_MonthARRForCustomer(t *testing.T) {
	repo, ctx := setupAcme(t)
	res, err := repo.QueryWaterfall(ctx, acmeQuery())
	require.NoError(t, err)
	assert.Equal(t, "usd", res.Currency)
	assert.Equal(t, []string{"usd", "eur"}, res.Currencies)
	require.Len(t, res.Totals, 1)
	tot := res.Totals[0]
	assert.True(t, arrDate(2026, 3, 1).Equal(tot.PeriodStart), tot.PeriodStart)
	assert.True(t, arrDate(2026, 3, 31).Equal(tot.PeriodEnd), tot.PeriodEnd)
	assert.True(t, dec("75600").Equal(tot.Opening), tot.Opening)
	assert.True(t, dec("6000").Equal(tot.Movements.Expansion), tot.Movements.Expansion)
	assert.True(t, dec("81600").Equal(tot.Closing), tot.Closing)
	assert.Equal(t, analytics.ARRWaterfallCustomerCounts{Opening: 1, Closing: 1}, tot.Customers)
	require.NotNil(t, tot.NDR)
	assert.Equal(t, "1.0794", tot.NDR.String())
	assert.Equal(t, []string{"cus_acme 81600/6000"}, rowSummary(res.Rows))
	assert.Equal(t, 1, res.TotalRows)
	assert.True(t, dec("6000").Equal(res.Rows[0].Periods[0].Movements.Expansion))
}

func TestQueryWaterfall_MonthMRR(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.Metric = types.ARRWaterfallMetricMRR
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("6300").Equal(res.Totals[0].Opening), res.Totals[0].Opening)
	assert.True(t, dec("500").Equal(res.Totals[0].Movements.Expansion), res.Totals[0].Movements.Expansion)
	assert.True(t, dec("6800").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
}

func TestQueryWaterfall_DiscountsExcluded(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.Discounts = types.ARRWaterfallDiscountsExcluded
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("78000").Equal(res.Totals[0].Opening), res.Totals[0].Opening)
	assert.True(t, dec("84000").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
}

func TestQueryWaterfall_WeekGranularity(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.StartDate, q.EndDate, q.Granularity = arrDate(2026, 3, 2), arrDate(2026, 3, 15), types.ARRWaterfallGranularityWeek
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	require.Len(t, res.Totals, 2)
	assert.True(t, arrDate(2026, 3, 2).Equal(res.Totals[0].PeriodStart))
	assert.True(t, arrDate(2026, 3, 8).Equal(res.Totals[0].PeriodEnd))
	assert.True(t, dec("75600").Equal(res.Totals[0].Closing))
	assert.True(t, arrDate(2026, 3, 9).Equal(res.Totals[1].PeriodStart))
	assert.True(t, arrDate(2026, 3, 15).Equal(res.Totals[1].PeriodEnd))
	assert.True(t, dec("6000").Equal(res.Totals[1].Movements.Expansion))
	assert.True(t, dec("81600").Equal(res.Totals[1].Closing))
}

func TestQueryWaterfall_DayGranularity(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.StartDate, q.EndDate, q.Granularity = arrDate(2026, 3, 14), arrDate(2026, 3, 15), types.ARRWaterfallGranularityDay
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	require.Len(t, res.Totals, 2)
	assert.True(t, res.Totals[0].Movements.Expansion.IsZero())
	assert.True(t, dec("6000").Equal(res.Totals[1].Movements.Expansion))
}

func TestQueryWaterfall_ClassifyByProduct(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.ClassifyBy, q.StartDate = types.ARRWaterfallClassifyByProduct, arrDate(2026, 2, 1)
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"prod_compute 60000/0 60000/0",
		"prod_seats 6000/0 12000/6000",
		"prod_platform 9600/0 9600/0",
	}, rowSummary(res.Rows))
	assert.Equal(t, 3, res.TotalRows)
	assert.True(t, dec("81600").Equal(res.Totals[1].Closing), "rows add up to the period's closing")
}

func TestQueryWaterfall_ExplicitUppercaseCurrency(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.Currency = "EUR"
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, "eur", res.Currency)
	assert.True(t, dec("5000").Equal(res.Totals[0].Opening))
	assert.True(t, dec("5000").Equal(res.Totals[0].Closing))
}

func TestQueryWaterfall_OptionalFilters(t *testing.T) {
	repo, ctx := setupAcme(t)
	q := acmeQuery()
	q.ProductIDs = []string{"prod_platform"}
	res, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("9600").Equal(res.Totals[0].Opening), res.Totals[0].Opening)
	assert.True(t, dec("9600").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
	assert.Equal(t, []string{"cus_acme 9600/0"}, rowSummary(res.Rows), "a customer with no change keeps its row")

	q = acmeQuery()
	q.PlanIDs = []string{"plan_missing"}
	res, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, res.Totals[0].Opening.IsZero())
	assert.Nil(t, res.Totals[0].NDR)

	q = acmeQuery()
	q.CustomerIDs = []string{"cus_acme"}
	res, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("81600").Equal(res.Totals[0].Closing))
}

func TestQueryWaterfall_ContractionAndSecondProduct(t *testing.T) {
	repo, ctx := setupWaterfallRepo(t,
		`('e1','t1','e1','cus_e','se','p1','prod_a','2026-01-01','2026-02-01','usd',200,0),`+
			`('e2','t1','e1','cus_e','se','p1','prod_a','2026-02-01',NULL,'usd',120,0),`+
			`('f1','t1','e1','cus_f','sf','p1','prod_a','2026-01-01',NULL,'usd',100,0),`+
			`('f2','t1','e1','cus_f','sf','p1','prod_b','2026-02-10',NULL,'usd',50,0)`)

	byCust, err := repo.QueryWaterfall(ctx, febQuery(types.ARRWaterfallClassifyByCustomer, 10, 0))
	require.NoError(t, err)
	assert.True(t, dec("-80").Equal(byCust.Totals[0].Movements.Contraction))
	assert.True(t, dec("50").Equal(byCust.Totals[0].Movements.Expansion))
	assert.True(t, byCust.Totals[0].Movements.New.IsZero())

	byProd, err := repo.QueryWaterfall(ctx, febQuery(types.ARRWaterfallClassifyByProduct, 10, 0))
	require.NoError(t, err)
	assert.True(t, dec("-80").Equal(byProd.Totals[0].Movements.Contraction))
	assert.True(t, dec("50").Equal(byProd.Totals[0].Movements.New))
	assert.True(t, byProd.Totals[0].Movements.Expansion.IsZero())

	assert.Equal(t, []string{"prod_a 220/-80", "prod_b 50/50"}, rowSummary(byProd.Rows), "prod_a keeps cus_f's unchanged 100")
	assert.True(t, dec("-80").Equal(byProd.Rows[0].Periods[0].Movements.Contraction))
}

func TestQueryWaterfall_MovementsNDRAndPaging(t *testing.T) {
	repo, ctx := setupWaterfallRepo(t,
		`('a1','t1','e1','cus_a','sa','p1','prod_1','2026-01-01','2026-02-01','usd',100,0),`+
			`('a2','t1','e1','cus_a','sa','p1','prod_1','2026-02-01',NULL,'usd',120,0),`+
			`('b1','t1','e1','cus_b','sb','p1','prod_1','2026-01-01','2026-02-01','usd',50,0),`+
			`('c1','t1','e1','cus_c','sc','p1','prod_1','2026-01-01',NULL,'usd',30,0),`+
			`('d1','t1','e1','cus_d','sd','p1','prod_1','2026-02-01',NULL,'usd',40,0)`)

	res, err := repo.QueryWaterfall(ctx, febQuery(types.ARRWaterfallClassifyByCustomer, 2, 0))
	require.NoError(t, err)
	require.Len(t, res.Totals, 1)
	tot := res.Totals[0]
	assert.True(t, dec("180").Equal(tot.Opening))
	assert.True(t, dec("40").Equal(tot.Movements.New))
	assert.True(t, dec("20").Equal(tot.Movements.Expansion))
	assert.True(t, dec("-50").Equal(tot.Movements.Churn))
	assert.True(t, dec("190").Equal(tot.Closing))
	assert.Equal(t, analytics.ARRWaterfallCustomerCounts{Opening: 3, New: 1, Churned: 1, Closing: 3}, tot.Customers)
	require.NotNil(t, tot.NDR)
	assert.Equal(t, "0.8333", tot.NDR.String())
	assert.Equal(t, []string{"cus_a 120/20", "cus_d 40/40"}, rowSummary(res.Rows))
	assert.Equal(t, 4, res.TotalRows)

	q := febQuery(types.ARRWaterfallClassifyByCustomer, 10, 0)
	q.Movement = types.ARRWaterfallMovementChurn
	filtered, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("-50").Equal(filtered.Totals[0].Movements.Churn))
	assert.True(t, filtered.Totals[0].Movements.New.IsZero())
	assert.Equal(t, []string{"cus_b 0/-50"}, rowSummary(filtered.Rows))

	q = febQuery(types.ARRWaterfallClassifyByCustomer, 3, 0)
	rows, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, []string{"cus_a 120/20", "cus_d 40/40", "cus_c 30/0"}, rowSummary(rows.Rows))
	assert.Equal(t, 4, rows.TotalRows)
	q.Offset = 3
	rows, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, []string{"cus_b 0/-50"}, rowSummary(rows.Rows))
	q.Offset = 10
	rows, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.Empty(t, rows.Rows)
	assert.Equal(t, 4, rows.TotalRows)
	q.Offset, q.Movement = 0, types.ARRWaterfallMovementExpansion
	rows, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, []string{"cus_a 120/20"}, rowSummary(rows.Rows))
	assert.Equal(t, 1, rows.TotalRows)

	jan := febQuery(types.ARRWaterfallClassifyByCustomer, 0, 0)
	jan.StartDate, jan.EndDate, jan.IncludeRows = arrDate(2026, 1, 1), arrDate(2026, 1, 31), false
	janRes, err := repo.QueryWaterfall(ctx, jan)
	require.NoError(t, err)
	assert.True(t, janRes.Totals[0].Opening.IsZero())
	assert.Nil(t, janRes.Totals[0].NDR)
	assert.Empty(t, janRes.Rows, "totals only unless rows are asked for")
}

func TestQueryWaterfall_IntraPeriodChangesLongHistoryAndPartialPeriod(t *testing.T) {
	repo, ctx := setupWaterfallRepo(t,
		`('g1','t1','e1','cus_g','sg','p1','prod_a','2026-01-01','2026-02-05','usd',100,0),`+
			`('g2','t1','e1','cus_g','sg','p1','prod_a','2026-02-15',NULL,'usd',300,0),`+
			`('h1','t1','e1','cus_h','sh','p1','prod_a','2022-06-01',NULL,'usd',1000,0),`+
			`('i1','t1','e1','cus_i','si','p1','prod_a','2026-01-01','2026-02-25','usd',50000,0),`+
			`('j1','t1','e1','cus_j','sj','p1','prod_a','2026-02-03','2026-02-10','usd',700,0)`)
	q := febQuery(types.ARRWaterfallClassifyByCustomer, 10, 0)
	q.EndDate = arrDate(2026, 2, 20)

	arr, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	require.Len(t, arr.Totals, 1)
	total := arr.Totals[0]
	assert.True(t, dec("51100").Equal(total.Opening), total.Opening.String())
	assert.True(t, dec("51300").Equal(total.Closing), total.Closing.String())
	assert.True(t, dec("200").Equal(total.Movements.Expansion))
	assert.True(t, total.Movements.Churn.IsZero())
	assert.True(t, total.Movements.New.IsZero())
	assert.Equal(t, 3, total.Customers.Opening)
	assert.Equal(t, 3, total.Customers.Closing)
	assert.Equal(t, []string{"cus_i 50000/0", "cus_h 1000/0", "cus_g 300/200"}, rowSummary(arr.Rows), "cus_j held no ARR at any month end")

	q.Metric = types.ARRWaterfallMetricMRR
	mrr, err := repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("4258.333333333").Equal(mrr.Totals[0].Opening), mrr.Totals[0].Opening.String())
	assert.True(t, dec("4275").Equal(mrr.Totals[0].Closing), mrr.Totals[0].Closing.String())
	assert.True(t, dec("16.666666667").Equal(mrr.Totals[0].Movements.Expansion), mrr.Totals[0].Movements.Expansion.String())
}

func TestQueryWaterfall_BillingCustomerView(t *testing.T) {
	repo, ctx := setupWaterfallRepo(t,
		`('f_parent','t1','e1','cus_legal','sub_parent','plan_anchor','prod_platform','2026-01-01',NULL,'usd',1200,0),`+
			`('f_child_a','t1','e1','cus_brand_a','sub_child_a','plan_addon','prod_seats','2026-01-01',NULL,'usd',6000,0),`+
			`('f_child_b','t1','e1','cus_brand_b','sub_child_b','plan_addon','prod_seats','2026-03-10',NULL,'usd',3000,0),`+
			`('f_solo','t1','e1','cus_solo','sub_solo','plan_addon','prod_seats','2026-01-01',NULL,'usd',500,0),`+
			`('f_child_del','t1','e1','cus_brand_c','sub_child_del','plan_addon','prod_seats','2026-01-01',NULL,'usd',100,0)`,
		`('sub_parent','t1','e1','cus_legal','parent',NULL,'published')`,
		`('sub_child_a','t1','e1','cus_brand_a','grouped_invoicing','sub_parent','published')`,
		`('sub_child_b','t1','e1','cus_brand_b','grouped_invoicing','sub_parent','published')`,
		`('sub_solo','t1','e1','cus_solo','inherited','sub_parent','published')`,
		`('sub_child_del','t1','e1','cus_brand_c','grouped_invoicing','sub_parent','deleted')`)

	res, err := repo.QueryWaterfall(ctx, acmeQuery())
	require.NoError(t, err)
	tot := res.Totals[0]
	assert.True(t, dec("7800").Equal(tot.Opening), tot.Opening)
	assert.True(t, dec("3000").Equal(tot.Movements.New), tot.Movements.New)
	assert.True(t, tot.Movements.Expansion.IsZero(), tot.Movements.Expansion)
	assert.Equal(t, analytics.ARRWaterfallCustomerCounts{Opening: 4, New: 1, Closing: 5}, tot.Customers)
	assert.Equal(t, []string{
		"cus_brand_a 6000/0", "cus_brand_b 3000/3000", "cus_legal 1200/0", "cus_solo 500/0", "cus_brand_c 100/0",
	}, rowSummary(res.Rows))

	q := acmeQuery()
	q.CustomerView = types.ARRWaterfallCustomerViewBilling
	res, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	tot = res.Totals[0]
	assert.True(t, dec("7800").Equal(tot.Opening), tot.Opening)
	assert.True(t, tot.Movements.New.IsZero(), tot.Movements.New)
	assert.True(t, dec("3000").Equal(tot.Movements.Expansion), tot.Movements.Expansion)
	assert.True(t, dec("10800").Equal(tot.Closing), tot.Closing)
	assert.Equal(t, analytics.ARRWaterfallCustomerCounts{Opening: 3, Closing: 3}, tot.Customers)
	assert.Equal(t, []string{"cus_legal 10200/3000", "cus_solo 500/0", "cus_brand_c 100/0"}, rowSummary(res.Rows))

	q.CustomerIDs = []string{"cus_legal"}
	res, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("10200").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
	q.CustomerView = types.ARRWaterfallCustomerViewSubscription
	res, err = repo.QueryWaterfall(ctx, q)
	require.NoError(t, err)
	assert.True(t, dec("1200").Equal(res.Totals[0].Closing), res.Totals[0].Closing)
}
