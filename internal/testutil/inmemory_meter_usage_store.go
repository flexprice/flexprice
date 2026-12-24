package testutil

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryMeterUsageStore implements events.MeterUsageRepository for testing.
// It mirrors the ClickHouse SQL behavior in Go:
//   - All six aggregations (SUM, COUNT, COUNT_UNIQUE, MAX, AVG, LATEST)
//   - Window bucketing with billing-anchor MONTH support
//   - group_by over meter_id / source / properties.<field>
//   - Property filters (equality and IN)
//   - Source filters
//   - Time-series Points for detailed analytics when WindowSize is set
//   - Bucketed meters (MAX/SUM with bucket_size) with optional GroupByProperty
//
// Each query method matches the corresponding ClickHouse SQL so service-layer
// tests can exercise the real aggregation logic without a ClickHouse instance.
type InMemoryMeterUsageStore struct {
	mu      sync.RWMutex
	records []*events.MeterUsage
}

func NewInMemoryMeterUsageStore() *InMemoryMeterUsageStore {
	return &InMemoryMeterUsageStore{}
}

func (s *InMemoryMeterUsageStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = nil
}

func (s *InMemoryMeterUsageStore) BulkInsertMeterUsage(_ context.Context, records []*events.MeterUsage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, records...)
	return nil
}

func (s *InMemoryMeterUsageStore) IsDuplicate(_ context.Context, meterID, uniqueHash string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.records {
		if r.MeterID == meterID && r.UniqueHash == uniqueHash {
			return true, nil
		}
	}
	return false, nil
}

// ---------------------------------------------------------------------------
// Filter helpers (mirror BuildWhereClause / BuildDetailedWhereClause)
// ---------------------------------------------------------------------------

// matchRecord checks the scalar-query WHERE clause:
// tenant/env/customer/meter/time window + COUNT_UNIQUE's unique_hash filter.
func matchRecord(r *events.MeterUsage, p *events.MeterUsageQueryParams) bool {
	if p.TenantID != "" && r.TenantID != p.TenantID {
		return false
	}
	if p.EnvironmentID != "" && r.EnvironmentID != p.EnvironmentID {
		return false
	}
	if p.MeterID != "" && r.MeterID != p.MeterID {
		return false
	}
	if len(p.MeterIDs) > 0 && !containsString(p.MeterIDs, r.MeterID) {
		return false
	}
	if len(p.TimeRanges) > 0 {
		inAny := false
		for _, tr := range p.TimeRanges {
			if !r.Timestamp.Before(tr.Start) && r.Timestamp.Before(tr.End) {
				inAny = true
				break
			}
		}
		if !inAny {
			return false
		}
	} else {
		if !p.StartTime.IsZero() && r.Timestamp.Before(p.StartTime) {
			return false
		}
		if !p.EndTime.IsZero() && !r.Timestamp.Before(p.EndTime) {
			return false
		}
	}
	if p.ExternalCustomerID != "" && r.ExternalCustomerID != p.ExternalCustomerID {
		return false
	}
	if len(p.ExternalCustomerIDs) > 0 && !containsString(p.ExternalCustomerIDs, r.ExternalCustomerID) {
		return false
	}
	if p.AggregationType == types.AggregationCountUnique && r.UniqueHash == "" {
		return false
	}
	if len(p.Sources) > 0 && !containsString(p.Sources, r.Source) {
		return false
	}
	if len(p.PropertyFilters) > 0 {
		for key, allowed := range p.PropertyFilters {
			if len(allowed) == 0 {
				continue
			}
			if !containsString(allowed, propertyValue(r.Properties, key)) {
				return false
			}
		}
	}
	return true
}

