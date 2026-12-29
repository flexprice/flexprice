package clickhouse

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	chstore "github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reports skip FINAL; read merged parts.
func mergeTables(t *testing.T, admin *chstore.ClickHouseStore, db string, tables ...string) {
	t.Helper()
	for _, table := range tables {
		require.NoError(t, admin.GetConn().Exec(context.Background(), "OPTIMIZE TABLE "+db+"."+table+" FINAL"))
	}
}

func TestReportsRepository_RunsBillingQuery(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_it_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.invoices (
		id String, tenant_id String, environment_id String, status String,
		invoice_status String, invoice_type String, customer_id String, currency String,
		total Decimal(20, 9), finalized_at DateTime64(6),
		period_start DateTime64(6) DEFAULT finalized_at, issue_date DateTime64(6) DEFAULT finalized_at,
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))
	baseCols := `(id, tenant_id, environment_id, status, invoice_status, invoice_type, customer_id, currency, total, finalized_at, _peerdb_is_deleted, _peerdb_version)`
	ins := `INSERT INTO ` + db + `.invoices ` + baseCols + ` VALUES `
	require.NoError(t, admin.GetConn().Exec(ctx, ins+
		`('i1','t1','e1','published','FINALIZED','SUBSCRIPTION','c1','usd',10,'2026-09-05 00:00:00',0,1),`+
		`('i1','t1','e1','published','FINALIZED','SUBSCRIPTION','c1','usd',10,'2026-09-05 00:00:00',0,2),`+
		`('i2','t1','e1','published','FINALIZED','SUBSCRIPTION','c2','inr',5,'2026-09-06 00:00:00',0,1),`+
		`('i3','t1','e1','published','DRAFT','SUBSCRIPTION','c1','usd',99,'2026-09-06 00:00:00',0,1),`+
		`('i4','t2','e1','published','FINALIZED','SUBSCRIPTION','c9','usd',77,'2026-09-06 00:00:00',0,1),`+
		`('i5','t1','e1','published','FINALIZED','SUBSCRIPTION','c1','usd',33,'1970-01-01 00:00:00',0,1),`+
		`('i6','t1','e1','published','FINALIZED','SUBSCRIPTION','c1','usd',44,'2026-09-07 00:00:00',1,1),`+
		`('i7','t1','e1','published','FINALIZED','SUBSCRIPTION','c3','usd',70,'2026-08-10 00:00:00',0,1),`+
		`('i7','t1','e1','published','VOIDED','SUBSCRIPTION','c3','usd',70,'2026-08-10 00:00:00',0,2),`+
		`('i8','t1','e1','published','FINALIZED','SUBSCRIPTION','c1','usd',2,'2026-08-20 00:00:00',0,1),`+
		`('i9','t1','e1','published','FINALIZED','SUBSCRIPTION','c4','usd',4,'2026-08-15 00:00:00',0,1)`))
	// Finalized later than the period it bills for.
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices
		(id, tenant_id, environment_id, status, invoice_status, invoice_type, customer_id, currency, total, finalized_at, period_start, issue_date, _peerdb_is_deleted, _peerdb_version) VALUES
		('i10','t1','e1','published','FINALIZED','SUBSCRIPTION','c5','usd',100,'2026-10-02 00:00:00','2026-09-15 00:00:00','2026-09-15 00:00:00',0,1),
		('i11','t1','e1','published','FINALIZED','ONE_OFF','c6','usd',7,'2026-10-03 00:00:00','1970-01-01 00:00:00','2026-08-25 00:00:00',0,1),
		('i12','t1','e1','published','FINALIZED','SUBSCRIPTION','c7','usd',50,'2026-09-10 00:00:00','2026-07-01 00:00:00','2026-07-01 00:00:00',0,1)`))
	mergeTables(t, admin, db, "invoices")

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)
	require.True(t, repo.Enabled())

	var filters []*analytics.Filter
	runFor := func(tenantID string, shape types.Shape, grain types.Grain, dims ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family:     types.FamilyBilling,
			Shape:      shape,
			Metrics:    []types.Metric{types.MetricInvoiceTotal},
			Dimensions: dims,
			Filters:    filters,
			Time: analytics.TimeSpec{
				From:  time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
				To:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
				Grain: grain,
			},
		}
		res, err := repo.RunReport(ctx, rv, tenantID, "e1")
		require.NoError(t, err)
		return res.Rows
	}
	run := func(shape types.Shape, grain types.Grain, dims ...string) [][]string {
		return runFor("t1", shape, grain, dims...)
	}

	// Dedup, status, tenant, and epoch filters; issue_date attribution.
	assert.Equal(t, [][]string{{"inr", "5"}, {"usd", "123"}}, run(types.ShapeScalar, ""))

	// Invoices issued outside the selected window are excluded.
	assert.Equal(t, [][]string{
		{"2026-08-01T00:00:00Z", "usd", "13"},
		{"2026-09-01T00:00:00Z", "inr", "5"},
		{"2026-09-01T00:00:00Z", "usd", "110"},
	}, run(types.ShapeTimeseries, types.GrainMonth))

	assert.Equal(t, [][]string{
		{"c5", "usd", "100"},
		{"c1", "usd", "12"},
		{"c6", "usd", "7"},
		{"c2", "inr", "5"},
		{"c4", "usd", "4"},
	}, run(types.ShapeBreakdown, "", "customer_id"))

	filters = []*analytics.Filter{{Field: "customer_id", Op: types.IN, Value: []string{"c2"}}}
	assert.Equal(t, [][]string{{"inr", "5"}}, run(types.ShapeScalar, ""))
	filters = nil

	// Filter values match literally: escape sequences are not decoded and a trailing backslash is data.
	require.NoError(t, admin.GetConn().Exec(ctx, ins+`('i13','t3','e1','published','FINALIZED','SUBSCRIPTION','c\\x32','usd',8,'2026-09-05 00:00:00',0,1)`))
	filters = []*analytics.Filter{{Field: "customer_id", Op: types.IN, Value: []string{`c\x32`}}}
	assert.Empty(t, run(types.ShapeScalar, ""))
	assert.Equal(t, [][]string{{"usd", "8"}}, runFor("t3", types.ShapeScalar, ""))
	filters = []*analytics.Filter{{Field: "customer_id", Op: types.IN, Value: []string{`c2\`}}}
	assert.Empty(t, run(types.ShapeScalar, ""))
	filters = nil

	weekly := run(types.ShapeTimeseries, types.GrainWeek)
	require.NotEmpty(t, weekly)
	for _, r := range weekly {
		assert.True(t, strings.HasSuffix(r[0], "T00:00:00Z"), r[0])
		bucket, err := time.Parse(time.RFC3339, r[0])
		require.NoError(t, err)
		assert.Equal(t, time.Monday, bucket.Weekday())
	}

	runCmp := func(shape types.Shape, grain types.Grain, compare string, dims ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: shape, Metrics: []types.Metric{types.MetricInvoiceTotal}, Dimensions: dims,
			Time:    analytics.TimeSpec{From: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Grain: grain},
			Compare: compare,
		}
		res, err := repo.RunReport(ctx, rv, "t1", "e1")
		require.NoError(t, err)
		return res.Rows
	}

	assert.Equal(t, [][]string{{"inr", "5", "0"}, {"usd", "110", "13"}}, runCmp(types.ShapeScalar, "", "previous_period"))
	assert.Equal(t, [][]string{
		{"2026-09-01T00:00:00Z", "inr", "5", "0"},
		{"2026-09-01T00:00:00Z", "usd", "110", "13"},
	}, runCmp(types.ShapeTimeseries, types.GrainMonth, "previous_period"))
	assert.Contains(t, runCmp(types.ShapeTimeseries, types.GrainDay, "previous_period"), []string{"2026-09-20T00:00:00Z", "usd", "0", "2"})
	byCustomer := runCmp(types.ShapeBreakdown, "", "previous_period", "customer_id")
	assert.Contains(t, byCustomer, []string{"c1", "usd", "10", "2"})
	assert.Contains(t, byCustomer, []string{"c4", "usd", "0", "4"})

	arpuCmp := func(shape types.Shape) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: shape, Metrics: []types.Metric{types.MetricARPU},
			Time:    analytics.TimeSpec{From: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Grain: types.GrainMonth},
			Compare: "previous_period",
		}
		res, err := repo.RunReport(ctx, rv, "t1", "e1")
		require.NoError(t, err)
		return res.Rows
	}
	// Sep 110/2, Aug 13/3; inr no prior.
	rows := arpuCmp(types.ShapeScalar)
	require.Len(t, rows, 2)
	assert.Equal(t, []string{"inr", "5", ""}, rows[0])
	assert.Equal(t, "usd", rows[1][0])
	assert.Equal(t, "55", rows[1][1])
	assert.Equal(t, "4.333333333", rows[1][2])
}

func TestReportsRepository_GenericReports(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_gen_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.invoices (
		id String, tenant_id String, environment_id String, status String,
		invoice_status String, payment_status String, customer_id String, currency String,
		amount_remaining Decimal(20, 9), amount_paid Decimal(20, 9),
		finalized_at DateTime64(6), due_date DateTime64(6), issue_date DateTime64(6), paid_at DateTime64(6),
		total Decimal(20, 9), period_start DateTime64(6),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.wallet_transactions (
		id String, tenant_id String, environment_id String, status String,
		type String, transaction_status String, transaction_reason String,
		customer_id String, currency String, amount Decimal(20, 9), credit_amount Decimal(20, 9), conversion_rate Nullable(Decimal(10, 5)), created_at DateTime64(6), consumption_breakdown Nullable(String),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))

	epoch := "1970-01-01 00:00:00"
	future := time.Now().UTC().AddDate(0, 0, 10).Format("2006-01-02 15:04:05")
	d10 := time.Now().UTC().AddDate(0, 0, -10).Format("2006-01-02 15:04:05")
	d100 := time.Now().UTC().AddDate(0, 0, -100).Format("2006-01-02 15:04:05")
	inv := func(id, invStatus, pay, cust string, remaining, paid int, due, issue, paidAt string) string {
		return fmt.Sprintf("('%s','t1','e1','published','%s','%s','%s','usd',%d,%d,'2026-09-01 00:00:00','%s','%s','%s',%d,'%s',0,1)",
			id, invStatus, pay, cust, remaining, paid, due, issue, paidAt, remaining+paid, epoch)
	}
	unpaid := func(id, invStatus, cust string, total int, period string) string {
		return fmt.Sprintf("('%s','t1','e1','published','%s','PENDING','%s','usd',0,0,'2026-09-01 00:00:00','%s','%s','%s',%d,'%s',0,1)",
			id, invStatus, cust, epoch, epoch, epoch, total, period)
	}
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices VALUES `+strings.Join([]string{
		inv("a1", "FINALIZED", "PENDING", "c1", 30, 0, epoch, epoch, epoch),
		inv("a2", "FINALIZED", "PENDING", "c1", 70, 0, future, epoch, epoch),
		inv("a3", "FINALIZED", "SUCCEEDED", "c1", 0, 5, d10, epoch, epoch),
		inv("a4", "DRAFT", "PENDING", "c1", 500, 0, d10, epoch, epoch),
		inv("a5", "FINALIZED", "PENDING", "c2", 11, 0, d10, epoch, epoch),
		inv("a6", "FINALIZED", "PENDING", "c2", 13, 0, d100, epoch, epoch),
		inv("p1", "FINALIZED", "SUCCEEDED", "c1", 0, 100, epoch, "2026-09-01 00:00:00", "2026-09-11 00:00:00"),
		inv("p2", "FINALIZED", "SUCCEEDED", "c1", 0, 50, epoch, "2026-09-05 00:00:00", "2026-09-25 00:00:00"),
		inv("p3", "FINALIZED", "OVERPAID", "c2", 0, 30, epoch, epoch, "2026-09-13 00:00:00"),
		unpaid("b1", "FINALIZED", "c3", 200, "2026-09-15 00:00:00"),
		unpaid("b2", "FINALIZED", "c3", 100, "2026-09-16 00:00:00"),
		unpaid("b3", "FINALIZED", "c4", 60, "2026-09-17 00:00:00"),
		unpaid("b4", "DRAFT", "c5", 999, "2026-09-18 00:00:00"),
	}, ",")))

	tx := func(id, typ, st, reason string, amount int) string {
		return fmt.Sprintf("('%s','t1','e1','published','%s','%s','%s','c1','usd',%d,%d,1,'2026-09-10 00:00:00','[]',0,1)", id, typ, st, reason, amount, amount)
	}
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.wallet_transactions VALUES `+strings.Join([]string{
		tx("w1", "credit", "completed", "PURCHASED_CREDIT_DIRECT", 50),
		tx("w2", "credit", "completed", "FREE_CREDIT_GRANT", 10),
		tx("w3", "credit", "failed", "PURCHASED_CREDIT_INVOICED", 99),
		tx("w4", "credit", "completed", "CREDIT_NOTE", 7),
		tx("w6", "debit", "completed", "CREDIT_EXPIRED", 5),
		tx("w7", "debit", "completed", "INVOICE_PAYMENT", 3),
		`('w5','t1','e1','published','debit','completed','INVOICE_PAYMENT','c1','usd',12,12,1,'2026-09-10 00:00:00','[{"credit_transaction_id":"w1","credits":8},{"credit_transaction_id":"w2","credits":4}]',0,1)`,
		// Prepaid credits applied to an invoice count as consumption.
		`('w8','t1','e1','published','debit','completed','CREDIT_ADJUSTMENT','c1','usd',6,6,1,'2026-09-10 00:00:00','[{"credit_transaction_id":"w2","credits":6}]',0,1)`,
	}, ",")))
	mergeTables(t, admin, db, "invoices", "wallet_transactions")

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)

	run := func(metric types.Metric, shape types.Shape, dims ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: shape, Metrics: []types.Metric{metric}, Dimensions: dims,
			Time: analytics.TimeSpec{
				From: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
				To:   time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			},
		}
		res, err := repo.RunReport(ctx, rv, "t1", "e1")
		require.NoError(t, err)
		return res.Rows
	}

	// Snapshot ignores the window.
	assert.Equal(t, [][]string{{"usd", "124"}}, run(types.MetricTotalReceivables, types.ShapeScalar))

	aging := map[string]string{}
	for _, r := range run(types.MetricReceivablesAging, types.ShapeBreakdown, "aging_bucket") {
		aging[r[0]] = r[2]
	}
	assert.Equal(t, map[string]string{"No due date": "30", "Current": "70", "1-30": "11", "90+": "13"}, aging)

	assert.Equal(t, [][]string{{"usd", "15"}}, run(types.MetricDaysToPay, types.ShapeScalar))

	assert.ElementsMatch(t, [][]string{
		{"FREE_CREDIT_GRANT", "usd", "10"},
		{"PURCHASED_CREDIT_DIRECT", "usd", "50"},
	}, run(types.MetricCreditTopups, types.ShapeBreakdown, "transaction_reason"))

	assert.ElementsMatch(t, [][]string{{"free", "usd", "10"}, {"paid", "usd", "11"}}, run(types.MetricCreditConsumption, types.ShapeScalar))

	assert.Equal(t, [][]string{{"usd", "90"}}, run(types.MetricARPUPaid, types.ShapeScalar))

	// Only p1 and p2 are issued in Sep: 150 over 1 customer.
	assert.Equal(t, [][]string{{"usd", "150"}}, run(types.MetricARPU, types.ShapeScalar))
	monthly := &analytics.ResolvedView{
		Family: types.FamilyBilling, Shape: types.ShapeTimeseries, Metrics: []types.Metric{types.MetricARPU},
		Time: analytics.TimeSpec{
			From:  time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			To:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			Grain: types.GrainMonth,
		},
	}
	mres, err := repo.RunReport(ctx, monthly, "t1", "e1")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"2026-09-01T00:00:00Z", "usd", "150"}}, mres.Rows)
}

func TestReportsRepository_CustomReports(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_cus_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.invoices (
		id String, tenant_id String, environment_id String, status String,
		invoice_status String, currency String, total Decimal(20, 9), finalized_at DateTime64(6),
		period_start DateTime64(6), issue_date DateTime64(6),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.credit_notes (
		id String, tenant_id String, environment_id String, status String,
		credit_note_status String, currency String, total_amount Decimal(20, 8),
		created_at DateTime64(6), finalized_at DateTime64(6),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.subscriptions (
		id String, tenant_id String, environment_id String, status String,
		customer_id String, currency String, subscription_status String,
		start_date DateTime64(6), end_date DateTime64(6), cancelled_at DateTime64(6),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))

	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices VALUES
		('i1','t1','e1','published','FINALIZED','usd',100,'2026-09-10 00:00:00','2026-09-10 00:00:00','2026-09-10 00:00:00',0,1),
		('i2','t1','e1','published','DRAFT','usd',500,'2026-09-10 00:00:00','2026-09-10 00:00:00','2026-09-10 00:00:00',0,1),
		('i3','t1','e1','published','FINALIZED','usd',30,'2026-10-05 00:00:00','2026-09-20 00:00:00','2026-09-20 00:00:00',0,1),
		('i4','t1','e1','published','FINALIZED','usd',8,'2026-09-02 00:00:00','1970-01-01 00:00:00','2026-10-08 00:00:00',0,1),
		('i5','t1','e1','published','FINALIZED','usd',40,'2026-10-05 00:00:00','2026-09-25 00:00:00','2026-10-05 00:00:00',0,1)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.credit_notes VALUES
		('n1','t1','e1','published','FINALIZED','usd',20,'2026-09-12 00:00:00','2026-09-12 00:00:00',0,1),
		('n2','t1','e1','published','FINALIZED','usd',15,'2026-10-03 00:00:00','2026-10-03 00:00:00',0,1),
		('n3','t1','e1','published','DRAFT','usd',99,'2026-09-12 00:00:00','1970-01-01 00:00:00',0,1)`))

	epoch := "1970-01-01 00:00:00"
	sub := func(id, cust, st, start, end, cancelled string) string {
		return fmt.Sprintf("('%s','t1','e1','published','%s','usd','%s','%s','%s','%s',0,1)", id, cust, st, start, end, cancelled)
	}
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.subscriptions VALUES `+strings.Join([]string{
		sub("s1", "c1", "active", "2026-01-01 00:00:00", epoch, epoch),
		sub("s2", "c1", "active", "2026-08-15 00:00:00", epoch, epoch),
		sub("s3", "c2", "trialing", "2026-08-20 00:00:00", epoch, epoch),
		sub("s4", "c3", "cancelled", "2026-01-01 00:00:00", epoch, "2026-09-15 00:00:00"),
		sub("s5", "c4", "active", "2026-10-05 00:00:00", epoch, epoch),
		sub("s6", "c5", "cancelled", "2026-01-01 00:00:00", "2026-09-20 00:00:00", epoch),
		sub("s7", "c6", "cancelled", "2026-01-01 00:00:00", epoch, epoch),
		sub("s8", "c7", "cancelled", "2026-01-01 00:00:00", epoch, "2026-07-15 00:00:00"),
		sub("s9", "c8", "active", "2026-01-01 00:00:00", epoch, "2026-09-10 00:00:00"),
	}, ",")))
	mergeTables(t, admin, db, "invoices", "credit_notes", "subscriptions")

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)

	run := func(metric types.Metric, shape types.Shape, from, to time.Time, compare ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: shape, Metrics: []types.Metric{metric},
			Time: analytics.TimeSpec{From: from, To: to, Grain: types.GrainMonth},
		}
		if len(compare) > 0 {
			rv.Compare = compare[0]
		}
		res, err := repo.RunReport(ctx, rv, "t1", "e1")
		require.NoError(t, err)
		return res.Rows
	}
	sep := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	oct := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	// Invoices by issue date (i3 issued Sep, finalized Oct; i4 issued Oct, finalized Sep), credit notes by finalization.
	assert.Equal(t, [][]string{
		{"2026-09-01T00:00:00Z", "usd", "110"},
		{"2026-10-01T00:00:00Z", "usd", "33"},
	}, run(types.MetricNetBilling, types.ShapeTimeseries, sep, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
	assert.Equal(t, [][]string{
		{"2026-09-01T00:00:00Z", "usd", "130"},
		{"2026-10-01T00:00:00Z", "usd", "48"},
	}, run(types.MetricInvoiceTotal, types.ShapeTimeseries, sep, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
	assert.Equal(t, [][]string{{"usd", "48", "130"}},
		run(types.MetricInvoiceTotal, types.ShapeScalar, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), "previous_period"))

	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	// c1, c2, c8 open; c3 cancelled_at, c5 end_date mid-window.
	// c8 has a scheduled cancellation that has not fired.
	assert.Equal(t, [][]string{{"usd", "5"}}, run(types.MetricActiveCustomers, types.ShapeScalar, sep, oct))
	// Cancelled and ended subs drop out; c4 starts.
	assert.Equal(t, [][]string{{"usd", "4"}}, run(types.MetricActiveCustomers, types.ShapeScalar, oct, nov))
	// Both bounded intervals ended before window.
	assert.Equal(t, [][]string{{"usd", "3"}}, run(types.MetricActiveCustomers, types.ShapeScalar, late, oct))
}

func TestReportsRepository_EventsVolume(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_evt_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.meter_usage (
		id String, tenant_id String, environment_id String, external_customer_id String,
		meter_id String, event_name String, timestamp DateTime, qty_total Decimal(18, 8)
	) ENGINE = MergeTree PARTITION BY toYYYYMMDD(timestamp)
	ORDER BY (tenant_id, environment_id, external_customer_id, meter_id, timestamp, id)`))

	n := 0
	row := func(tenant, env, meter, ts string) string {
		n++
		return fmt.Sprintf("('e%d','%s','%s','c1','%s','evt','%s',1)", n, tenant, env, meter, ts)
	}
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.meter_usage VALUES `+strings.Join([]string{
		row("t1", "e1", "m1", "2026-09-01 00:00:00"),
		row("t1", "e1", "m1", "2026-09-01 12:00:00"),
		row("t1", "e1", "m2", "2026-09-01 23:59:59"),
		row("t1", "e1", "m1", "2026-09-02 08:00:00"),
		row("t1", "e1", "m1", "2026-09-08 00:00:00"),
		row("t1", "e1", "m2", "2026-09-30 23:59:59"),
		row("t1", "e1", "m1", "2026-10-01 00:00:00"),
		row("t1", "e1", "m1", "2026-08-31 23:59:59"),
		row("t1", "e2", "m1", "2026-09-01 10:00:00"),
		row("t2", "e1", "m1", "2026-09-01 10:00:00"),
	}, ",")))

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)

	run := func(tenant string, shape types.Shape, grain types.Grain, limit int, filters []*analytics.Filter, dims ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: shape, Metrics: []types.Metric{types.MetricEventsVolume},
			Dimensions: dims, Filters: filters, Limit: limit,
			Time: analytics.TimeSpec{
				From:  time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
				To:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
				Grain: grain,
			},
		}
		res, err := repo.RunReport(ctx, rv, tenant, "e1")
		require.NoError(t, err)
		return res.Rows
	}

	assert.Equal(t, [][]string{
		{"2026-09-01T00:00:00Z", "3"},
		{"2026-09-02T00:00:00Z", "1"},
		{"2026-09-08T00:00:00Z", "1"},
		{"2026-09-30T00:00:00Z", "1"},
	}, run("t1", types.ShapeTimeseries, types.GrainDay, 0, nil))
	assert.Equal(t, [][]string{
		{"2026-08-31T00:00:00Z", "4"},
		{"2026-09-07T00:00:00Z", "1"},
		{"2026-09-28T00:00:00Z", "1"},
	}, run("t1", types.ShapeTimeseries, types.GrainWeek, 0, nil))
	assert.Equal(t, [][]string{{"2026-09-01T00:00:00Z", "6"}}, run("t1", types.ShapeTimeseries, types.GrainMonth, 0, nil))
	assert.Equal(t, [][]string{
		{"2026-09-01T00:00:00Z", "m1", "2"},
		{"2026-09-01T00:00:00Z", "m2", "1"},
		{"2026-09-02T00:00:00Z", "m1", "1"},
		{"2026-09-08T00:00:00Z", "m1", "1"},
		{"2026-09-30T00:00:00Z", "m2", "1"},
	}, run("t1", types.ShapeTimeseries, types.GrainDay, 0, nil, "meter_id"))

	assert.Equal(t, [][]string{{"m1", "4"}, {"m2", "2"}}, run("t1", types.ShapeBreakdown, "", 0, nil, "meter_id"))
	assert.Equal(t, [][]string{{"m1", "4"}}, run("t1", types.ShapeBreakdown, "", 1, nil, "meter_id"))
	only2 := []*analytics.Filter{{Field: "meter_id", Op: types.IN, Value: []string{"m2", "nope"}}}
	assert.Equal(t, [][]string{{"m2", "2"}}, run("t1", types.ShapeBreakdown, "", 0, only2, "meter_id"))

	assert.Equal(t, [][]string{{"m1", "1"}}, run("t2", types.ShapeBreakdown, "", 0, nil, "meter_id"))
	assert.Empty(t, run("t3", types.ShapeBreakdown, "", 0, nil, "meter_id"))
}

func TestReportsRepository_CheckoutReports(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_checkout_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.checkout_sessions (
		id String, tenant_id String, environment_id String, status String,
		customer_id String, action String, checkout_status String, payment_provider String,
		provider_result Nullable(String), cancelled_at Nullable(DateTime64(6)), created_at DateTime64(6),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))

	row := func(id, tenant, action, st, provider, result, cancelled, created string, deleted int) string {
		return fmt.Sprintf("('%s','%s','e1','published','c1','%s','%s','%s',%s,%s,'%s',%d,1)",
			id, tenant, action, st, provider, result, cancelled, created, deleted)
	}
	page := `'{"url":"https://pay"}'`
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.checkout_sessions VALUES `+strings.Join([]string{
		row("s1", "t1", "create_subscription", "completed", "stripe", page, "NULL", "2026-09-02 00:00:00", 0),
		row("s2", "t1", "create_subscription", "completed", "razorpay", page, "NULL", "2026-09-03 00:00:00", 0),
		row("s3", "t1", "wallet_topup", "pending", "stripe", page, "NULL", "2026-09-04 00:00:00", 0),
		row("s4", "t1", "wallet_topup", "failed", "stripe", page, "NULL", "2026-09-05 00:00:00", 0),
		row("s5", "t1", "wallet_topup", "failed", "razorpay", "'null'", "NULL", "2026-09-06 00:00:00", 0),
		row("s6", "t1", "pay_invoice", "expired", "stripe", page, "'2026-09-08 00:00:00'", "2026-09-07 00:00:00", 0),
		row("s7", "t1", "pay_invoice", "expired", "stripe", page, "NULL", "2026-09-08 00:00:00", 0),
		row("s8", "t1", "pay_invoice", "expired", "razorpay", "NULL", "NULL", "2026-09-09 00:00:00", 0),
		row("s12", "t1", "pay_invoice", "cancelled", "razorpay", "NULL", "NULL", "2026-09-09 00:00:00", 0),
		// Outside the window, deleted, or another tenant.
		row("s9", "t1", "pay_invoice", "completed", "stripe", page, "NULL", "2026-08-20 00:00:00", 0),
		row("s10", "t1", "pay_invoice", "completed", "stripe", page, "NULL", "2026-09-10 00:00:00", 1),
		row("s11", "t2", "pay_invoice", "completed", "stripe", page, "NULL", "2026-09-10 00:00:00", 0),
	}, ",")))
	mergeTables(t, admin, db, "checkout_sessions")
	// A newer, unmerged version: s3 is now paid and must count once.
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.checkout_sessions VALUES
		('s3','t1','e1','published','c1','wallet_topup','completed','stripe',`+page+`,NULL,'2026-09-04 00:00:00',0,2)`))

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)

	run := func(metric types.Metric, shape types.Shape, compare string, dims ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: shape, Metrics: []types.Metric{metric}, Dimensions: dims, Compare: compare,
			Time: analytics.TimeSpec{
				From:  time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
				To:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
				Grain: types.GrainMonth,
			},
		}
		res, err := repo.RunReport(ctx, rv, "t1", "e1")
		require.NoError(t, err)
		return res.Rows
	}

	assert.ElementsMatch(t, [][]string{
		{"paid", "3"},
		{"payment_failed", "1"},
		{"setup_failed", "1"},
		{"cancelled", "2"},
		{"abandoned", "2"},
	}, run(types.MetricCheckoutSessions, types.ShapeBreakdown, "", "checkout_outcome"))

	assert.Equal(t, [][]string{{"9", "1"}}, run(types.MetricCheckoutSessions, types.ShapeScalar, "previous_period"))
	assert.Equal(t, [][]string{{"0.3333333333333333", "1"}}, run(types.MetricCheckoutConversion, types.ShapeScalar, "previous_period"))
	assert.ElementsMatch(t, [][]string{
		{"stripe", "0.4"},
		{"razorpay", "0.25"},
	}, run(types.MetricCheckoutConversion, types.ShapeBreakdown, "", "payment_provider"))
}

func TestReportsRepository_PaymentReports(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_payments_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	for _, ddl := range []string{
		`CREATE TABLE ` + db + `.payments (
			id String, tenant_id String, environment_id String, status String,
			destination_id String, payment_status String, payment_method_type String, payment_gateway String,
			currency String, amount Decimal(20, 9), metadata Nullable(String), created_at DateTime64(6),
			succeeded_at Nullable(DateTime64(6)),
			_peerdb_is_deleted UInt8, _peerdb_version Int64
		) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`,
		`CREATE TABLE ` + db + `.refunds (
			id String, tenant_id String, environment_id String, status String, refund_status String,
			refund_reason String, payment_gateway String, currency String, amount Decimal(20, 9),
			settled_amount Decimal(20, 9), succeeded_at Nullable(DateTime64(6)), _peerdb_is_deleted UInt8, _peerdb_version Int64
		) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`,
		`CREATE TABLE ` + db + `.payment_attempts (
			id String, tenant_id String, environment_id String, status String, payment_id String, payment_status String,
			attempt_number Int64, error_message Nullable(String), error_details Nullable(String), created_at DateTime64(6),
			_peerdb_is_deleted UInt8, _peerdb_version Int64
		) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`,
		`CREATE TABLE ` + db + `.checkout_sessions (
			id String, tenant_id String, environment_id String, status String, checkout_payment_id String,
			_peerdb_is_deleted UInt8, _peerdb_version Int64
		) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`,
		`CREATE TABLE ` + db + `.invoices (
			id String, tenant_id String, environment_id String, status String, billing_reason String, metadata Nullable(String),
			_peerdb_is_deleted UInt8, _peerdb_version Int64
		) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`,
	} {
		require.NoError(t, admin.GetConn().Exec(ctx, ddl))
	}
	pay := func(id, inv, st, method, meta string, amount int, status string) string {
		succeeded := "NULL"
		if st == "SUCCEEDED" {
			succeeded = "'2026-09-20 00:00:00'"
		}
		return fmt.Sprintf("('%s','t1','e1','%s','%s','%s','%s','stripe','usd',%d,%s,'2026-09-10 00:00:00',%s,0,1)",
			id, status, inv, st, method, amount, meta, succeeded)
	}
	auto := `'{"payment_trigger":"invoice_auto_charge"}'`
	legacyAuto := `'{"payment_source":"subscription_auto_payment"}'`
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.payments VALUES `+strings.Join([]string{
		pay("p1", "i1", "SUCCEEDED", "PAYMENT_LINK", "NULL", 100, "published"),
		pay("p2", "i1", "PENDING", "PAYMENT_LINK", "NULL", 100, "published"),
		pay("p3", "i2", "SUCCEEDED", "CARD", auto, 40, "published"),
		pay("p4", "i2", "FAILED", "CARD", legacyAuto, 40, "published"),
		pay("p5", "i3", "PROCESSING", "PAYMENT_LINK", "NULL", 25, "published"),
		pay("p6", "i4", "SUCCEEDED", "OFFLINE", "NULL", 7, "published"),
		pay("p7", "i1", "INITIATED", "PAYMENT_LINK", "NULL", 100, "archived"),
		pay("p8", "i1", "archived", "PAYMENT_LINK", "NULL", 100, "published"),
		pay("p9", "i5", "SUCCEEDED", "CARD", "NULL", 10, "published"),
		pay("p10", "i6", "FAILED", "CARD", "NULL", 20, "published"),
		pay("p11", "i7", "SUCCEEDED", "CARD", auto, 30, "published"),
		pay("p12", "i_gone", "SUCCEEDED", "CARD", "NULL", 5, "published"),
		pay("p13", "i4", "SUCCEEDED", "PAYMENT_LINK", `'{"payment_source":"paddle_external"}'`, 3, "published"),
	}, ",")))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.checkout_sessions VALUES
		('cs1','t1','e1','published','p1',0,1), ('cs2','t1','e1','published','p2',0,1), ('cs3','t2','e1','published','p6',0,1)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices VALUES
		('i1','t1','e1','published','SUBSCRIPTION_CREATE',NULL,0,1), ('i2','t1','e1','published','SUBSCRIPTION_CYCLE',NULL,0,1),
		('i3','t1','e1','published','SUBSCRIPTION_CYCLE',NULL,0,1), ('i4','t1','e1','published','MANUAL',NULL,0,1),
		('i5','t1','e1','published','','{"wallet_transaction_id":"wtx_1"}',0,1), ('i6','t1','e1','published','SUBSCRIPTION_UPDATE',NULL,0,1),
		('i7','t1','e1','deleted','SUBSCRIPTION_CREATE',NULL,0,1)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.refunds VALUES
		('r1','t1','e1','published','SUCCEEDED','DUPLICATE','stripe','usd',15,15,'2026-09-25 00:00:00',0,1),
		('r2','t1','e1','published','FAILED','DUPLICATE','stripe','usd',99,0,NULL,0,1),
		('r3','t1','e1','published','SUCCEEDED','OTHER','','usd',5,0,'2026-09-26 00:00:00',0,1),
		('r4','t1','e1','published','SUCCEEDED','DUPLICATE','stripe','usd',20,12,'2026-09-27 00:00:00',0,1)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.payment_attempts VALUES
		('a1','t1','e1','published','p4','FAILED',1,NULL,'{"code":"BAD_REQUEST_ERROR","source":"bank","reason":"card_declined"}','2026-09-10 00:00:00',0,1),
		('a2','t1','e1','published','p10','FAILED',1,NULL,'{"code":"card_declined","source":"card_error","reason":"insufficient_funds"}','2026-09-10 00:00:00',0,1),
		('a3','t1','e1','published','p3','FAILED',1,'timeout',NULL,'2026-09-10 06:00:00',0,1),
		('a4','t1','e1','published','p3','SUCCEEDED',2,NULL,NULL,'2026-09-11 00:00:00',0,1),
		('a5','t1','e1','published','p1','FAILED',1,NULL,'{"source":"customer","reason":"payment_cancelled"}','2026-09-10 00:00:00',0,1),
		('a6','t1','e1','published','p6','FAILED',1,NULL,NULL,'2026-09-10 00:00:00',0,1)`))
	mergeTables(t, admin, db, "payments", "payment_attempts", "checkout_sessions", "invoices", "refunds")
	// Newer, unmerged versions: p5 is now paid, and a second copy of i2 must not double its payments.
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.payments VALUES
		('p5','t1','e1','published','i3','SUCCEEDED','PAYMENT_LINK','stripe','usd',25,NULL,'2026-09-10 00:00:00','2026-09-21 00:00:00',0,2)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices VALUES ('i2','t1','e1','published','SUBSCRIPTION_CYCLE',NULL,0,2)`))

	cfg := &config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}
	repo, err := NewReportsRepository(cfg, nil, nil)
	require.NoError(t, err)
	run := func(metric types.Metric, dims ...string) [][]string {
		rv := &analytics.ResolvedView{
			Family: types.FamilyBilling, Shape: types.ShapeBreakdown, Metrics: []types.Metric{metric}, Dimensions: dims,
			Time: analytics.TimeSpec{From: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)},
		}
		res, err := repo.RunReport(ctx, rv, "t1", "e1")
		require.NoError(t, err)
		return res.Rows
	}

	// Archived payments are left out, by status or payment_status; checkout payments count by their invoice.
	assert.ElementsMatch(t, [][]string{
		{"new_subscription", "payment_link", "paid", "usd", "1"},
		{"new_subscription", "payment_link", "pending", "usd", "1"},
		{"renewal", "auto_charge", "paid", "usd", "1"},
		{"renewal", "auto_charge", "failed", "usd", "1"},
		{"renewal", "payment_link", "paid", "usd", "1"},
		{"one_off", "offline", "paid", "usd", "1"},
		{"one_off", "external", "paid", "usd", "1"},
		{"topup", "other", "paid", "usd", "1"},
		{"upgrade", "other", "failed", "usd", "1"},
		{"new_subscription", "auto_charge", "paid", "usd", "1"},
	}, run(types.MetricPayments, "payment_flow", "payment_channel", "payment_status_group"))

	assert.ElementsMatch(t, [][]string{
		{"paid", "usd", "215"},
		{"pending", "usd", "100"},
		{"failed", "usd", "60"},
	}, run(types.MetricPaymentVolume, "payment_status_group"))

	// Collected counts paid payments by succeeded_at; the payment with no invoice is left out.
	assert.ElementsMatch(t, [][]string{
		{"new_subscription", "usd", "130"},
		{"renewal", "usd", "65"},
		{"one_off", "usd", "10"},
		{"topup", "usd", "10"},
	}, run(types.MetricPaymentsCollected, "payment_flow"))

	// r4 settled for less than requested; r3 predates settled amounts and counts its amount.
	assert.ElementsMatch(t, [][]string{{"DUPLICATE", "usd", "27"}, {"OTHER", "usd", "5"}}, run(types.MetricRefunds, "refund_reason"))

	// Failed attempts only; p3's failed attempt counts as recovered because the payment was paid, and its free-text message is not a reason.
	assert.ElementsMatch(t, [][]string{
		{"card_declined", "bank", "failed", "usd", "1"},
		{"insufficient_funds", "card_error", "failed", "usd", "1"},
		{"payment_cancelled", "customer", "paid", "usd", "1"},
		{"unknown", "unknown", "paid", "usd", "2"},
	}, run(types.MetricPaymentFailures, "failure_reason", "failure_source", "payment_outcome"))

	// Only p1 was started by a checkout session of this tenant; cs3 points at p6 from another tenant.
	assert.ElementsMatch(t, [][]string{
		{"checkout", "usd", "1"},
		{"other", "usd", "4"},
	}, run(types.MetricPaymentFailures, "payment_origin"))

}

