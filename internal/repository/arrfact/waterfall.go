package arrfact

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	entRepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

const waterfallCTE = `WITH periods AS (%[1]s),
facts AS (
	SELECT * FROM (
		SELECT %[7]s AS customer_id, %[2]s AS product_id, f.segment_start, f.segment_end, %[3]s AS rate
		FROM arr_facts f%[8]s
		WHERE f.tenant_id = $1 AND f.environment_id = $2 AND lower(f.currency) = $3
			AND f.segment_start <= $7::date AND (f.segment_end IS NULL OR f.segment_end > $6::date)%[4]s
	) x
	WHERE true%[9]s
),
steps AS (
	SELECT customer_id, product_id, d, sum(delta) AS delta
	FROM (
		SELECT customer_id, product_id, segment_start AS d, rate AS delta FROM facts
		UNION ALL
		SELECT customer_id, product_id, segment_end, -rate FROM facts WHERE segment_end <= $7::date
	) x
	GROUP BY 1, 2, 3
),
levels AS (
	SELECT customer_id, product_id, d, bucket, arr, coalesce(lag(arr) OVER w, 0) AS prev_arr, lead(bucket) OVER w AS next_bucket
	FROM (SELECT customer_id, product_id, d, %[6]s AS bucket, %[5]s AS arr FROM steps WINDOW w AS (PARTITION BY customer_id COLLATE "C", product_id COLLATE "C" ORDER BY d)) x
	WINDOW w AS (PARTITION BY customer_id COLLATE "C", product_id COLLATE "C" ORDER BY d)
),
level_changes AS (
	SELECT d, sum(arr - prev_arr) AS arr, sum((arr > 0)::int - (prev_arr > 0)::int) AS cnt
	FROM levels
	GROUP BY d
),
snap_totals AS (
	SELECT s.snap_date, sum(c.arr) AS arr, sum(c.cnt) AS cnt
	FROM (SELECT prev_end AS snap_date FROM periods UNION SELECT period_end FROM periods) s
	JOIN level_changes c ON c.d <= s.snap_date
	GROUP BY 1
),
unit_periods AS (
	SELECT p.period_start, p.period_end, u.customer_id, u.product_id, u.opening, u.closing
	FROM (
		SELECT customer_id, product_id, bucket, arr AS closing, coalesce(lag(arr) OVER w, 0) AS opening
		FROM levels
		WHERE next_bucket IS DISTINCT FROM bucket
		WINDOW w AS (PARTITION BY customer_id COLLATE "C", product_id COLLATE "C" ORDER BY d)
	) u
	JOIN periods p ON p.period_start = u.bucket
),
classified AS (
	SELECT period_start, period_end, customer_id, product_id, opening, closing, closing - opening AS change,
		CASE
			WHEN opening = 0 AND closing > 0 THEN 'new'
			WHEN opening > 0 AND closing = 0 THEN 'churn'
			WHEN closing > opening THEN 'expansion'
			WHEN closing < opening THEN 'contraction'
			ELSE ''
		END AS movement
	FROM unit_periods
	WHERE opening <> closing
)`

const waterfallTotalsSQL = `
SELECT p.period_start, p.period_end,
	coalesce(o.arr, 0), coalesce(a.new, 0), coalesce(a.expansion, 0), coalesce(a.contraction, 0), coalesce(a.churn, 0), coalesce(cl.arr, 0),
	coalesce(o.cnt, 0), coalesce(a.cust_new, 0), coalesce(a.cust_churned, 0), coalesce(cl.cnt, 0),
	CASE WHEN o.arr > 0 THEN round((o.arr + coalesce(a.expansion, 0) + coalesce(a.contraction, 0) + coalesce(a.churn, 0)) / o.arr, 4) END
FROM periods p
LEFT JOIN snap_totals o ON o.snap_date = p.prev_end
LEFT JOIN snap_totals cl ON cl.snap_date = p.period_end
LEFT JOIN (
	SELECT period_start,
		sum(change) FILTER (WHERE movement = 'new') AS new,
		sum(change) FILTER (WHERE movement = 'expansion') AS expansion,
		sum(change) FILTER (WHERE movement = 'contraction') AS contraction,
		sum(change) FILTER (WHERE movement = 'churn') AS churn,
		count(*) FILTER (WHERE movement = 'new') AS cust_new,
		count(*) FILTER (WHERE movement = 'churn') AS cust_churned
	FROM classified
	GROUP BY period_start
) a ON a.period_start = p.period_start
ORDER BY p.period_start`