// matchDetailedRecord checks the detailed-analytics WHERE clause:
// scalar filters + source filter + property filters. COUNT_UNIQUE's
// unique_hash filter is NOT applied here (matching ClickHouse — the
// detailed query includes count_unique alongside other aggregations and
// computes it as COUNT(DISTINCT unique_hash) without WHERE exclusion).
func matchDetailedRecord(r *events.MeterUsage, p *events.MeterUsageDetailedAnalyticsParams) bool {
	if p.TenantID != "" && r.TenantID != p.TenantID {
		return false
	}
	if p.EnvironmentID != "" && r.EnvironmentID != p.EnvironmentID {
		return false
	}
	if p.ExternalCustomerID != "" && r.ExternalCustomerID != p.ExternalCustomerID {
		return false
	}
	if len(p.ExternalCustomerIDs) > 0 && !containsString(p.ExternalCustomerIDs, r.ExternalCustomerID) {
		return false
	}
	if len(p.MeterIDs) > 0 && !containsString(p.MeterIDs, r.MeterID) {
		return false
	}
	if !p.StartTime.IsZero() && r.Timestamp.Before(p.StartTime) {
		return false
	}
	if !p.EndTime.IsZero() && !r.Timestamp.Before(p.EndTime) {
		return false
	}
	if len(p.Sources) > 0 && !containsString(p.Sources, r.Source) {
		return false
	}
	if len(p.PropertyFilters) > 0 {
		for key, allowed := range p.PropertyFilters {
			if len(allowed) == 0 {
				continue
			}
			v := propertyValue(r.Properties, key)
			if !containsString(allowed, v) {
				return false
			}
		}
	}
	return true
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// propertyValue reads a property as string from the event's Properties map.
// Mirrors JSONExtractString — missing keys return "".
func propertyValue(props map[string]interface{}, key string) string {
	if props == nil {
		return ""
	}
	v, ok := props[key]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

// ---------------------------------------------------------------------------
// Window bucketing (mirrors formatWindowSize / formatWindowSizeWithBillingAnchor)
// ---------------------------------------------------------------------------

// truncateToWindow returns the start of the window that t falls in.
// Returns time.Time{} when ws is empty (no bucketing requested).
func truncateToWindow(t time.Time, ws types.WindowSize, billingAnchor *time.Time) time.Time {
	t = t.UTC()
	switch ws {
	case "":
		return time.Time{}
	case types.WindowSizeMinute:
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	case types.WindowSize15Min:
		return truncateInterval(t, 15*time.Minute)
	case types.WindowSize30Min:
		return truncateInterval(t, 30*time.Minute)
	case types.WindowSizeHour:
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
	case types.WindowSize3Hour:
		return truncateHourInterval(t, 3)
	case types.WindowSize6Hour:
		return truncateHourInterval(t, 6)
	case types.WindowSize12Hour:
		return truncateHourInterval(t, 12)
	case types.WindowSizeDay:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case types.WindowSizeWeek:
		// ClickHouse toStartOfWeek default mode (0) starts on Sunday.
		offset := int(t.Weekday()) // Sunday=0..Saturday=6
		monday := t.AddDate(0, 0, -offset)
		return time.Date(monday.Year(), monday.Month(), monday.Day(), 0, 0, 0, 0, time.UTC)
	case types.WindowSizeMonth:
		if billingAnchor != nil {
			anchorDay := billingAnchor.Day()
			shifted := t.AddDate(0, 0, -(anchorDay - 1))
			monthStart := time.Date(shifted.Year(), shifted.Month(), 1, 0, 0, 0, 0, time.UTC)
			return monthStart.AddDate(0, 0, anchorDay-1)
		}
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	default:
		return time.Time{}
	}
}

func truncateInterval(t time.Time, d time.Duration) time.Time {
	dayStart := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	delta := t.Sub(dayStart)
	buckets := int64(delta / d)
	return dayStart.Add(time.Duration(buckets) * d)
}

func truncateHourInterval(t time.Time, hours int) time.Time {
	dayStart := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	bucket := t.Hour() / hours
	return dayStart.Add(time.Duration(bucket*hours) * time.Hour)
}

// ---------------------------------------------------------------------------
// Aggregation primitives (mirror the SQL aggregation functions)
// ---------------------------------------------------------------------------

// aggregateScalar reduces a slice of records to a single value per the agg type.
// Empty input yields decimal.Zero (matches ClickHouse aggregate-of-empty semantics).
func aggregateScalar(records []*events.MeterUsage, aggType types.AggregationType) decimal.Decimal {
	if len(records) == 0 {
		return decimal.Zero
	}
	switch aggType {
	case types.AggregationCount:
		return decimal.NewFromInt(int64(distinctIDCount(records)))
	case types.AggregationCountUnique:
		return decimal.NewFromInt(int64(distinctUniqueHashCount(records)))
	case types.AggregationMax:
		max := records[0].QtyTotal
		for _, r := range records[1:] {
			if r.QtyTotal.GreaterThan(max) {
				max = r.QtyTotal
			}
		}
		return max
	case types.AggregationAvg:
		var sum decimal.Decimal
		for _, r := range records {
			sum = sum.Add(r.QtyTotal)
		}
		return sum.Div(decimal.NewFromInt(int64(len(records))))
	case types.AggregationLatest:
		latest := records[0]
		for _, r := range records[1:] {
			if r.Timestamp.After(latest.Timestamp) {
				latest = r
			}
		}
		return latest.QtyTotal
	default: // SUM, SumWithMultiplier, WeightedSum
		var sum decimal.Decimal
		for _, r := range records {
			sum = sum.Add(r.QtyTotal)
		}
		return sum
	}
}

func distinctIDCount(records []*events.MeterUsage) int {
	seen := make(map[string]struct{}, len(records))
	for _, r := range records {
		seen[r.ID] = struct{}{}
	}
	return len(seen)
}

func distinctUniqueHashCount(records []*events.MeterUsage) int {
	seen := make(map[string]struct{}, len(records))
	for _, r := range records {
		// Matches ClickHouse COUNT(DISTINCT unique_hash): empty strings are
		// counted as a distinct value. Single-meter scalar queries pre-filter
		// empty hashes via matchRecord, so this only differs for detailed
		// analytics where multiple aggregations are computed together.
		seen[r.UniqueHash] = struct{}{}
	}
	return len(seen)
}

// ---------------------------------------------------------------------------
// GetUsage / GetUsageMultiMeter
// ---------------------------------------------------------------------------

func (s *InMemoryMeterUsageStore) GetEarliestUsageTimestamp(_ context.Context, params *events.MeterUsageQueryParams) (*time.Time, error) {
	// An empty scope silently matches every tenant here but matches nothing in
	// real ClickHouse (BuildWhereClause always binds tenant/env) — either way
	// the request is malformed, so fail loudly and let tests catch it.
	if params == nil || params.TenantID == "" || params.EnvironmentID == "" {
		return nil, ierr.NewError("tenant_id and environment_id are required").Mark(ierr.ErrValidation)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var earliest *time.Time
	for _, r := range s.records {
		if !matchRecord(r, params) {
			continue
		}
		if earliest == nil || r.Timestamp.Before(*earliest) {
			ts := r.Timestamp.UTC()
			earliest = &ts
		}
	}
	return earliest, nil
}

func (s *InMemoryMeterUsageStore) GetUsage(_ context.Context, params *events.MeterUsageQueryParams) (*events.MeterUsageAggregationResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	matched := make([]*events.MeterUsage, 0)
	for _, r := range s.records {
		if matchRecord(r, params) {
			matched = append(matched, r)
		}
	}

	result := &events.MeterUsageAggregationResult{
		MeterID:         params.MeterID,
		AggregationType: params.AggregationType,
	}

	if params.WindowSize == "" {
		result.TotalValue = aggregateScalar(matched, params.AggregationType)
		result.EventCount = uint64(distinctIDCount(matched)) // #nosec G115 -- test store, bounded
		return result, nil
	}

	// Windowed: bucket records, aggregate per bucket, accumulate total + points.
	buckets := bucketRecords(matched, params.WindowSize, params.BillingAnchor)
	points := make([]events.MeterUsageResult, 0, len(buckets))
	for _, b := range buckets {
		points = append(points, events.MeterUsageResult{
			WindowStart: b.start,
			Value:       aggregateScalar(b.records, params.AggregationType),
			EventCount:  uint64(distinctIDCount(b.records)), // #nosec G115 -- test store, bounded
		})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].WindowStart.Before(points[j].WindowStart) })

	for _, p := range points {
		result.TotalValue = result.TotalValue.Add(p.Value)
		result.EventCount += p.EventCount
	}
	result.Points = points
	return result, nil
}

func (s *InMemoryMeterUsageStore) GetUsageMultiMeter(_ context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterUsageAggregationResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	byMeter := make(map[string][]*events.MeterUsage)
	for _, r := range s.records {
		if !matchRecord(r, params) {
			continue
		}
		byMeter[r.MeterID] = append(byMeter[r.MeterID], r)
	}

	results := make([]*events.MeterUsageAggregationResult, 0, len(byMeter))
	for meterID, recs := range byMeter {
		res := &events.MeterUsageAggregationResult{
			MeterID:         meterID,
			AggregationType: params.AggregationType,
		}

		if params.WindowSize == "" {
			res.TotalValue = aggregateScalar(recs, params.AggregationType)
			res.EventCount = uint64(distinctIDCount(recs)) // #nosec G115 -- test store, bounded
			results = append(results, res)
			continue
		}

		buckets := bucketRecords(recs, params.WindowSize, params.BillingAnchor)
		dims := parseInMemoryGroupBy(params.GroupBy)
		points := make([]events.MeterUsageResult, 0, len(buckets))
		for _, b := range buckets {
			groups := groupMeterUsageRecords(b.records, dims)
			keys := lo.Keys(groups)
			sort.Strings(keys)
			for _, key := range keys {
				points = append(points, events.MeterUsageResult{
					WindowStart: b.start,
					Value:       aggregateScalar(groups[key], params.AggregationType),
					EventCount:  uint64(distinctIDCount(groups[key])), // #nosec G115 -- test store, bounded
				})
			}
		}
		sort.SliceStable(points, func(i, j int) bool { return points[i].WindowStart.Before(points[j].WindowStart) })
		for _, p := range points {
			res.TotalValue = res.TotalValue.Add(p.Value)
			res.EventCount += p.EventCount
		}
		res.Points = points
		results = append(results, res)
	}
	return results, nil
}

type recordBucket struct {
	start   time.Time
	records []*events.MeterUsage
}

func bucketRecords(records []*events.MeterUsage, ws types.WindowSize, anchor *time.Time) []recordBucket {
	if ws == "" {
		return nil
	}
	byStart := make(map[time.Time][]*events.MeterUsage)
	for _, r := range records {
		key := truncateToWindow(r.Timestamp, ws, anchor)
		byStart[key] = append(byStart[key], r)
	}
	out := make([]recordBucket, 0, len(byStart))
	for k, v := range byStart {
		out = append(out, recordBucket{start: k, records: v})
	}
	return out
}

// ---------------------------------------------------------------------------
// GetUsageForBucketedMeters
// ---------------------------------------------------------------------------

// GetUsageForBucketedMeters implements the bucketed-meter SQL (BuildBucketedQuery):
//   - WindowSize defines the bucket boundaries.
//   - GroupByProperty (when set) sub-buckets each window by a JSON property.
//   - AggregationType selects MAX (default) or SUM as the per-(bucket[, group]) reducer.
//   - result.Value = sum of all per-bucket values (matches "SELECT sum(...) AS total").
func (s *InMemoryMeterUsageStore) GetUsageForBucketedMeters(_ context.Context, params *events.MeterUsageQueryParams) (*events.AggregationResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	matched := make([]*events.MeterUsage, 0)
	for _, r := range s.records {
		if matchRecord(r, params) {
			matched = append(matched, r)
		}
	}

	result := &events.AggregationResult{
		Type:    params.AggregationType,
		MeterID: params.MeterID,
	}

	aggFn := func(recs []*events.MeterUsage) decimal.Decimal {
		if params.AggregationType == types.AggregationSum {
			return aggregateScalar(recs, types.AggregationSum)
		}
		return aggregateScalar(recs, types.AggregationMax)
	}

	dims := parseInMemoryGroupBy(params.GroupBy)

	// Bucket records by window first.
	byBucket := make(map[time.Time][]*events.MeterUsage)
	for _, r := range matched {
		key := truncateToWindow(r.Timestamp, params.WindowSize, params.BillingAnchor)
		byBucket[key] = append(byBucket[key], r)
	}

	type entry struct {
		bucket     time.Time
		groupKey   string
		value      decimal.Decimal
		eventCount uint64
	}
	entries := make([]entry, 0)

	if len(dims) > 0 {
		// Build a deterministic per-(bucket, combo) entry. We don't surface the
		// combo dim values on UsageResult — billing's CalculateCostFromUsageResults
		// only reads Value, and per-row group identity isn't consumed downstream.
		// groupKey is just used here for stable sort order within a bucket.
		for bucket, recs := range byBucket {
			byCombo := groupMeterUsageRecords(recs, dims)
			for k, crecs := range byCombo {
				entries = append(entries, entry{
					bucket:     bucket,
					groupKey:   k,
					value:      aggFn(crecs),
					eventCount: uint64(distinctIDCount(crecs)), // #nosec G115 -- test store, bounded
				})
			}
		}
		sort.Slice(entries, func(i, j int) bool {
			if !entries[i].bucket.Equal(entries[j].bucket) {
				return entries[i].bucket.Before(entries[j].bucket)
			}
			return entries[i].groupKey < entries[j].groupKey
		})
	} else {
		for bucket, recs := range byBucket {
			entries = append(entries, entry{
				bucket:     bucket,
				value:      aggFn(recs),
				eventCount: uint64(distinctIDCount(recs)), // #nosec G115 -- test store, bounded
			})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].bucket.Before(entries[j].bucket) })
	}

	for _, e := range entries {
		result.Value = result.Value.Add(e.value)
		result.EventCount += e.eventCount
		// Legacy group_key is intentionally dropped; per-group rows still
		// carry their own Value, which is what billing consumes.
		result.Results = append(result.Results, events.UsageResult{
			WindowSize: e.bucket,
			Value:      e.value,
			EventCount: e.eventCount,
		})
	}
	return result, nil
}

