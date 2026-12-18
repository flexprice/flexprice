package clickhouse

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/analytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

const arrDateLayout = "2006-01-02"

// QueryARRWaterfall computes the ARR waterfall report from PeerDB-mirrored arr_facts.
func (r *ReportsRepository) QueryARRWaterfall(ctx context.Context, q *analytics.ARRWaterfallQuery) (*analytics.ARRWaterfallResult, error) {
	if r.conn == nil {
		return nil, ierr.NewError("financial reports are not enabled").Mark(ierr.ErrPermissionDenied)
	}
	if q == nil {
		return nil, ierr.NewError("arr waterfall query is required").Mark(ierr.ErrValidation)
	}
	if q.EndDate.Before(q.StartDate) {
		return nil, ierr.NewError("end_date must not be before start_date").Mark(ierr.ErrValidation)
	}
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	if _, err := checkReportScope(r.cfg.Database, r.cfg.Database, tenantID, environmentID); err != nil {
		return nil, err
	}

	rangeStart := arrPeriodStart(q.StartDate, q.Granularity).AddDate(0, 0, -1)
	rangeEnd := arrPeriodEnd(q.EndDate, q.Granularity)

	currencies, err := r.queryARRCurrencies(ctx, tenantID, environmentID, rangeEnd)
	if err != nil {
		return nil, err
	}
	currency := resolveARRCurrency(q.Currency, currencies)
	if currency == "" {
		return &analytics.ARRWaterfallResult{
			Currencies: []string{},
			Totals:     []analytics.ARRWaterfallPeriodTotal{},
			Items:      []analytics.ARRWaterfallItem{},
		}, nil
	}

	cte, params, err := r.buildARRWaterfallCTE(q, tenantID, environmentID, currency, rangeStart, rangeEnd)
	if err != nil {
		return nil, err
	}

	totals, err := r.queryARRWaterfallTotals(ctx, cte, params, q.Movement)
	if err != nil {
		return nil, err
	}

	result := &analytics.ARRWaterfallResult{
		Currency:   currency,
		Currencies: currencies,
		Totals:     totals,
		Items:      []analytics.ARRWaterfallItem{},
	}
	if !q.IncludeItems {
		return result, nil
	}

	items, totalItems, err := r.queryARRWaterfallItems(ctx, cte, params, q.Movement, q.Limit, q.Offset)
	if err != nil {
		return nil, err
	}
	result.Items = items
	result.TotalItems = totalItems
	return result, nil
}

func (r *ReportsRepository) queryARRCurrencies(ctx context.Context, tenantID, environmentID string, asOf time.Time) ([]string, error) {
	sql := "SELECT lower(currency) AS curr FROM (" + latestRows(r.cfg.Database, "arr_facts") + ")" +
		" WHERE _peerdb_is_deleted = 0 AND currency != ''" +
		" GROUP BY curr" +
		" ORDER BY sumIf(gross_amount - discount, segment_start <= toDate32({as_of:String}) AND " + arrSegmentActive("segment_end", "toDate32({as_of:String})") + ") DESC," +
		" sum(gross_amount - discount) DESC, curr ASC"
	rq := &reportQuery{
		SQL: sql,
		Params: map[string]string{
			"tenant_id":      tenantID,
			"environment_id": environmentID,
			"as_of":          asOf.Format(arrDateLayout),
		},
		Columns: make([]analytics.ReportColumn, 1),
	}
	rows, err := r.run(ctx, rq)
	if err != nil {
		return nil, err
	}
	currencies := make([]string, 0, len(rows))
	for _, row := range rows {
		currencies = append(currencies, row[0])
	}
	return currencies, nil
}

func resolveARRCurrency(requested string, available []string) string {
	if requested == "" {
		if len(available) == 0 {
			return ""
		}
		return available[0]
	}
	lower := strings.ToLower(requested)
	for _, c := range available {
		if c == lower {
			return c
		}
	}
	return lower
}

