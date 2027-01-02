package clickhouse

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Amount is computed in Decimal256: qty_total (scale 15) × unit price (scale 20) has scale 35, which
// would overflow Decimal128 above about 1,000 units.
const usagePriceScale = 20

// breakdownSQL is a built usage breakdown query and its named arguments.
type breakdownSQL struct {
	query string
	args  []any
	// keyAliases maps each key used by the query to its column alias in the priced CTE.
	keyAliases map[usageanalytics.Key]string
}

// breakdownSQLBuilder builds the usage breakdown query. The inner "priced" CTE prices grouped quantities inside a
// line window; the outer levels filter, group, sort, page and total, and never depend on pricing.
type breakdownSQLBuilder struct {
	params *usageanalytics.QueryParams
	query  *usageanalytics.Query
	args   []any
	keys   []usageanalytics.Key // distinct keys in first-use order; alias k<i>
	window bool                 // priced rows carry their time window as w
}

func buildBreakdownSQL(params *usageanalytics.QueryParams) *breakdownSQL {
	b := &breakdownSQLBuilder{params: params, query: params.Query}
	b.keys = b.query.Keys()

	var sb strings.Builder
	sb.WriteString("WITH\n")
	sb.WriteString(b.pricedCTE())
	sb.WriteString(",\n")
	sb.WriteString(b.groupedCTE())
	sb.WriteString("\n")
	sb.WriteString(b.outerSelect())
	sb.WriteString(b.settings())

	return b.result(sb.String())
}

// buildPointsSQL returns amount per window for each page row (pageGroups, in GroupBy order).
func buildPointsSQL(params *usageanalytics.QueryParams, pageGroups [][]string) *breakdownSQL {
	b := &breakdownSQLBuilder{params: params, query: params.Query, window: true}
	b.keys = b.query.Keys()
	groupCols := b.groupAliases()

	var sb strings.Builder
	sb.WriteString("WITH\n")
	sb.WriteString(b.pricedCTE())
	sb.WriteString(",\n")
	sb.WriteString(fmt.Sprintf("filtered AS (\n    SELECT *\n    FROM priced%s\n)\n", b.filterWhere(groupCols)))
	// A scalar IN set avoids comparing each row with every nested array on the page.
	var pageFilter string
	if len(groupCols) == 1 && len(pageGroups) > 0 {
		values := lo.Map(pageGroups, func(group []string, _ int) string { return group[0] })
		pageFilter = groupCols[0] + " IN " + b.bind("page_groups", values)
	} else {
		pageFilter = fmt.Sprintf("has(%s, [%s])", b.bind("page_groups", pageGroups), strings.Join(groupCols, ", "))
	}
	sb.WriteString(fmt.Sprintf(`SELECT %[1]s, toString(w), toString(sum(amount)), toString(sum(subtotal)), toString(sumIf(qty, is_primary))
FROM filtered
WHERE %[2]s
GROUP BY %[1]s, w`, strings.Join(groupCols, ", "), pageFilter))
	sb.WriteString(b.settings())
	return b.result(sb.String())
}

func (b *breakdownSQLBuilder) result(query string) *breakdownSQL {
	aliases := make(map[usageanalytics.Key]string, len(b.keys))
	for i, k := range b.keys {
		aliases[k] = keyAlias(i)
	}
	return &breakdownSQL{query: query, args: b.args, keyAliases: aliases}
}

// windowExpr is the local date that starts the event's window, in the query timezone.
func (b *breakdownSQLBuilder) windowExpr(stamp string) string {
	day := fmt.Sprintf("toDate(%s, %s)", stamp, sqlStringLiteral(b.query.Timezone.String()))
	switch b.query.WindowSize {
	case types.WindowSizeWeek:
		return fmt.Sprintf("toStartOfWeek(%s, 0)", day) // Sunday, as in usage analytics
	case types.WindowSizeMonth:
		return fmt.Sprintf("toStartOfMonth(%s)", day)
	}
	return day
}