func (s *InMemoryMeterUsageStore) GetBucketedUsageMultiMeter(ctx context.Context, params *events.MeterUsageQueryParams) (map[string]*events.AggregationResult, error) {
	resultByMeter := make(map[string]*events.AggregationResult)
	for _, meterID := range params.MeterIDs {
		meterParams := *params
		meterParams.MeterID = meterID
		meterParams.MeterIDs = nil

		result, err := s.GetUsageForBucketedMeters(ctx, &meterParams)
		if err != nil {
			return nil, err
		}
		if len(result.Results) > 0 {
			resultByMeter[meterID] = result
		}
	}
	return resultByMeter, nil
}

// GetUsageForBucketedMetersDetailed mirrors the SQL pattern:
//   - aggregate per (combo) → one MeterUsageDetailedResult per combo
//     with TotalUsage / EventCount / MaxUsage already rolled up across buckets,
//   - then per-bucket Points filtered to that combo.
//
// When GroupBy is empty, returns nil so the caller falls back to
// GetUsageForBucketedMeters.
func (s *InMemoryMeterUsageStore) GetUsageForBucketedMetersDetailed(_ context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterUsageDetailedResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dims := parseInMemoryGroupBy(params.GroupBy)
	if len(dims) == 0 {
		return nil, nil
	}

	matched := make([]*events.MeterUsage, 0)
	for _, r := range s.records {
		if matchRecord(r, params) {
			matched = append(matched, r)
		}
	}

	aggFn := func(recs []*events.MeterUsage) decimal.Decimal {
		if params.AggregationType == types.AggregationSum {
			return aggregateScalar(recs, types.AggregationSum)
		}
		return aggregateScalar(recs, types.AggregationMax)
	}

	// Group matched records by (bucket, combo) — the inner CTE in SQL.
	type comboKey struct {
		source string
		props  string
	}
	dimCombo := func(r *events.MeterUsage) (comboKey, string, map[string]string) {
		ck := comboKey{}
		propMap := make(map[string]string)
		var parts []string
		for _, d := range dims {
			if d.isSource {
				ck.source = r.Source
			} else {
				v := propertyValue(r.Properties, d.propName)
				propMap[d.propName] = v
				parts = append(parts, d.propName+"="+v)
			}
		}
		ck.props = strings.Join(parts, "|")
		return ck, ck.source, propMap
	}

	type bucketCell struct {
		value      decimal.Decimal
		eventCount uint64
	}
	type comboState struct {
		source string
		props  map[string]string
		// per-bucket cells in chronological order
		buckets []time.Time
		cells   map[time.Time]*bucketCell
		total   decimal.Decimal
		eventTC uint64
	}
	combos := make(map[comboKey]*comboState)

	byBucket := make(map[time.Time][]*events.MeterUsage)
	for _, r := range matched {
		bk := truncateToWindow(r.Timestamp, params.WindowSize, params.BillingAnchor)
		byBucket[bk] = append(byBucket[bk], r)
	}
	for bucket, recs := range byBucket {
		byComboBucket := make(map[comboKey][]*events.MeterUsage)
		for _, r := range recs {
			ck, _, _ := dimCombo(r)
			byComboBucket[ck] = append(byComboBucket[ck], r)
		}
		for ck, crecs := range byComboBucket {
			cs, ok := combos[ck]
			if !ok {
				_, src, props := dimCombo(crecs[0])
				cs = &comboState{
					source: src,
					props:  props,
					cells:  make(map[time.Time]*bucketCell),
				}
				combos[ck] = cs
			}
			v := aggFn(crecs)
			ec := uint64(distinctIDCount(crecs)) // #nosec G115 -- test store, bounded
			cs.cells[bucket] = &bucketCell{value: v, eventCount: ec}
			cs.buckets = append(cs.buckets, bucket)
			cs.total = cs.total.Add(v)
			cs.eventTC += ec
		}
	}

	// Materialize sorted by source then props, then per-combo buckets sorted by time.
	keys := make([]comboKey, 0, len(combos))
	for k := range combos {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].source != keys[j].source {
			return keys[i].source < keys[j].source
		}
		return keys[i].props < keys[j].props
	})

	results := make([]*events.MeterUsageDetailedResult, 0, len(keys))
	for _, k := range keys {
		cs := combos[k]
		// cs.props keeps empty values so the combo key groups events that
		// share missing-property semantics; the result Properties map must
		// drop empties to match the SQL repo's scan behavior and feature-side
		// parity.
		visibleProps := make(map[string]string, len(cs.props))
		for pk, pv := range cs.props {
			if pv != "" {
				visibleProps[pk] = pv
			}
		}
		res := &events.MeterUsageDetailedResult{
			MeterID:    params.MeterID,
			Source:     cs.source,
			Properties: visibleProps,
			TotalUsage: cs.total,
			EventCount: cs.eventTC,
		}
		if params.AggregationType != types.AggregationSum {
			res.MaxUsage = cs.total
		}
		if params.WindowSize != "" {
			sort.Slice(cs.buckets, func(i, j int) bool { return cs.buckets[i].Before(cs.buckets[j]) })
			pts := make([]events.MeterUsageDetailedPoint, 0, len(cs.buckets))
			for _, bk := range cs.buckets {
				cell := cs.cells[bk]
				p := events.MeterUsageDetailedPoint{
					WindowStart: bk,
					TotalUsage:  cell.value,
					EventCount:  cell.eventCount,
				}
				if params.AggregationType != types.AggregationSum {
					p.MaxUsage = cell.value
				}
				pts = append(pts, p)
			}
			res.Points = pts
		}
		results = append(results, res)
	}
	return results, nil
}