func (r *ReportsRepository) buildARRWaterfallCTE(q *analytics.ARRWaterfallQuery, tenantID, environmentID, currency string, rangeStart, rangeEnd time.Time) (string, map[string]string, error) {
	periodSQL, err := arrPeriodsSQL(q.Granularity)
	if err != nil {
		return "", nil, err
	}

	params := map[string]string{
		"tenant_id":      tenantID,
		"environment_id": environmentID,
		"start_date":     q.StartDate.Format(arrDateLayout),
		"end_date":       q.EndDate.Format(arrDateLayout),
		"range_start":    rangeStart.Format(arrDateLayout),
		"range_end":      rangeEnd.Format(arrDateLayout),
		"currency":       currency,
	}

	rateExpr := "src.gross_amount - src.discount"
	if q.Discounts == types.ARRWaterfallDiscountsExcluded {
		rateExpr = "src.gross_amount"
	}

	aggExpr := "toDecimal128(sum(f.rate), 9)"
	if q.Metric == types.ARRWaterfallMetricMRR {
		aggExpr = "round(toDecimal128(sum(f.rate), 9) / 12, 9)"
	}

	productExpr := "''"
	if q.ClassifyBy == types.ARRWaterfallClassifyByProduct {
		productExpr = "coalesce(src.product_id, '')"
	}

	factConds := []string{
		"src._peerdb_is_deleted = 0",
		"lower(src.currency) = lower({currency:String})",
		"src.segment_start <= toDate32({range_end:String})",
		arrSegmentActive("src.segment_end", "toDate32({range_start:String})"),
	}
	factConds = appendARRInFilter(factConds, "src.customer_id", "cust", q.CustomerIDs, params)
	factConds = appendARRInFilter(factConds, "src.plan_id", "plan", q.PlanIDs, params)
	factConds = appendARRInFilter(factConds, "coalesce(src.product_id, '')", "prod", q.ProductIDs, params)

	cte := fmt.Sprintf(`WITH
periods AS (%s),
snapshots AS (
	SELECT prev_end AS snap_date FROM periods
	UNION DISTINCT
	SELECT period_end AS snap_date FROM periods
),
facts AS (
	SELECT src.customer_id AS customer_id, %s AS product_id, src.segment_start AS segment_start, src.segment_end AS segment_end, %s AS rate
	FROM (%s) AS src
	WHERE %s
),
unit_snap AS (
	SELECT s.snap_date AS snap_date, f.customer_id AS customer_id, f.product_id AS product_id, %s AS arr
	FROM facts AS f
	CROSS JOIN snapshots AS s
	WHERE f.segment_start <= s.snap_date AND %s
	GROUP BY s.snap_date, f.customer_id, f.product_id
),
unit_periods AS (
	SELECT period_start, period_end, customer_id, product_id, sum(open_amt) AS opening, sum(close_amt) AS closing
	FROM (
		SELECT p.period_start, p.period_end, u.customer_id, u.product_id, u.arr AS open_amt, toDecimal128(0, 9) AS close_amt
		FROM periods AS p
		INNER JOIN unit_snap AS u ON u.snap_date = p.prev_end
		UNION ALL
		SELECT p.period_start, p.period_end, u.customer_id, u.product_id, toDecimal128(0, 9) AS open_amt, u.arr AS close_amt
		FROM periods AS p
		INNER JOIN unit_snap AS u ON u.snap_date = p.period_end
	)
	GROUP BY period_start, period_end, customer_id, product_id
	HAVING opening != 0 OR closing != 0
),
classified AS (
	SELECT
		period_start,
		period_end,
		customer_id,
		product_id,
		opening,
		closing,
		closing - opening AS change,
		multiIf(
			opening = 0 AND closing > 0, 'new',
			opening > 0 AND closing = 0, 'churn',
			closing > opening, 'expansion',
			closing < opening, 'contraction',
			''
		) AS movement
	FROM unit_periods
)`, periodSQL, productExpr, rateExpr, latestRows(r.cfg.Database, "arr_facts"), strings.Join(factConds, " AND "), aggExpr, arrSegmentActive("f.segment_end", "s.snap_date"))

	return cte, params, nil
}