func (r *repository) QueryWaterfall(ctx context.Context, q *analytics.ARRWaterfallQuery) (*analytics.ARRWaterfallResult, error) {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	span := entRepo.StartRepositorySpan(ctx, "arr_fact", "query_waterfall", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": environmentID,
		"granularity":    q.Granularity,
	})
	defer entRepo.FinishSpan(span)

	var periods, bucket string
	switch q.Granularity {
	case types.ARRWaterfallGranularityMonth:
		periods = "SELECT d::date AS period_start, LEAST((d + interval '1 month' - interval '1 day')::date, $5::date) AS period_end, (d - interval '1 day')::date AS prev_end" +
			" FROM generate_series(date_trunc('month', $4::timestamp), date_trunc('month', $5::timestamp), interval '1 month') AS d"
		bucket = "date_trunc('month', d)::date"
	case types.ARRWaterfallGranularityWeek:
		periods = "SELECT d::date AS period_start, LEAST((d + interval '6 day')::date, $5::date) AS period_end, (d - interval '1 day')::date AS prev_end" +
			" FROM generate_series(date_trunc('week', $4::timestamp), date_trunc('week', $5::timestamp), interval '1 week') AS d"
		bucket = "date_trunc('week', d)::date"
	case types.ARRWaterfallGranularityDay:
		periods = "SELECT d::date AS period_start, d::date AS period_end, (d - interval '1 day')::date AS prev_end" +
			" FROM generate_series($4::timestamp, $5::timestamp, interval '1 day') AS d"
		bucket = "d"
	default:
		return nil, ierr.NewErrorf("unsupported ARR waterfall granularity %q", q.Granularity).Mark(ierr.ErrValidation)
	}

	result, err := r.queryWaterfall(ctx, q, periods, bucket, tenantID, environmentID)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to query the ARR waterfall").Mark(ierr.ErrDatabase)
	}
	entRepo.SetSpanSuccess(span)
	return result, nil
}