// settings caps memory like every meter_usage query and, with dedupe, keeps FINAL within partitions.
func (b *breakdownSQLBuilder) settings() string {
	if b.query.Deduplicate {
		return "\nSETTINGS " + maxMemoryUsageSetting + ", do_not_merge_across_partitions_select_final = 1"
	}
	return "\nSETTINGS " + maxMemoryUsageSetting
}

func (b *breakdownSQLBuilder) bind(name string, value any) string {
	b.args = append(b.args, clickhouse.Named(name, value))
	return "@" + name
}

func keyAlias(i int) string { return fmt.Sprintf("k%d", i) }

func (b *breakdownSQLBuilder) alias(k usageanalytics.Key) string {
	return keyAlias(lo.IndexOf(b.keys, k))
}

// keyExpr reads a key from an event row (mu) joined to its line window (l).
func (b *breakdownSQLBuilder) keyExpr(k usageanalytics.Key, stamp string) string {
	switch k.Kind {
	case usageanalytics.KeyProperty:
		if read := b.params.Rollup; read != nil {
			return fmt.Sprintf("toString(mu.property_%d)", read.Slots[k.Property])
		}
		// JSONExtractString returns '' for numbers, so non-strings are read raw.
		name := sqlStringLiteral(k.Property)
		return fmt.Sprintf("if(JSONType(mu.properties, %[1]s) = 'String', JSONExtractString(mu.properties, %[1]s), JSONExtractRaw(mu.properties, %[1]s))", name)
	case usageanalytics.KeySource:
		return "toString(mu.source)"
	case usageanalytics.KeyMeterID:
		return "toString(mu.meter_id)"
	case usageanalytics.KeyFeatureID:
		return "l.feature_id"
	case usageanalytics.KeySubLineItemID:
		return "l.line_id"
	case usageanalytics.KeyMonth:
		return fmt.Sprintf("formatDateTime(%s, '%%Y-%%m', %s)", stamp, sqlStringLiteral(b.query.Timezone.String()))
	}
	panic(fmt.Sprintf("usageanalytics: unhandled key kind %q", k.Kind))
}

// lineSlice is one line window for one customer, cut where another window on the same meter and
// customer starts or ends. Primary marks the one slice per instant whose events count toward usage.
type lineSlice struct {
	line       usageanalytics.LineWindow
	customer   string
	start, end int64 // unix seconds; end exclusive
	primary    bool
}

// lineSlices cuts each line window, per customer, wherever another window on the same meter and
// customer starts or ends. Where windows overlap, the slice of the lowest line ID is primary; with
// per-line counts every slice is primary.
func lineSlices(q *usageanalytics.Query, lines []usageanalytics.LineWindow) []lineSlice {
	// Lines the line filters drop price nothing, so they cannot count usage either.
	lines = lo.Filter(lines, func(l usageanalytics.LineWindow, _ int) bool { return q.KeepsLine(l.LineItemID) })

	// Group the windows by meter and customer; only windows in one group can overlap.
	var keys []string
	groups := map[string][]lineSlice{}
	for _, l := range lines {
		for _, c := range lo.Uniq(l.ExternalCustomerIDs) {
			key := l.MeterID + "\x00" + c
			if _, ok := groups[key]; !ok {
				keys = append(keys, key)
			}
			groups[key] = append(groups[key], lineSlice{
				line:     l,
				customer: c,
				start:    l.Start.Unix(),
				end:      l.End.Unix(),
			})
		}
	}

	var out []lineSlice
	for _, key := range keys {
		windows := groups[key]
		// Sorted by line ID: where windows overlap, the lower line counts the event.
		sort.SliceStable(windows, func(a, b int) bool {
			if windows[a].line.LineItemID != windows[b].line.LineItemID {
				return windows[a].line.LineItemID < windows[b].line.LineItemID
			}
			return windows[a].start < windows[b].start
		})
		cuts := lo.Uniq(lo.FlatMap(windows, func(w lineSlice, _ int) []int64 { return []int64{w.start, w.end} }))
		sort.Slice(cuts, func(a, b int) bool { return cuts[a] < cuts[b] })

		for i, w := range windows {
			for k := 0; k+1 < len(cuts); k++ {
				from, to := cuts[k], cuts[k+1]
				if from < w.start || to > w.end {
					continue
				}
				coveredByLowerLine := lo.ContainsBy(windows[:i], func(e lineSlice) bool { return e.start <= from && e.end >= to })
				primary := q.CountsPerLine() || !coveredByLowerLine
				out = append(out, lineSlice{
					line:     w.line,
					customer: w.customer,
					start:    from,
					end:      to,
					primary:  primary,
				})
			}
		}
	}
	return out
}