func (r *ReportsRepository) queryARRWaterfallTotals(ctx context.Context, cte string, baseParams map[string]string, movement types.ARRWaterfallMovement) ([]analytics.ARRWaterfallPeriodTotal, error) {
	sql := cte + `
SELECT
	toString(p.period_start),
	toString(p.period_end),
	toString(coalesce(a.tot_opening, toDecimal128(0, 9))),
	toString(coalesce(a.mv_new, toDecimal128(0, 9))),
	toString(coalesce(a.mv_expansion, toDecimal128(0, 9))),
	toString(coalesce(a.mv_contraction, toDecimal128(0, 9))),
	toString(coalesce(a.mv_churn, toDecimal128(0, 9))),
	toString(coalesce(a.tot_closing, toDecimal128(0, 9))),
	toString(coalesce(a.cust_opening, toUInt64(0))),
	toString(coalesce(a.cust_new, toUInt64(0))),
	toString(coalesce(a.cust_churned, toUInt64(0))),
	toString(coalesce(a.cust_closing, toUInt64(0))),
	if(coalesce(a.tot_opening, toDecimal128(0, 9)) > 0,
		toString(round((a.tot_opening + a.mv_expansion + a.mv_contraction + a.mv_churn) / if(a.tot_opening > 0, a.tot_opening, toDecimal128(1, 9)), 4)),
		'')
FROM periods AS p
LEFT JOIN (
	SELECT
		period_start,
		sum(opening) AS tot_opening,
		sumIf(change, movement = 'new') AS mv_new,
		sumIf(change, movement = 'expansion') AS mv_expansion,
		sumIf(change, movement = 'contraction') AS mv_contraction,
		sumIf(change, movement = 'churn') AS mv_churn,
		sum(closing) AS tot_closing,
		countIf(opening > 0) AS cust_opening,
		countIf(movement = 'new') AS cust_new,
		countIf(movement = 'churn') AS cust_churned,
		countIf(closing > 0) AS cust_closing
	FROM classified
	GROUP BY period_start
) AS a ON a.period_start = p.period_start
ORDER BY p.period_start ASC`

	rows, err := r.run(ctx, &reportQuery{
		SQL:     sql,
		Params:  baseParams,
		Columns: make([]analytics.ReportColumn, 13),
	})
	if err != nil {
		return nil, err
	}

	totals := make([]analytics.ARRWaterfallPeriodTotal, 0, len(rows))
	for _, row := range rows {
		total, err := parseARRWaterfallTotal(row, movement)
		if err != nil {
			return nil, err
		}
		totals = append(totals, total)
	}
	return totals, nil
}

func (r *ReportsRepository) queryARRWaterfallItems(ctx context.Context, cte string, baseParams map[string]string, movement types.ARRWaterfallMovement, limit, offset int) ([]analytics.ARRWaterfallItem, int, error) {
	params := maps.Clone(baseParams)
	if limit < 0 {
		limit = 0
	}
	if offset < 0 {
		offset = 0
	}

	where := "movement != ''"
	if movement != "" {
		where = "movement = {movement:String}"
		params["movement"] = string(movement)
	}

	sql := cte + fmt.Sprintf(`
SELECT
	toString(period_start),
	customer_id,
	product_id,
	toString(opening),
	toString(closing),
	toString(change),
	movement,
	toString(count() OVER ())
FROM classified
WHERE %s
ORDER BY abs(change) DESC, period_start DESC, customer_id ASC, product_id ASC
LIMIT %d OFFSET %d`, where, limit, offset)

	rows, err := r.run(ctx, &reportQuery{
		SQL:     sql,
		Params:  params,
		Columns: make([]analytics.ReportColumn, 8),
	})
	if err != nil {
		return nil, 0, err
	}

	items := make([]analytics.ARRWaterfallItem, 0, len(rows))
	totalItems := 0
	for _, row := range rows {
		item, total, err := parseARRWaterfallItem(row)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
		totalItems = total
	}

	if len(rows) == 0 && (offset > 0 || limit == 0) {
		countSQL := cte + fmt.Sprintf(" SELECT toString(count()) FROM classified WHERE %s", where)
		countRows, err := r.run(ctx, &reportQuery{
			SQL:     countSQL,
			Params:  params,
			Columns: make([]analytics.ReportColumn, 1),
		})
		if err != nil {
			return nil, 0, err
		}
		if len(countRows) > 0 {
			totalItems, err = strconv.Atoi(countRows[0][0])
			if err != nil {
				return nil, 0, ierr.WithError(err).WithHint("parse arr waterfall item count").Mark(ierr.ErrDatabase)
			}
		}
	}

	return items, totalItems, nil
}