func (r *repository) queryWaterfall(ctx context.Context, q *analytics.ARRWaterfallQuery, periods, bucket, tenantID, environmentID string) (*analytics.ARRWaterfallResult, error) {
	db := r.client.Reader(ctx)
	if r.client.TxFromContext(ctx) == nil {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		db = tx.Client()
	}
	rangeStart := q.Granularity.PeriodStart(q.StartDate).AddDate(0, 0, -1)
	rangeEnd := q.Granularity.PeriodEnd(q.EndDate)
	if q.EndDate.Before(rangeEnd) {
		rangeEnd = q.EndDate
	}
	result := &analytics.ARRWaterfallResult{
		Currencies: []string{},
		Totals:     []analytics.ARRWaterfallPeriodTotal{},
		Items:      []analytics.ARRWaterfallItem{},
	}

	currencies, err := listCurrencies(ctx, db, tenantID, environmentID, rangeEnd)
	if err != nil {
		return nil, err
	}
	result.Currencies = append(result.Currencies, currencies...)

	result.Currency = strings.ToLower(q.Currency)
	if result.Currency == "" {
		if len(result.Currencies) == 0 {
			return result, nil
		}
		result.Currency = result.Currencies[0]
	}

	args := []any{tenantID, environmentID, result.Currency, q.StartDate.Format(time.DateOnly), q.EndDate.Format(time.DateOnly),
		rangeStart.Format(time.DateOnly), rangeEnd.Format(time.DateOnly)}
	filters := ""
	for _, f := range []struct {
		col    string
		values []string
	}{{"f.plan_id", q.PlanIDs}, {"f.product_id", q.ProductIDs}} {
		if len(f.values) > 0 {
			args = append(args, pq.Array(f.values))
			filters += fmt.Sprintf(" AND %s = ANY($%d::text[])", f.col, len(args))
		}
	}
	customerFilter := ""
	if len(q.CustomerIDs) > 0 {
		args = append(args, pq.Array(q.CustomerIDs))
		customerFilter = fmt.Sprintf(" AND customer_id = ANY($%d::text[])", len(args))
	}
	rate := "f.gross_amount - f.discount"
	if q.Discounts == types.ARRWaterfallDiscountsExcluded {
		rate = "f.gross_amount"
	}
	level := "sum(delta) OVER w"
	if q.Metric == types.ARRWaterfallMetricMRR {
		level = "round(sum(delta) OVER w / 12, 9)"
	}
	product := "''"
	if q.ClassifyBy == types.ARRWaterfallClassifyByProduct {
		product = "f.product_id"
	}
	// e.g. billing view counts a grouped-invoicing child under its parent subscription's customer
	customer, parentJoin := "f.customer_id", ""
	if q.CustomerView == types.ARRWaterfallCustomerViewBilling {
		customer = "COALESCE(ps.customer_id, f.customer_id)"
		parentJoin = fmt.Sprintf(`
		LEFT JOIN subscriptions s ON s.tenant_id = f.tenant_id AND s.environment_id = f.environment_id
			AND s.id = f.subscription_id AND s.subscription_type = '%[1]s' AND s.status = '%[2]s'
		LEFT JOIN subscriptions ps ON ps.tenant_id = f.tenant_id AND ps.environment_id = f.environment_id
			AND ps.id = s.parent_subscription_id AND ps.status = '%[2]s'`, types.SubscriptionTypeGroupedInvoicing, types.StatusPublished)
	}

	cte := fmt.Sprintf(waterfallCTE, periods, product, rate, filters, level, bucket, customer, parentJoin, customerFilter)

	rows, err := db.QueryContext(ctx, cte+waterfallTotalsSQL, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t analytics.ARRWaterfallPeriodTotal
		var ndr decimal.NullDecimal
		if err := rows.Scan(&t.PeriodStart, &t.PeriodEnd, &t.Opening, &t.Movements.New, &t.Movements.Expansion, &t.Movements.Contraction, &t.Movements.Churn, &t.Closing,
			&t.Customers.Opening, &t.Customers.New, &t.Customers.Churned, &t.Customers.Closing, &ndr); err != nil {
			rows.Close()
			return nil, err
		}
		if ndr.Valid {
			t.NDR = &ndr.Decimal
		}
		t.Movements = filterMovements(t.Movements, q.Movement)
		result.Totals = append(result.Totals, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !q.IncludeItems {
		return result, nil
	}

	return result, queryItems(ctx, db, q, cte, args, result)
}

func queryItems(ctx context.Context, db *ent.Client, q *analytics.ARRWaterfallQuery, cte string, args []any, result *analytics.ARRWaterfallResult) error {
	where := "movement <> ''"
	if q.Movement != "" {
		args = append(args, string(q.Movement))
		where = "movement = $" + strconv.Itoa(len(args))
	}
	rows, err := db.QueryContext(ctx, cte+fmt.Sprintf(`
SELECT period_start, customer_id, product_id, opening, closing, change, movement, count(*) OVER ()
FROM classified
WHERE %s
ORDER BY abs(change) DESC, period_start DESC, customer_id COLLATE "C", product_id COLLATE "C"
LIMIT %d OFFSET %d`, where, max(q.Limit, 0), max(q.Offset, 0)), args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var item analytics.ARRWaterfallItem
		if err := rows.Scan(&item.PeriodStart, &item.CustomerID, &item.ProductID, &item.Opening, &item.Closing, &item.Change, &item.Movement, &result.TotalItems); err != nil {
			rows.Close()
			return err
		}
		result.Items = append(result.Items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(result.Items) == 0 && (q.Offset > 0 || q.Limit <= 0) {
		rows, err := db.QueryContext(ctx, cte+" SELECT count(*) FROM classified WHERE "+where, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		if rows.Next() {
			if err := rows.Scan(&result.TotalItems); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	return nil
}

func listCurrencies(ctx context.Context, db *ent.Client, tenantID, environmentID string, rangeEnd time.Time) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT lower(currency) FROM arr_facts
WHERE tenant_id = $1 AND environment_id = $2 AND currency <> ''
GROUP BY 1
ORDER BY coalesce(sum(gross_amount - discount) FILTER (WHERE segment_start <= $3::date AND (segment_end IS NULL OR segment_end > $3::date)), 0) DESC,
	sum(gross_amount - discount) DESC, lower(currency) COLLATE "C"`, tenantID, environmentID, rangeEnd.Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	var currencies []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return nil, err
		}
		currencies = append(currencies, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return currencies, nil
}

func filterMovements(m analytics.ARRWaterfallMovements, keep types.ARRWaterfallMovement) analytics.ARRWaterfallMovements {
	switch keep {
	case types.ARRWaterfallMovementNew:
		return analytics.ARRWaterfallMovements{New: m.New}
	case types.ARRWaterfallMovementExpansion:
		return analytics.ARRWaterfallMovements{Expansion: m.Expansion}
	case types.ARRWaterfallMovementContraction:
		return analytics.ARRWaterfallMovements{Contraction: m.Contraction}
	case types.ARRWaterfallMovementChurn:
		return analytics.ARRWaterfallMovements{Churn: m.Churn}
	default:
		return m
	}
}