// linesCTE has one row per line slice.
func (b *breakdownSQLBuilder) linesCTE(prefix string, slices []lineSlice) string {
	var lineIDs, meterIDs, featureIDs, customerIDs, prices, listPrices []string
	var starts, ends, primary []int64
	for _, sl := range slices {
		lineIDs = append(lineIDs, sl.line.LineItemID)
		meterIDs = append(meterIDs, sl.line.MeterID)
		featureIDs = append(featureIDs, sl.line.FeatureID)
		customerIDs = append(customerIDs, sl.customer)
		starts = append(starts, sl.start)
		ends = append(ends, sl.end)
		prices = append(prices, sl.line.UnitPrice.String())
		listPrices = append(listPrices, sl.line.ListUnitPrice.String())
		primary = append(primary, lo.Ternary[int64](sl.primary, 1, 0))
	}
	return prefix + fmt.Sprintf(`lines AS (
    SELECT
        l.1 AS line_id,
        l.2 AS meter_id,
        l.3 AS feature_id,
        l.4 AS customer_id,
        toDateTime(l.5, 'UTC') AS w_start,
        toDateTime(l.6, 'UTC') AS w_end,
        toDecimal256(l.7, %[1]d) AS unit_price,
        toDecimal256(l.8, %[1]d) AS list_unit_price,
        l.9 = 1 AS is_primary
    FROM (SELECT arrayJoin(arrayZip(%[2]s, %[3]s, %[4]s, %[5]s, %[6]s, %[7]s, %[8]s, %[9]s, %[10]s)) AS l)
)`, usagePriceScale,
		b.bind(prefix+"line_ids", lineIDs), b.bind(prefix+"line_meter_ids", meterIDs), b.bind(prefix+"line_feature_ids", featureIDs),
		b.bind(prefix+"line_customer_ids", customerIDs), b.bind(prefix+"line_starts", starts), b.bind(prefix+"line_ends", ends),
		b.bind(prefix+"line_unit_prices", prices), b.bind(prefix+"line_list_unit_prices", listPrices), b.bind(prefix+"line_primary", primary))
}

// Aggregate quantities at a constant price before doing Decimal256 multiplications.
// Keep all dimension values until the outer query computes distincts and global totals.
func (b *breakdownSQLBuilder) pricedCTE() string {
	var ctes, branches []string
	b.bind("tenant_id", b.params.TenantID)
	b.bind("environment_id", b.params.EnvironmentID)
	for _, read := range b.usageReads() {
		prefix := ""
		if read.table == dailyUsageTable {
			prefix = "daily_"
		}
		ctes = append(ctes, b.linesCTE(prefix, read.slices))
		branches = append(branches, b.quantitySQL(prefix, read))
	}
	ctes = append(ctes, "quantities AS (\n"+strings.Join(branches, "\n    UNION ALL\n")+"\n)")
	ctes = append(ctes, `priced AS (
    SELECT *, qty * unit_price AS amount,
              qty * list_unit_price AS subtotal
    FROM quantities
)`)
	return strings.Join(ctes, ",\n")
}