func TestReportsRepository_ProductBilling(t *testing.T) {
	address := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_ADDRESS", "localhost:9000")
	username := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_USERNAME", "flexprice")
	password := chEnvOrDefault("FLEXPRICE_TEST_CLICKHOUSE_PASSWORD", "flexprice123")
	db := fmt.Sprintf("reports_products_%d", time.Now().UnixNano())

	admin := newRealClickHouseTestStore(t)
	ctx := context.Background()
	require.NoError(t, admin.GetConn().Exec(ctx, "CREATE DATABASE "+db))
	t.Cleanup(func() { _ = admin.GetConn().Exec(context.Background(), "DROP DATABASE IF EXISTS "+db) })
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.invoices (
		id String, tenant_id String, environment_id Nullable(String), status String,
		invoice_status String, issue_date Nullable(DateTime64(6)),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))
	require.NoError(t, admin.GetConn().Exec(ctx, `CREATE TABLE `+db+`.invoice_line_items (
		id String, tenant_id String, environment_id Nullable(String), status String,
		invoice_id String, customer_id String, product_id Nullable(String), currency String, amount Decimal(20, 8),
		line_item_discount Nullable(Decimal(20, 8)), invoice_level_discount Nullable(Decimal(20, 8)),
		_peerdb_is_deleted UInt8, _peerdb_version Int64
	) ENGINE = ReplacingMergeTree(_peerdb_version) ORDER BY id`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices VALUES
		('sep','t1','e1','published','FINALIZED','2026-09-10 00:00:00',0,1),
		('aug','t1','e1','published','FINALIZED','2026-08-10 00:00:00',0,1),
		('draft','t1','e1','published','DRAFT','2026-09-10 00:00:00',0,1),
		('voided','t1','e1','published','FINALIZED','2026-09-10 00:00:00',0,1),
		('other','t2','e1','published','FINALIZED','2026-09-10 00:00:00',0,1)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoice_line_items VALUES
		('l1','t1','e1','published','sep','c1','seats','usd',100,10,5,0,1),
		('l2','t1','e1','published','sep','c1','api','usd',40,NULL,NULL,0,1),
		('l3','t1','e1','published','sep','c1',NULL,'usd',7,NULL,NULL,0,1),
		('l4','t1','e1','published','aug','c2','seats','usd',30,NULL,NULL,0,1),
		('l5','t1','e1','published','draft','c1','seats','usd',500,NULL,NULL,0,1),
		('l6','t1','e1','published','voided','c1','seats','usd',600,NULL,NULL,0,1),
		('l7','t2','e1','published','other','c9','seats','usd',700,NULL,NULL,0,1),
		('l8','t1','e1','deleted','sep','c1','seats','usd',800,NULL,NULL,0,1),
		('l9','t1','e1','published','sep','c3','seats','inr',9,NULL,NULL,0,1)`))
	mergeTables(t, admin, db, "invoices", "invoice_line_items")
	// Newer, unmerged versions: the invoice is voided, and l2 moved from api to seats.
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoices VALUES
		('voided','t1','e1','published','VOIDED','2026-09-10 00:00:00',0,2)`))
	require.NoError(t, admin.GetConn().Exec(ctx, `INSERT INTO `+db+`.invoice_line_items VALUES
		('l2','t1','e1','published','sep','c1','seats','usd',40,NULL,NULL,0,2)`))

	repo, err := NewReportsRepository(&config.Configuration{
		ClickHouse: config.ClickHouseConfig{Address: address, Username: username, Password: password, Database: "default", MaxMemoryUsage: 1},
		Reports:    config.ReportsConfig{Database: db, Username: username, Password: password, MaxResultRows: 100},
	}, nil, nil)
	require.NoError(t, err)

	tests := []struct {
		name    string
		shape   types.Shape
		dims    []string
		compare string
		filters []*analytics.Filter
		want    [][]string
	}{
		{
			name: "net amount per product, with lines that have none", shape: types.ShapeBreakdown, dims: []string{"product_id"},
			want: [][]string{{"seats", "usd", "125"}, {"seats", "inr", "9"}, {"", "usd", "7"}},
		},
		{
			name: "one product's customers", shape: types.ShapeBreakdown, dims: []string{"customer_id"},
			filters: []*analytics.Filter{{Field: "product_id", Op: types.IN, Value: []string{"seats"}}},
			want:    [][]string{{"c1", "usd", "125"}, {"c3", "inr", "9"}},
		},
		{
			name: "customers of lines without a product", shape: types.ShapeBreakdown, dims: []string{"customer_id"},
			filters: []*analytics.Filter{{Field: "product_id", Op: types.IN, Value: []string{""}}},
			want:    [][]string{{"c1", "usd", "7"}},
		},
		{
			name: "against the previous period", shape: types.ShapeBreakdown, dims: []string{"product_id"}, compare: "previous_period",
			want: [][]string{{"seats", "usd", "125", "30"}, {"seats", "inr", "9", "0"}, {"", "usd", "7", "0"}},
		},
		{
			name: "by month", shape: types.ShapeTimeseries, dims: []string{"product_id"},
			want: [][]string{
				{"2026-09-01T00:00:00Z", "", "usd", "7"},
				{"2026-09-01T00:00:00Z", "seats", "inr", "9"},
				{"2026-09-01T00:00:00Z", "seats", "usd", "125"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := repo.RunReport(ctx, &analytics.ResolvedView{
				Family: types.FamilyBilling, Shape: tt.shape, Metrics: []types.Metric{types.MetricProductBilling},
				Dimensions: tt.dims, Filters: tt.filters, Compare: tt.compare,
				Time: analytics.TimeSpec{
					From:  time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
					To:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
					Grain: types.GrainMonth,
				},
			}, "t1", "e1")
			require.NoError(t, err)
			assert.Equal(t, tt.want, res.Rows)
		})
	}
}