// inMemoryGroupByDim is the in-memory mirror of the SQL builder's
// BucketedGroupByDim. Defined locally to avoid the testutil → clickhouse
// repo import that would create a cycle.
type inMemoryGroupByDim struct {
	isSource bool
	propName string
}

// parseInMemoryGroupBy mirrors clickhouse.bucketedGroupByDims: honors
// "source" and "properties.X" entries, drops anything else (feature_id,
// meter_id, unrecognized values), dedupes.
func parseInMemoryGroupBy(groupBy []string) []inMemoryGroupByDim {
	if len(groupBy) == 0 {
		return nil
	}
	out := make([]inMemoryGroupByDim, 0, len(groupBy))
	seen := make(map[string]struct{}, len(groupBy))
	for _, g := range groupBy {
		switch {
		case g == "source":
			if _, ok := seen["source"]; ok {
				continue
			}
			seen["source"] = struct{}{}
			out = append(out, inMemoryGroupByDim{isSource: true})
		case strings.HasPrefix(g, "properties."):
			propName := strings.TrimPrefix(g, "properties.")
			if propName == "" {
				continue
			}
			key := "p:" + propName
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, inMemoryGroupByDim{propName: propName})
		}
	}
	return out
}

// groupMeterUsageRecords encodes the dimension tuple so values containing delimiters stay distinct.
func groupMeterUsageRecords(records []*events.MeterUsage, dims []inMemoryGroupByDim) map[string][]*events.MeterUsage {
	groups := make(map[string][]*events.MeterUsage)
	for _, record := range records {
		values := make([]string, len(dims))
		for i, dim := range dims {
			if dim.isSource {
				values[i] = record.Source
			} else {
				values[i] = propertyValue(record.Properties, dim.propName)
			}
		}
		key, _ := json.Marshal(values) // A string slice always marshals successfully.
		groups[string(key)] = append(groups[string(key)], record)
	}
	return groups
}