func (b *breakdownSQLBuilder) quantitySQL(prefix string, read usageRead) string {
	// Widen before summing. A group can overflow Decimal128 even when each row fits.
	stamp, qty, count, final := "mu.timestamp", "sum(toDecimal256(mu.qty_total, 15))", "count()", ""
	// Column breakdowns can have almost as many line/group/column combinations
	// as daily rows. Price each matched rollup directly and sum in groupedCTE.
	priceDailyRows := read.table == dailyUsageTable && !b.window && b.query.Columns != nil
	if read.table == dailyUsageTable {
		stamp, qty, count = "mu.bucket_start", "sum(toDecimal256(mu.quantity, 15))", "toUInt64(sum(mu.event_count))"
		if priceDailyRows {
			qty, count = "toDecimal256(mu.quantity, 15)", "toUInt64(mu.event_count)"
		}
	} else if b.query.Deduplicate {
		final = " FINAL"
	}
	cols := []string{"l.line_id AS line_id", "l.is_primary AS is_primary", "l.unit_price AS unit_price", "l.list_unit_price AS list_unit_price",
		qty + " AS qty", count + " AS events"}
	groups := []string{"l.line_id", "l.is_primary", "l.unit_price", "l.list_unit_price"}
	for i, k := range b.keys {
		cols = append(cols, b.keyExpr(k, stamp)+" AS "+keyAlias(i))
		groups = append(groups, keyAlias(i))
	}
	if b.window {
		cols = append(cols, b.windowExpr(stamp)+" AS w")
		groups = append(groups, "w")
	}
	groupBy := ""
	if !priceDailyRows {
		groupBy = "\n    GROUP BY " + strings.Join(groups, ", ")
	}
	var customers, meters []string
	for _, sl := range read.slices {
		customers = append(customers, sl.customer)
		meters = append(meters, sl.line.MeterID)
	}
	return fmt.Sprintf(`    SELECT
        %s
    FROM %s AS mu%s
    INNER JOIN %slines AS l ON mu.meter_id = l.meter_id AND mu.external_customer_id = l.customer_id
    WHERE mu.tenant_id = @tenant_id
      AND mu.environment_id = @environment_id
      AND mu.external_customer_id IN %s
      AND mu.meter_id IN %s
      AND (%s)
      AND %s >= l.w_start AND %s < l.w_end%s`, strings.Join(cols, ",\n        "), read.table, final, prefix,
		b.bind(prefix+"customer_ids", lo.Uniq(customers)), b.bind(prefix+"meter_ids", lo.Uniq(meters)),
		b.timePredicate(prefix, stamp, read.slices), stamp, stamp, groupBy)
}

// Prune gaps between partial days before the join. The join applies exact per-line bounds.
func (b *breakdownSQLBuilder) timePredicate(prefix, stamp string, slices []lineSlice) string {
	ranges := append([]lineSlice(nil), slices...)
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].start < ranges[j].start })
	var terms []string
	for i := 0; i < len(ranges); {
		start, end := ranges[i].start, ranges[i].end
		i++
		for i < len(ranges) && ranges[i].start <= end {
			end = max(end, ranges[i].end)
			i++
		}
		name := fmt.Sprintf("%srange_%d_", prefix, len(terms))
		terms = append(terms, fmt.Sprintf("(%s >= %s AND %s < %s)", stamp, b.bind(name+"from", time.Unix(start, 0).UTC()), stamp, b.bind(name+"until", time.Unix(end, 0).UTC())))
	}
	return strings.Join(terms, " OR ")
}

// groupedCTE filters the priced events, then aggregates per group.
func (b *breakdownSQLBuilder) groupedCTE() string {
	groupCols := b.groupAliases()
	cols := append([]string{}, groupCols...)
	cols = append(cols, "sum(amount) AS g_amount", "sum(subtotal) AS g_subtotal", "sumIf(qty, is_primary) AS g_qty", "sumIf(events, is_primary) AS g_events")
	if b.query.Columns != nil {
		cols = append(cols, fmt.Sprintf("sumMap(map(%s, amount)) AS g_columns", b.alias(*b.query.Columns)))
	}
	if b.query.WithLineItemIDs {
		cols = append(cols, "groupUniqArray(line_id) AS g_line_ids")
	}
	for i, m := range b.query.Metrics {
		a := b.alias(m.Key)
		cols = append(cols,
			fmt.Sprintf("uniqExactIf(%[1]s, %[1]s != '') AS m%[2]d_count", a, i),
			fmt.Sprintf("groupUniqArrayIf(%[3]d)(%[1]s, %[1]s != '') AS m%[2]d_values", a, i, usageanalytics.MaxDistinctValues+1))
	}

	return fmt.Sprintf(`grouped AS (
    SELECT
        %s
    FROM priced%s
    GROUP BY %s
)`, strings.Join(cols, ",\n        "), b.filterWhere(groupCols), strings.Join(groupCols, ", "))
}