func parseARRWaterfallTotal(row []string, filter types.ARRWaterfallMovement) (analytics.ARRWaterfallPeriodTotal, error) {
	periodStart, err := time.Parse(arrDateLayout, row[0])
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, ierr.WithError(err).WithHint("parse period_start").Mark(ierr.ErrDatabase)
	}
	periodEnd, err := time.Parse(arrDateLayout, row[1])
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, ierr.WithError(err).WithHint("parse period_end").Mark(ierr.ErrDatabase)
	}
	opening, err := parseARRDecimal(row[2], "opening")
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}
	mvNew, err := parseARRDecimal(row[3], "new")
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}
	mvExp, err := parseARRDecimal(row[4], "expansion")
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}
	mvCon, err := parseARRDecimal(row[5], "contraction")
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}
	mvChurn, err := parseARRDecimal(row[6], "churn")
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}
	closing, err := parseARRDecimal(row[7], "closing")
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}
	counts, err := parseARRCounts(row[8:12])
	if err != nil {
		return analytics.ARRWaterfallPeriodTotal{}, err
	}

	var ndr *decimal.Decimal
	if row[12] != "" {
		v, err := parseARRDecimal(row[12], "ndr")
		if err != nil {
			return analytics.ARRWaterfallPeriodTotal{}, err
		}
		ndr = &v
	}

	movements := analytics.ARRWaterfallMovements{
		New:         mvNew,
		Expansion:   mvExp,
		Contraction: mvCon,
		Churn:       mvChurn,
	}
	if filter != "" {
		movements = filterARRMovements(movements, filter)
	}

	return analytics.ARRWaterfallPeriodTotal{
		PeriodStart: periodStart,
		PeriodEnd:   periodEnd,
		Opening:     opening,
		Movements:   movements,
		Closing:     closing,
		Customers:   counts,
		NDR:         ndr,
	}, nil
}