// propsString produces a deterministic serialization for entry.props sorting.
func propsString(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, "|")
}

// ---------------------------------------------------------------------------
// GetDistinctMeterIDs
// ---------------------------------------------------------------------------

func (s *InMemoryMeterUsageStore) GetUsageByCustomerAndMeter(_ context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterTotal, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	byCustomerMeter := make(map[string]*events.MeterTotal)
	seen := make(map[string]struct{})
	for _, r := range s.records {
		if !matchRecord(r, params) {
			continue
		}
		var day time.Time
		if params.WindowSize == types.WindowSizeDay {
			day = r.Timestamp.UTC().Truncate(24 * time.Hour)
		}
		// An id is counted once per group: per day when grouping by day, as ClickHouse does.
		key := r.MeterID + "|" + r.ID + "|" + day.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		customerMeter := r.ExternalCustomerID + "|" + r.MeterID + "|" + day.String()
		t, ok := byCustomerMeter[customerMeter]
		switch {
		case !ok:
			t = &events.MeterTotal{ExternalCustomerID: r.ExternalCustomerID, MeterID: r.MeterID, Day: day, Quantity: r.QtyTotal}
			if params.AggregationType == types.AggregationCount {
				t.Quantity = decimal.NewFromInt(1)
			}
			byCustomerMeter[customerMeter] = t
		case params.AggregationType == types.AggregationCount:
			t.Quantity = t.Quantity.Add(decimal.NewFromInt(1))
		case params.AggregationType == types.AggregationMax:
			if r.QtyTotal.GreaterThan(t.Quantity) {
				t.Quantity = r.QtyTotal
			}
		default:
			t.Quantity = t.Quantity.Add(r.QtyTotal)
		}
	}
	totals := make([]*events.MeterTotal, 0, len(byCustomerMeter))
	for _, t := range byCustomerMeter {
		totals = append(totals, t)
	}
	sort.Slice(totals, func(i, j int) bool {
		if totals[i].MeterID != totals[j].MeterID {
			return totals[i].MeterID < totals[j].MeterID
		}
		return totals[i].Day.Before(totals[j].Day)
	})
	return totals, nil
}

func (s *InMemoryMeterUsageStore) GetUsageByRanges(_ context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterRangeTotal, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	byMeterRange := make(map[string]*events.MeterRangeTotal)
	seen := make(map[string]struct{})
	for _, r := range s.records {
		if !matchRecord(r, &events.MeterUsageQueryParams{TenantID: params.TenantID, EnvironmentID: params.EnvironmentID,
			ExternalCustomerID: params.ExternalCustomerID, MeterIDs: params.MeterIDs}) {
			continue
		}
		// ClickHouse compares the whole-second timestamp column with whole-second bounds.
		at := r.Timestamp.Truncate(time.Second)
		rangeIndex := -1
		for i, tr := range params.TimeRanges {
			if !at.Before(tr.Start.Truncate(time.Second)) && at.Before(tr.End.Truncate(time.Second)) {
				rangeIndex = i
				break
			}
		}
		if rangeIndex < 0 {
			continue
		}
		key := fmt.Sprintf("%s|%d", r.MeterID, rangeIndex)
		// An id is counted once per group, as ClickHouse does.
		if _, dup := seen[key+"|"+r.ID]; dup {
			continue
		}
		seen[key+"|"+r.ID] = struct{}{}
		t, ok := byMeterRange[key]
		switch {
		case !ok:
			t = &events.MeterRangeTotal{MeterID: r.MeterID, Range: rangeIndex, Quantity: r.QtyTotal}
			if params.AggregationType == types.AggregationCount {
				t.Quantity = decimal.NewFromInt(1)
			}
			byMeterRange[key] = t
		case params.AggregationType == types.AggregationCount:
			t.Quantity = t.Quantity.Add(decimal.NewFromInt(1))
		case params.AggregationType == types.AggregationMax:
			if r.QtyTotal.GreaterThan(t.Quantity) {
				t.Quantity = r.QtyTotal
			}
		default:
			t.Quantity = t.Quantity.Add(r.QtyTotal)
		}
	}
	totals := make([]*events.MeterRangeTotal, 0, len(byMeterRange))
	for _, t := range byMeterRange {
		totals = append(totals, t)
	}
	sort.Slice(totals, func(i, j int) bool {
		if totals[i].MeterID != totals[j].MeterID {
			return totals[i].MeterID < totals[j].MeterID
		}
		return totals[i].Range < totals[j].Range
	})
	return totals, nil
}

func (s *InMemoryMeterUsageStore) GetDistinctMeterIDs(_ context.Context, params *events.MeterUsageQueryParams) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]struct{})
	for _, r := range s.records {
		if !matchRecord(r, params) {
			continue
		}
		seen[r.MeterID] = struct{}{}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (s *InMemoryMeterUsageStore) GetSourcesForBucketedMeter(_ context.Context, params *events.MeterUsageQueryParams) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]struct{})
	for _, r := range s.records {
		if !matchRecord(r, params) {
			continue
		}
		if r.Source != "" {
			seen[r.Source] = struct{}{}
		}
	}
	sources := make([]string, 0, len(seen))
	for src := range seen {
		sources = append(sources, src)
	}
	sort.Strings(sources)
	return sources, nil
}