// filterWhere is the WHERE clause applying the filters and search to priced rows, or "".
func (b *breakdownSQLBuilder) filterWhere(groupCols []string) string {
	var conds []string
	for i, f := range b.query.Filters {
		cond := fmt.Sprintf("has(%s, %s)", b.bind(fmt.Sprintf("filter_%d", i), f.Values), b.alias(f.Key))
		if f.Op == usageanalytics.FilterNotIn {
			cond = "NOT " + cond
		}
		conds = append(conds, cond)
	}
	if b.query.Search != "" {
		search := b.bind("search", b.query.Search)
		matches := lo.Map(groupCols, func(a string, _ int) string {
			return fmt.Sprintf("positionCaseInsensitiveUTF8(%s, %s) > 0", a, search)
		})
		conds = append(conds, "("+strings.Join(matches, " OR ")+")")
	}
	if len(conds) == 0 {
		return ""
	}
	return "\n    WHERE " + strings.Join(conds, "\n      AND ")
}

func (b *breakdownSQLBuilder) groupAliases() []string {
	return lo.Map(b.query.GroupBy, func(k usageanalytics.Key, _ int) string { return b.alias(k) })
}

// outerSelect returns the page of groups, with totals over every group as window aggregates so rows,
// totals and the count come from the same read.
func (b *breakdownSQLBuilder) outerSelect() string {
	groupCols := b.groupAliases()
	cols := append([]string{}, groupCols...)
	cols = append(cols, "toString(g_amount)", "toString(g_subtotal)", "toString(g_qty)", "g_events")
	if b.query.Columns != nil {
		cols = append(cols, "mapApply((k, v) -> (k, toString(v)), g_columns)")
	}
	if b.query.WithLineItemIDs {
		cols = append(cols, "g_line_ids")
	}
	for i := range b.query.Metrics {
		cols = append(cols, fmt.Sprintf("m%d_count", i), fmt.Sprintf("m%d_values", i))
	}
	cols = append(cols,
		"count() OVER () AS total_count",
		"toString(sum(g_amount) OVER ())",
		"toString(sum(g_subtotal) OVER ())",
		"toString(sum(g_qty) OVER ())",
		"sum(g_events) OVER ()")
	if b.query.Columns != nil {
		cols = append(cols, "mapApply((k, v) -> (k, toString(v)), sumMap(g_columns) OVER ())")
	}

	return fmt.Sprintf(`SELECT
    %s
FROM grouped
ORDER BY %s
LIMIT %s OFFSET %s`, strings.Join(cols, ",\n    "), strings.Join(b.orderBy(groupCols), ", "),
		b.bind("limit", b.query.Limit), b.bind("offset", b.query.Offset))
}

// orderBy sorts by the requested field, then by the group values so equal rows keep a stable order.
func (b *breakdownSQLBuilder) orderBy(groupCols []string) []string {
	dir := "ASC"
	if b.query.Sort.Desc {
		dir = "DESC"
	}
	var primary string
	switch b.query.Sort.Field {
	case usageanalytics.SortAmount:
		primary = "g_amount"
	case usageanalytics.SortUsage:
		primary = "g_qty"
	case usageanalytics.SortEventCount:
		primary = "g_events"
	case usageanalytics.SortColumn:
		primary = fmt.Sprintf("g_columns[%s]", b.bind("sort_column", b.query.Sort.Column))
	case usageanalytics.SortName:
		return lo.Map(groupCols, func(a string, _ int) string { return a + " " + dir })
	}
	return append([]string{primary + " " + dir}, lo.Map(groupCols, func(a string, _ int) string { return a + " ASC" })...)
}

// sqlStringLiteral quotes s as a ClickHouse string literal.
func sqlStringLiteral(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + r.Replace(s) + "'"
}