func filterARRMovements(m analytics.ARRWaterfallMovements, keep types.ARRWaterfallMovement) analytics.ARRWaterfallMovements {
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

func parseARRWaterfallItem(row []string) (analytics.ARRWaterfallItem, int, error) {
	periodStart, err := time.Parse(arrDateLayout, row[0])
	if err != nil {
		return analytics.ARRWaterfallItem{}, 0, ierr.WithError(err).WithHint("parse item period_start").Mark(ierr.ErrDatabase)
	}
	opening, err := parseARRDecimal(row[3], "item opening")
	if err != nil {
		return analytics.ARRWaterfallItem{}, 0, err
	}
	closing, err := parseARRDecimal(row[4], "item closing")
	if err != nil {
		return analytics.ARRWaterfallItem{}, 0, err
	}
	change, err := parseARRDecimal(row[5], "item change")
	if err != nil {
		return analytics.ARRWaterfallItem{}, 0, err
	}
	total, err := strconv.Atoi(row[7])
	if err != nil {
		return analytics.ARRWaterfallItem{}, 0, ierr.WithError(err).WithHint("parse item total").Mark(ierr.ErrDatabase)
	}
	return analytics.ARRWaterfallItem{
		PeriodStart: periodStart,
		CustomerID:  row[1],
		ProductID:   row[2],
		Opening:     opening,
		Closing:     closing,
		Change:      change,
		Movement:    types.ARRWaterfallMovement(row[6]),
	}, total, nil
}

func parseARRDecimal(raw, field string) (decimal.Decimal, error) {
	v, err := decimal.NewFromString(raw)
	if err != nil {
		return decimal.Zero, ierr.WithError(err).WithHint("parse " + field).Mark(ierr.ErrDatabase)
	}
	return v, nil
}

func parseARRCounts(raw []string) (analytics.ARRWaterfallCustomerCounts, error) {
	vals := make([]int, 4)
	for i, s := range raw {
		n, err := strconv.Atoi(s)
		if err != nil {
			return analytics.ARRWaterfallCustomerCounts{}, ierr.WithError(err).WithHint("parse customer count").Mark(ierr.ErrDatabase)
		}
		vals[i] = n
	}
	return analytics.ARRWaterfallCustomerCounts{
		Opening: vals[0],
		New:     vals[1],
		Churned: vals[2],
		Closing: vals[3],
	}, nil
}

// arrSegmentActive treats both NULL and the PeerDB epoch sentinel (1970-01-01) as an open-ended segment.
func arrSegmentActive(endCol, dateExpr string) string {
	return fmt.Sprintf("(nullIf(%s, toDate32(0)) IS NULL OR %s > %s)", endCol, endCol, dateExpr)
}

func appendARRInFilter(conds []string, expr, prefix string, values []string, params map[string]string) []string {
	if len(values) == 0 {
		return conds
	}
	placeholders := make([]string, len(values))
	for i, v := range values {
		name := prefix + "_" + strconv.Itoa(i)
		params[name] = v
		placeholders[i] = "{" + name + ":String}"
	}
	return append(conds, expr+" IN ("+strings.Join(placeholders, ", ")+")")
}

func arrPeriodsSQL(granularity types.ARRWaterfallGranularity) (string, error) {
	switch granularity {
	case types.ARRWaterfallGranularityMonth:
		return "SELECT toDate32(addMonths(toStartOfMonth(toDate32({start_date:String})), number)) AS period_start," +
			" toDate32(toLastDayOfMonth(addMonths(toStartOfMonth(toDate32({start_date:String})), number))) AS period_end," +
			" toDate32(addDays(addMonths(toStartOfMonth(toDate32({start_date:String})), number), -1)) AS prev_end" +
			" FROM numbers(toUInt64(dateDiff('month', toStartOfMonth(toDate32({start_date:String})), toStartOfMonth(toDate32({end_date:String}))) + 1))", nil
	case types.ARRWaterfallGranularityWeek:
		return "SELECT toDate32(addWeeks(toMonday(toDate32({start_date:String})), number)) AS period_start," +
			" toDate32(addDays(addWeeks(toMonday(toDate32({start_date:String})), number), 6)) AS period_end," +
			" toDate32(addDays(addWeeks(toMonday(toDate32({start_date:String})), number), -1)) AS prev_end" +
			" FROM numbers(toUInt64(intDiv(dateDiff('day', toMonday(toDate32({start_date:String})), toMonday(toDate32({end_date:String}))), 7) + 1))", nil
	case types.ARRWaterfallGranularityDay:
		return "SELECT toDate32(addDays(toDate32({start_date:String}), number)) AS period_start," +
			" toDate32(addDays(toDate32({start_date:String}), number)) AS period_end," +
			" toDate32(addDays(toDate32({start_date:String}), toInt64(number) - 1)) AS prev_end" +
			" FROM numbers(toUInt64(dateDiff('day', toDate32({start_date:String}), toDate32({end_date:String})) + 1))", nil
	default:
		return "", ierr.NewErrorf("unsupported ARR waterfall granularity %q", granularity).Mark(ierr.ErrValidation)
	}
}

func arrPeriodStart(d time.Time, granularity types.ARRWaterfallGranularity) time.Time {
	switch granularity {
	case types.ARRWaterfallGranularityMonth:
		return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
	case types.ARRWaterfallGranularityWeek:
		offset := (int(d.Weekday()) + 6) % 7
		return time.Date(d.Year(), d.Month(), d.Day()-offset, 0, 0, 0, 0, time.UTC)
	default:
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	}
}

func arrPeriodEnd(d time.Time, granularity types.ARRWaterfallGranularity) time.Time {
	switch granularity {
	case types.ARRWaterfallGranularityMonth:
		return time.Date(d.Year(), d.Month()+1, 0, 0, 0, 0, 0, time.UTC)
	case types.ARRWaterfallGranularityWeek:
		return arrPeriodStart(d, granularity).AddDate(0, 0, 6)
	default:
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	}
}