// ---------------------------------------------------------------------------
// GetDetailedAnalytics
// ---------------------------------------------------------------------------

// detailedGroupKey is the composite key produced by params.GroupBy for one record.
// It's used as a map key (so each field is positional and stringly-encoded).
type detailedGroupKey struct {
	meterID            string
	source             string
	externalCustomerID string
	properties         string // joined "k=v|k=v" of all property dims, in GroupBy order
}

// buildDetailedGroupKey extracts the group dims for a record matching params.GroupBy.
// Also returns the per-property values (for Properties on the result struct).
func buildDetailedGroupKey(r *events.MeterUsage, groupBy []string) (detailedGroupKey, map[string]string) {
	k := detailedGroupKey{}
	props := make(map[string]string)
	parts := make([]string, 0)
	for _, g := range groupBy {
		switch {
		case g == "meter_id":
			k.meterID = r.MeterID
		case g == "source":
			k.source = r.Source
		case g == "external_customer_id":
			k.externalCustomerID = r.ExternalCustomerID
		case strings.HasPrefix(g, "properties."):
			name := strings.TrimPrefix(g, "properties.")
			v := propertyValue(r.Properties, name)
			props[name] = v
			parts = append(parts, name+"="+v)
		}
	}
	k.properties = strings.Join(parts, "|")
	return k, props
}

func (s *InMemoryMeterUsageStore) GetDetailedAnalytics(_ context.Context, params *events.MeterUsageDetailedAnalyticsParams) ([]*events.MeterUsageDetailedResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	matched := make([]*events.MeterUsage, 0)
	for _, r := range s.records {
		if matchDetailedRecord(r, params) {
			matched = append(matched, r)
		}
	}

	sourceInGroupBy := containsString(params.GroupBy, "source")

	type group struct {
		key                detailedGroupKey
		meterID            string
		source             string
		externalCustomerID string
		properties         map[string]string
		records            []*events.MeterUsage
	}
	byKey := make(map[detailedGroupKey]*group)
	for _, r := range matched {
		key, props := buildDetailedGroupKey(r, params.GroupBy)
		g, ok := byKey[key]
		if !ok {
			g = &group{
				key:                key,
				meterID:            key.meterID,
				source:             key.source,
				externalCustomerID: key.externalCustomerID,
				properties:         props,
			}
			byKey[key] = g
		}
		g.records = append(g.records, r)
	}

	results := make([]*events.MeterUsageDetailedResult, 0, len(byKey))
	for _, g := range byKey {
		eventCount := uint64(distinctIDCount(g.records))          // #nosec G115 -- test store, bounded
		countUnique := uint64(distinctUniqueHashCount(g.records)) // #nosec G115 -- test store, bounded
		res := &events.MeterUsageDetailedResult{
			MeterID:            g.meterID,
			Source:             g.source,
			ExternalCustomerID: g.externalCustomerID,
			Properties:         g.properties,
			TotalUsage:         primaryAggregationValue(g.records, params.AggregationTypes, eventCount, countUnique),
			MaxUsage:           aggregateScalar(g.records, types.AggregationMax),
			LatestUsage:        aggregateScalar(g.records, types.AggregationLatest),
			CountUniqueUsage:   countUnique,
			EventCount:         eventCount,
		}

		// When source isn't a group dimension, ClickHouse returns groupUniqArray(source)
		// — the set of distinct sources contributing to this group.
		if !sourceInGroupBy {
			srcs := make(map[string]struct{})
			for _, r := range g.records {
				srcs[r.Source] = struct{}{}
			}
			sources := make([]string, 0, len(srcs))
			for s := range srcs {
				sources = append(sources, s)
			}
			sort.Strings(sources)
			res.Sources = sources
		}

		if params.WindowSize != "" {
			res.Points = computeDetailedPoints(g.records, params.WindowSize, params.BillingAnchor, params.AggregationTypes)
		}

		results = append(results, res)
	}

	// Deterministic ordering: by meter_id, then source, then properties string.
	sort.Slice(results, func(i, j int) bool {
		if results[i].MeterID != results[j].MeterID {
			return results[i].MeterID < results[j].MeterID
		}
		if results[i].Source != results[j].Source {
			return results[i].Source < results[j].Source
		}
		if results[i].ExternalCustomerID != results[j].ExternalCustomerID {
			return results[i].ExternalCustomerID < results[j].ExternalCustomerID
		}
		return propertiesString(results[i].Properties) < propertiesString(results[j].Properties)
	})

	return results, nil
}

// computeDetailedPoints buckets a group's records by WindowSize and mirrors
// buildMeterUsageAggregationColumns: total_usage holds the primary aggregation
// result, per-type columns retain their independent values.
func computeDetailedPoints(records []*events.MeterUsage, ws types.WindowSize, anchor *time.Time, aggTypes []types.AggregationType) []events.MeterUsageDetailedPoint {
	buckets := bucketRecords(records, ws, anchor)
	points := make([]events.MeterUsageDetailedPoint, 0, len(buckets))
	for _, b := range buckets {
		eventCount := uint64(distinctIDCount(b.records))          // #nosec G115 -- test store, bounded
		countUnique := uint64(distinctUniqueHashCount(b.records)) // #nosec G115 -- test store, bounded
		points = append(points, events.MeterUsageDetailedPoint{
			WindowStart:      b.start,
			TotalUsage:       primaryAggregationValue(b.records, aggTypes, eventCount, countUnique),
			MaxUsage:         aggregateScalar(b.records, types.AggregationMax),
			LatestUsage:      aggregateScalar(b.records, types.AggregationLatest),
			CountUniqueUsage: countUnique,
			EventCount:       eventCount,
		})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].WindowStart.Before(points[j].WindowStart) })
	return points
}

// primaryAggregationValue returns the value that buildMeterUsageAggregationColumns
// would put in total_usage for these records and requested aggregation types.
// Priority matches the repo function: SUM → COUNT → COUNT_UNIQUE → MAX → AVG → LATEST.
func primaryAggregationValue(records []*events.MeterUsage, aggTypes []types.AggregationType, eventCount, countUnique uint64) decimal.Decimal {
	aggSet := make(map[types.AggregationType]bool, len(aggTypes))
	for _, t := range aggTypes {
		aggSet[t] = true
	}
	switch {
	case aggSet[types.AggregationSum]:
		return aggregateScalar(records, types.AggregationSum)
	case aggSet[types.AggregationCount]:
		return decimal.NewFromInt(int64(eventCount)) // #nosec G115 -- test store, bounded
	case aggSet[types.AggregationCountUnique]:
		return decimal.NewFromInt(int64(countUnique)) // #nosec G115 -- test store, bounded
	case aggSet[types.AggregationMax]:
		return aggregateScalar(records, types.AggregationMax)
	case aggSet[types.AggregationAvg]:
		return aggregateScalar(records, types.AggregationAvg)
	case aggSet[types.AggregationLatest]:
		return aggregateScalar(records, types.AggregationLatest)
	default:
		return decimal.Zero
	}
}

func propertiesString(p map[string]string) string {
	if len(p) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+p[k])
	}
	return strings.Join(parts, "|")
}

// GetMeterUsageForExport mirrors the ClickHouse keyset page: newest first by
// (timestamp, id, external_customer_id, meter_id), rows strictly after `after`.
func (s *InMemoryMeterUsageStore) GetMeterUsageForExport(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string, batchSize int, after *events.MeterUsageExportCursor) ([]*events.MeterUsage, error) {
	filtered := s.meterUsageForExportWindow(ctx, startTime, endTime, externalCustomerIDs)

	sort.Slice(filtered, func(i, j int) bool {
		return exportKeyAfter(exportCursorOf(filtered[i]), exportCursorOf(filtered[j]))
	})

	page := make([]*events.MeterUsage, 0, batchSize)
	for _, rec := range filtered {
		if after != nil && !exportKeyAfter(*after, exportCursorOf(rec)) {
			continue
		}
		page = append(page, rec)
		if len(page) == batchSize {
			break
		}
	}
	return page, nil
}

func exportCursorOf(rec *events.MeterUsage) events.MeterUsageExportCursor {
	return events.MeterUsageExportCursor{Timestamp: rec.Timestamp, ID: rec.ID, ExternalCustomerID: rec.ExternalCustomerID, MeterID: rec.MeterID}
}

// exportKeyAfter reports whether a sorts after b by the export key.
func exportKeyAfter(a, b events.MeterUsageExportCursor) bool {
	if !a.Timestamp.Equal(b.Timestamp) {
		return a.Timestamp.After(b.Timestamp)
	}
	if a.ID != b.ID {
		return a.ID > b.ID
	}
	if a.ExternalCustomerID != b.ExternalCustomerID {
		return a.ExternalCustomerID > b.ExternalCustomerID
	}
	return a.MeterID > b.MeterID
}

// CountMeterUsageForExport returns how many meter_usage rows fall in [startTime, endTime).
func (s *InMemoryMeterUsageStore) CountMeterUsageForExport(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string) (int, error) {
	return len(s.meterUsageForExportWindow(ctx, startTime, endTime, externalCustomerIDs)), nil
}

func (s *InMemoryMeterUsageStore) meterUsageForExportWindow(ctx context.Context, startTime, endTime time.Time, externalCustomerIDs []string) []*events.MeterUsage {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	customers := make(map[string]struct{}, len(externalCustomerIDs))
	for _, id := range externalCustomerIDs {
		customers[id] = struct{}{}
	}

	var filtered []*events.MeterUsage
	for _, rec := range s.records {
		if rec.TenantID != tenantID || rec.EnvironmentID != environmentID {
			continue
		}
		if rec.Timestamp.Before(startTime) || !rec.Timestamp.Before(endTime) {
			continue
		}
		if _, ok := customers[rec.ExternalCustomerID]; len(customers) > 0 && !ok {
			continue
		}
		filtered = append(filtered, rec)
	}
	return filtered
}

// GetEventsByEventIDAndExternalCustomerID mirrors ClickHouse: the latest row per meter within window,
// ordered by meter id.
func (s *InMemoryMeterUsageStore) GetEventsByEventIDAndExternalCustomerID(_ context.Context, tenantID, environmentID, externalCustomerID, eventID string, window events.TimeRange) ([]*events.MeterUsage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	latestByMeterID := make(map[string]*events.MeterUsage)
	for _, r := range s.records {
		if r.TenantID != tenantID || r.EnvironmentID != environmentID || r.ExternalCustomerID != externalCustomerID || r.ID != eventID {
			continue
		}
		if r.Timestamp.Before(window.Start) || !r.Timestamp.Before(window.End) {
			continue
		}
		if latest, ok := latestByMeterID[r.MeterID]; ok && !r.IngestedAt.After(latest.IngestedAt) {
			continue
		}
		latestByMeterID[r.MeterID] = &events.MeterUsage{
			Event: events.Event{
				ID:                 eventID,
				ExternalCustomerID: r.ExternalCustomerID,
				IngestedAt:         r.IngestedAt,
				Properties:         r.Properties,
				Timestamp:          r.Timestamp,
			},
			MeterID:  r.MeterID,
			QtyTotal: r.QtyTotal,
		}
	}

	out := lo.Values(latestByMeterID)
	sort.Slice(out, func(i, j int) bool { return out[i].MeterID < out[j].MeterID })
	return out, nil
}

// GetUsageActivitySince mirrors the ClickHouse activity query: distinct
// customers with usage ingested after the given time.
func (s *InMemoryMeterUsageStore) GetUsageActivitySince(_ context.Context, params *events.UsageActivityParams) (*events.UsageActivity, error) {
	if params == nil {
		return nil, ierr.NewError("params are required").Mark(ierr.ErrValidation)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := map[string]struct{}{}
	activity := &events.UsageActivity{}
	for _, r := range s.records {
		if r.TenantID != params.TenantID || r.EnvironmentID != params.EnvironmentID {
			continue
		}
		if r.IngestedAt.Before(params.IngestedAfter) {
			continue
		}
		if !params.TimestampAfter.IsZero() && r.Timestamp.Before(params.TimestampAfter) {
			continue
		}
		if !params.TimestampBefore.IsZero() && !r.Timestamp.Before(params.TimestampBefore) {
			continue
		}
		// external_customer_id, mirroring the ClickHouse column. MeterUsage
		// embeds an Event with a CustomerID field that the table does not have,
		// so keying on it here would pass in tests and fail in production.
		if r.ExternalCustomerID == "" {
			activity.Unattributed = true
			continue
		}
		if _, ok := seen[r.ExternalCustomerID]; ok {
			continue
		}
		seen[r.ExternalCustomerID] = struct{}{}
		activity.ExternalCustomerIDs = append(activity.ExternalCustomerIDs, r.ExternalCustomerID)
	}
	sort.Strings(activity.ExternalCustomerIDs)
	return activity, nil
}

// GetDailyUsageByMeter mirrors BuildDailyUsageQuery: per-day SUM(qty_total)
// over [StartTime, EndTime) for every meter in MeterIDs, keyed by meter id.
// Day bucketing honors params.Timezone (an IANA name), falling back to UTC
// when empty or unresolvable, mirroring the ClickHouse path's
// normalizeCHTimezone default.
func (s *InMemoryMeterUsageStore) GetDailyUsageByMeter(_ context.Context, params *events.DailyUsageParams) (map[string][]events.DailyUsagePoint, error) {
	if params == nil {
		return nil, ierr.NewError("params are required").Mark(ierr.ErrValidation)
	}
	if len(params.MeterIDs) == 0 {
		return map[string][]events.DailyUsagePoint{}, nil
	}

	loc := time.UTC
	if params.Timezone != "" {
		if l, err := time.LoadLocation(params.Timezone); err == nil {
			loc = l
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	type meterDay struct {
		meterID string
		day     time.Time
	}
	dayTotals := make(map[meterDay]decimal.Decimal)
	for _, r := range s.records {
		if r.TenantID != params.TenantID || r.EnvironmentID != params.EnvironmentID {
			continue
		}
		if !lo.Contains(params.MeterIDs, r.MeterID) {
			continue
		}
		if len(params.ExternalCustomerIDs) > 0 && !lo.Contains(params.ExternalCustomerIDs, r.ExternalCustomerID) {
			continue
		}
		if !params.StartTime.IsZero() && r.Timestamp.Before(params.StartTime) {
			continue
		}
		if !params.EndTime.IsZero() && !r.Timestamp.Before(params.EndTime) {
			continue
		}
		local := r.Timestamp.In(loc)
		day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
		key := meterDay{meterID: r.MeterID, day: day}
		dayTotals[key] = dayTotals[key].Add(r.QtyTotal)
	}

	keys := make([]meterDay, 0, len(dayTotals))
	for k := range dayTotals {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].meterID != keys[j].meterID {
			return keys[i].meterID < keys[j].meterID
		}
		return keys[i].day.Before(keys[j].day)
	})

	byMeter := make(map[string][]events.DailyUsagePoint, len(params.MeterIDs))
	for _, k := range keys {
		byMeter[k.meterID] = append(byMeter[k.meterID], events.DailyUsagePoint{Day: k.day, Qty: dayTotals[k]})
	}
	return byMeter, nil
}

// GetPropertyKeys counts property keys over all matching records; test data is too small to need sampling.
func (s *InMemoryMeterUsageStore) GetPropertyKeys(_ context.Context, params *events.PropertyLookupParams) ([]string, error) {
	if params == nil {
		return nil, ierr.NewError("params are required").Mark(ierr.ErrValidation)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[string]uint64)
	for _, r := range s.records {
		if !matchPropertyLookup(r, params) {
			continue
		}
		for key := range r.Properties {
			counts[key]++
		}
	}
	return sortedByCount(counts), nil
}

// GetPropertyValues mirrors the ClickHouse query: string values only, as JSONExtractString returns "" otherwise.
func (s *InMemoryMeterUsageStore) GetPropertyValues(_ context.Context, params *events.PropertyLookupParams) ([]string, error) {
	if params == nil {
		return nil, ierr.NewError("params are required").Mark(ierr.ErrValidation)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[string]uint64)
	for _, r := range s.records {
		if !matchPropertyLookup(r, params) {
			continue
		}
		if value, _ := r.Properties[params.Key].(string); value != "" && strings.HasPrefix(value, params.Prefix) {
			counts[value]++
		}
	}

	values := sortedByCount(counts)
	if len(values) > params.Limit {
		values = values[:params.Limit]
	}
	return values, nil
}

// GetSampleEvents returns the first events by id, where ClickHouse picks them by its hash.
func (s *InMemoryMeterUsageStore) GetSampleEvents(_ context.Context, params *events.MeterUsageQueryParams, limit int) ([]*events.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	eventsByID := make(map[string]*events.Event)
	for _, r := range s.records {
		if r.TenantID != params.TenantID || r.EnvironmentID != params.EnvironmentID || !lo.Contains(params.MeterIDs, r.MeterID) ||
			r.Timestamp.Before(params.StartTime) || !r.Timestamp.Before(params.EndTime) {
			continue
		}
		event := r.Event
		eventsByID[r.ID] = &event
	}

	samples := lo.Values(eventsByID)
	sort.Slice(samples, func(i, j int) bool { return samples[i].ID < samples[j].ID })
	if len(samples) > limit {
		samples = samples[:limit]
	}
	return samples, nil
}

func matchPropertyLookup(r *events.MeterUsage, params *events.PropertyLookupParams) bool {
	return r.TenantID == params.TenantID && r.EnvironmentID == params.EnvironmentID &&
		(params.ExternalCustomerID == "" || r.ExternalCustomerID == params.ExternalCustomerID) && lo.Contains(params.MeterIDs, r.MeterID) &&
		!r.Timestamp.Before(params.StartTime) && r.Timestamp.Before(params.EndTime)
}

// sortedByCount returns the map's keys by count, highest first, ties by name.
func sortedByCount(counts map[string]uint64) []string {
	keys := lo.Keys(counts)
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

// Ensure interface compliance
var _ events.MeterUsageRepository = (*InMemoryMeterUsageStore)(nil)
