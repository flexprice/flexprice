package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// CheckpointedUsageRequest names one customer's running aggregate of a meter: every
// change before Until, aggregated by AggregationType.
type CheckpointedUsageRequest struct {
	CustomerID          string
	ExternalCustomerIDs []string
	MeterID             string
	AggregationType     types.AggregationType
	Until               time.Time
	// IgnoreCheckpoints sums from the first event instead of starting at a saved checkpoint.
	IgnoreCheckpoints bool
}

func (s *meterUsageService) GetCheckpointedUsage(ctx context.Context, req CheckpointedUsageRequest) (decimal.Decimal, error) {
	return s.checkpointedUsage(ctx, req)
}

func (s *meterUsageService) SaveUsageCheckpoint(
	ctx context.Context,
	req CheckpointedUsageRequest,
	invoiceID *string,
) (*meterusagecheckpoint.MeterUsageCheckpoint, error) {
	total, err := s.checkpointedUsage(ctx, req)
	if err != nil {
		return nil, err
	}

	return s.MeterUsageCheckpointRepo.Upsert(ctx, &meterusagecheckpoint.MeterUsageCheckpoint{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER_USAGE_CHECKPOINT),
		CustomerID:      req.CustomerID,
		MeterID:         req.MeterID,
		AggregationType: req.AggregationType,
		Total:           total,
		AggregatedUntil: req.Until,
		InvoiceID:       invoiceID,
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	})
}

// checkpointedUsage adds the usage in [checkpoint.aggregated_until, req.Until) to the
// latest checkpoint strictly before req.Until, so saving the same instant again rebuilds
// it from the one before. With no checkpoint, the usage is summed from the start.
func (s *meterUsageService) checkpointedUsage(ctx context.Context, req CheckpointedUsageRequest) (decimal.Decimal, error) {
	if req.CustomerID == "" || req.MeterID == "" || req.Until.IsZero() || len(req.ExternalCustomerIDs) == 0 {
		return decimal.Zero, ierr.NewError("customer, meter, external customer IDs and cutoff are required").Mark(ierr.ErrValidation)
	}
	if types.GetTenantID(ctx) == "" {
		return decimal.Zero, ierr.NewError("tenant is required for checkpointed usage").Mark(ierr.ErrValidation)
	}
	if req.AggregationType != types.AggregationSum {
		return decimal.Zero, ierr.NewError("aggregation type does not support checkpoints").
			WithHint("Only SUM meters can be checkpointed.").
			WithReportableDetails(map[string]interface{}{
				"meter_id":         req.MeterID,
				"aggregation_type": req.AggregationType,
			}).
			Mark(ierr.ErrValidation)
	}
	if s.MeterUsageCheckpointRepo == nil {
		return decimal.Zero, ierr.NewError("meter usage checkpoint repository is not configured").Mark(ierr.ErrSystem)
	}

	total, from := decimal.Zero, time.Time{}
	if !req.IgnoreCheckpoints {
		checkpoint, err := s.MeterUsageCheckpointRepo.GetLatestBefore(ctx, meterusagecheckpoint.GetLatestBeforeParams{
			CustomerID:      req.CustomerID,
			MeterID:         req.MeterID,
			AggregationType: req.AggregationType,
			Before:          req.Until,
		})
		if err != nil {
			return decimal.Zero, err
		}
		if checkpoint != nil {
			total, from = checkpoint.Total, checkpoint.AggregatedUntil
		}
	}

	changes, err := s.GetUsageTotal(ctx, &dto.UsageTotalRequest{
		TenantID:            types.GetTenantID(ctx),
		EnvironmentID:       types.GetEnvironmentID(ctx),
		ExternalCustomerIDs: req.ExternalCustomerIDs,
		MeterID:             req.MeterID,
		AggregationType:     req.AggregationType,
		StartTime:           from,
		EndTime:             req.Until,
	})
	if err != nil {
		return decimal.Zero, err
	}
	return total.Add(changes), nil
}

// keepsRunningAggregate reports whether a meter retains usage across billing periods.
func keepsRunningAggregate(m *meter.Meter) bool {
	return m != nil && m.Aggregation.Type == types.AggregationSum && m.ResetUsage == types.ResetUsageNever
}

// usesCheckpoints reports whether a subscription's running totals are checkpointed. A parent's
// total spans its current children, so one row keyed by the parent cannot hold it.
func usesCheckpoints(sub *subscription.Subscription) bool {
	return sub != nil && sub.SubscriptionType != types.SubscriptionTypeParent
}

func (s *meterUsageService) SaveUsageCheckpointsForSubscription(
	ctx context.Context,
	sub *subscription.Subscription,
	until time.Time,
	invoiceID *string,
) error {
	if !usesCheckpoints(sub) || s.MeterRepo == nil {
		return nil
	}

	meterIDs := make([]string, 0, len(sub.LineItems))
	for _, item := range sub.LineItems {
		if item != nil && item.PriceType == types.PRICE_TYPE_USAGE && item.MeterID != "" && item.StartDate.Before(until) {
			meterIDs = append(meterIDs, item.MeterID)
		}
	}
	if len(meterIDs) == 0 {
		return nil
	}

	meters, err := s.MeterRepo.ListByIDs(ctx, lo.Uniq(meterIDs))
	if err != nil {
		return err
	}
	meters = lo.Filter(meters, func(m *meter.Meter, _ int) bool {
		return keepsRunningAggregate(m)
	})
	if len(meters) == 0 {
		return nil
	}

	externalCustomerIDs, err := s.resolveExternalCustomerIDs(ctx, sub, true)
	if err != nil {
		return err
	}
	for _, m := range meters {
		req := CheckpointedUsageRequest{
			CustomerID:          sub.CustomerID,
			ExternalCustomerIDs: externalCustomerIDs,
			MeterID:             m.ID,
			AggregationType:     m.Aggregation.Type,
			Until:               until,
		}
		if _, err := s.SaveUsageCheckpoint(ctx, req, invoiceID); err != nil {
			return err
		}
	}
	return nil
}

// UsageCheckpointService adds finalized ClickHouse usage to per-period meter totals for customers
// whose usage is in the Redis hourly totals.
type UsageCheckpointService interface {
	// ActiveEnvironments returns every environment of the tenants with usage rollup on.
	ActiveEnvironments(ctx context.Context) ([]UsageCheckpointEnvironment, error)

	// UpdateCustomerCheckpoints brings the period totals of the customers active in the hour before
	// cutoff, in the tenant and environment in ctx, up to cutoff.
	UpdateCustomerCheckpoints(ctx context.Context, cutoff time.Time) (*UsageCheckpointResult, error)

	// RecomputeCustomerSegments rereads from ClickHouse the checkpointed segments of every meter whose line items
	// start or end inside the checkpointed part of a customer's current period, or that has no rows there yet,
	// after a line item change behind the watermark. Other meters are left as they are.
	RecomputeCustomerSegments(ctx context.Context, customerIDs []string) error
}

// UsageCheckpointEnvironment names one tenant environment to checkpoint.
type UsageCheckpointEnvironment struct {
	TenantID      string
	EnvironmentID string
}

// UsageCheckpointResult counts the customers read and what happened to each.
type UsageCheckpointResult struct {
	Customers int
	Outcomes  map[string]int
}

func (r *UsageCheckpointResult) record(ctx context.Context, outcome usageCheckpointOutcome, count int) {
	if count == 0 {
		return
	}
	r.Outcomes[string(outcome)] += count
	metrics.RecordCounter(ctx, metrics.UsageCheckpointCustomers, int64(count), metrics.L(metrics.KeyOutcome, string(outcome)))
}

type usageCheckpointOutcome string

const (
	usageCheckpointUpdated        usageCheckpointOutcome = "updated"
	usageCheckpointCurrent        usageCheckpointOutcome = "current"
	usageCheckpointConflict       usageCheckpointOutcome = "conflict"
	usageCheckpointNoSubscription usageCheckpointOutcome = "no_subscription"
)

// checkpointBatchSize caps the customers in one Postgres or ClickHouse IN list. At 500, even
// 255-character IDs keep a ClickHouse query well under its 256 KiB max_query_size.
const checkpointBatchSize = 500

type usageCheckpointService struct {
	ServiceParams
}

// NewUsageCheckpointService returns the service behind the hourly usage checkpoint job.
func NewUsageCheckpointService(params ServiceParams) UsageCheckpointService {
	return &usageCheckpointService{ServiceParams: params}
}

// usageWindow is the [start, end) range of usage a run reads. Times are UTC so equal windows are
// equal map keys.
type usageWindow struct {
	start, end time.Time
}

// customerWindow is one customer's usage in one window.
type customerWindow struct {
	externalCustomerID string
	window             usageWindow
}

func (s *usageCheckpointService) ActiveEnvironments(ctx context.Context) ([]UsageCheckpointEnvironment, error) {
	usageRollup := s.Config.UsageRollup
	if !usageRollup.Enabled {
		return nil, nil
	}
	var environments []UsageCheckpointEnvironment
	for _, tenantID := range usageRollup.Tenants() {
		tenantCtx := context.WithValue(ctx, types.CtxTenantID, tenantID)
		filter := types.GetDefaultFilter()
		for {
			page, err := s.EnvironmentRepo.List(tenantCtx, filter)
			if err != nil {
				return nil, err
			}
			for _, e := range page {
				environments = append(environments, UsageCheckpointEnvironment{TenantID: tenantID, EnvironmentID: e.ID})
			}
			if len(page) < filter.Limit {
				break
			}
			filter.Offset += filter.Limit
		}
	}
	return environments, nil
}

func (s *usageCheckpointService) UpdateCustomerCheckpoints(ctx context.Context, cutoff time.Time) (*UsageCheckpointResult, error) {
	// Only the hour this run finalizes: a customer missed by a failed run is caught up the next time
	// they are active, from their watermark.
	activity, err := s.MeterUsageRepo.GetUsageActivitySince(ctx, &events.UsageActivityParams{
		TenantID:        types.GetTenantID(ctx),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		TimestampAfter:  cutoff.Add(-time.Hour),
		TimestampBefore: cutoff,
	})
	if err != nil {
		return nil, err
	}
	metersByAggregation, err := s.checkpointMeters(ctx)
	if err != nil {
		return nil, err
	}

	result := &UsageCheckpointResult{Customers: len(activity.ExternalCustomerIDs), Outcomes: make(map[string]int)}
	for _, batch := range lo.Chunk(activity.ExternalCustomerIDs, checkpointBatchSize) {
		if err := s.updateCustomerCheckpoints(ctx, batch, cutoff, metersByAggregation, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// checkpointMeters groups the environment's meter IDs by aggregation, leaving out meters a period total does
// not hold: unsupported aggregations and never-reset SUM meters, which keep running totals instead.
func (s *usageCheckpointService) checkpointMeters(ctx context.Context) (map[types.AggregationType][]string, error) {
	meters, err := s.MeterRepo.List(ctx, types.NewNoLimitMeterFilter())
	if err != nil {
		return nil, err
	}
	metersByAggregation := make(map[types.AggregationType][]string)
	for _, m := range meters {
		if usagerollup.SupportsAggregation(m.Aggregation.Type) && !keepsRunningAggregate(m) {
			metersByAggregation[m.Aggregation.Type] = append(metersByAggregation[m.Aggregation.Type], m.ID)
		}
	}
	return metersByAggregation, nil
}

// updateCustomerCheckpoints brings up to checkpointBatchSize customers up to cutoff: three Postgres reads,
// one ClickHouse read per distinct window and aggregation, and one Postgres transaction.
func (s *usageCheckpointService) updateCustomerCheckpoints(
	ctx context.Context,
	externalCustomerIDs []string,
	cutoff time.Time,
	metersByAggregation map[types.AggregationType][]string,
	result *UsageCheckpointResult,
) error {
	customerFilter := types.NewNoLimitCustomerFilter()
	customerFilter.ExternalIDs = externalCustomerIDs
	customers, err := s.CustomerRepo.List(ctx, customerFilter)
	if err != nil || len(customers) == 0 {
		return err
	}
	customerIDs := lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })

	subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerIDs:        customerIDs,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
	})
	if err != nil {
		return err
	}
	subsByCustomer := lo.GroupBy(subs, func(sub *subscription.Subscription) string { return sub.CustomerID })
	lineItemsBySub, err := s.usageLineItems(ctx, subs)
	if err != nil {
		return err
	}

	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, customerIDs)
	if err != nil {
		return err
	}
	watermarkByCustomer := lo.SliceToMap(watermarks, func(w *meterusagecheckpoint.MeterUsageCheckpointWatermark) (string, time.Time) {
		return w.CustomerID, w.AggregatedUntil.UTC()
	})

	updates := make(map[string]*meterusagecheckpoint.CustomerCheckpointUpdate)
	// customersByWindow is who to read from ClickHouse per window, cut at segment boundaries; periodStarts is which
	// billing periods each customer's window usage is added to; segments is each customer's segments, by external ID.
	customersByWindow := make(map[usageWindow][]string)
	periodStarts := make(map[customerWindow][]time.Time)
	segments := make(map[string]periodSegments, len(customers))
	for _, cust := range customers {
		customerSubs := subsByCustomer[cust.ID]
		if len(customerSubs) == 0 {
			result.record(ctx, usageCheckpointNoSubscription, 1)
			continue
		}
		watermark := watermarkByCustomer[cust.ID]
		// Stop at the earliest period end, so usage after it waits for the next period instead of being skipped.
		to := cutoff.UTC()
		for _, sub := range customerSubs {
			to = types.EarliestOf(to, sub.CurrentPeriodEnd.UTC())
		}
		customerSegments := newPeriodSegments(customerSubs, lineItemsBySub)
		segments[cust.ExternalID] = customerSegments
		windowed := false
		for start := range customerSegments {
			window := usageWindow{start: types.LatestOf(watermark, start), end: to}
			if !window.end.After(window.start) {
				continue
			}
			for _, piece := range splitWindow(window, customerSegments.boundaries(start)) {
				key := customerWindow{externalCustomerID: cust.ExternalID, window: piece}
				if len(periodStarts[key]) == 0 {
					customersByWindow[piece] = append(customersByWindow[piece], cust.ExternalID)
				}
				periodStarts[key] = append(periodStarts[key], start)
			}
			windowed = true
		}
		if !windowed {
			result.record(ctx, usageCheckpointCurrent, 1)
			continue
		}
		updates[cust.ExternalID] = &meterusagecheckpoint.CustomerCheckpointUpdate{CustomerID: cust.ID, From: watermark, To: to}
	}
	if len(updates) == 0 {
		return nil
	}

	if err := s.addWindowUsage(ctx, customersByWindow, periodStarts, segments, metersByAggregation, updates); err != nil {
		return err
	}
	applied, err := s.MeterUsageCheckpointRepo.UpdateCustomerCheckpoints(ctx, lo.Values(updates))
	if err != nil {
		return err
	}
	// Reads cache each period's totals and watermark; drop them so the next read picks up the new ones.
	if s.RedisCache != nil {
		for _, cust := range customers {
			if _, ok := updates[cust.ExternalID]; !ok {
				continue
			}
			for _, sub := range subsByCustomer[cust.ID] {
				s.RedisCache.ForceCacheDelete(ctx, usageSnapshotKey(ctx, cust.ID, sub.CurrentPeriodStart.UTC()))
			}
		}
	}
	result.record(ctx, usageCheckpointUpdated, applied)
	result.record(ctx, usageCheckpointConflict, len(updates)-applied)
	return nil
}

// addWindowUsage reads each window's usage from ClickHouse, once per aggregation for all customers sharing
// the window, and adds it to their updates under the segment of every billing period it belongs to.
func (s *usageCheckpointService) addWindowUsage(
	ctx context.Context,
	customersByWindow map[usageWindow][]string,
	periodStarts map[customerWindow][]time.Time,
	segments map[string]periodSegments,
	metersByAggregation map[types.AggregationType][]string,
	updates map[string]*meterusagecheckpoint.CustomerCheckpointUpdate,
) error {
	// Two windows of one segment add to one row, so they are merged first: one write may touch a row once.
	type totalKey struct {
		externalCustomerID, meterID string
		periodStart, segmentStart   time.Time
	}
	merged := make(map[totalKey]*meterusagecheckpoint.PeriodTotal)
	for window, externalCustomerIDs := range customersByWindow {
		for aggregation, meterIDs := range metersByAggregation {
			totals, err := s.MeterUsageRepo.GetUsageByCustomerAndMeter(ctx, &events.MeterUsageQueryParams{
				TenantID:            types.GetTenantID(ctx),
				EnvironmentID:       types.GetEnvironmentID(ctx),
				ExternalCustomerIDs: externalCustomerIDs,
				MeterIDs:            meterIDs,
				AggregationType:     aggregation,
				StartTime:           window.start,
				EndTime:             window.end,
				// Stored totals, so FINAL merges duplicate rows.
				UseFinal: true,
			})
			if err != nil {
				return err
			}
			for _, t := range totals {
				for _, start := range periodStarts[customerWindow{externalCustomerID: t.ExternalCustomerID, window: window}] {
					key := totalKey{
						externalCustomerID: t.ExternalCustomerID, meterID: t.MeterID, periodStart: start,
						segmentStart: segments[t.ExternalCustomerID].segmentStart(start, t.MeterID, window.start),
					}
					if total, ok := merged[key]; ok {
						total.Quantity = mergeQuantity(aggregation, total.Quantity, true, t.Quantity)
						continue
					}
					merged[key] = &meterusagecheckpoint.PeriodTotal{
						PeriodStart: start, SegmentStart: key.segmentStart, MeterID: t.MeterID,
						AggregationType: aggregation, Quantity: t.Quantity,
					}
				}
			}
		}
	}
	for key, total := range merged {
		update := updates[key.externalCustomerID]
		update.Totals = append(update.Totals, *total)
	}
	return nil
}

// usageLineItems returns the subscriptions' line items live in their current periods, by subscription.
func (s *usageCheckpointService) usageLineItems(ctx context.Context, subs []*subscription.Subscription) (map[string][]*subscription.SubscriptionLineItem, error) {
	if len(subs) == 0 {
		return nil, nil
	}
	earliest := subs[0].CurrentPeriodStart
	for _, sub := range subs {
		earliest = types.EarliestOf(earliest, sub.CurrentPeriodStart)
	}
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = lo.Map(subs, func(sub *subscription.Subscription, _ int) string { return sub.ID })
	filter.ActiveFilter = true
	filter.CurrentPeriodStart = lo.ToPtr(earliest)
	lineItems, err := s.SubscriptionLineItemRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return lo.GroupBy(lineItems, func(li *subscription.SubscriptionLineItem) string { return li.SubscriptionID }), nil
}

// recomputeAttempts bounds the retries of customers whose watermark the hourly job moved during a recompute.
const recomputeAttempts = 3

func (s *usageCheckpointService) RecomputeCustomerSegments(ctx context.Context, customerIDs []string) error {
	metersByAggregation, err := s.checkpointMeters(ctx)
	if err != nil {
		return err
	}
	aggregationByMeter := make(map[string]types.AggregationType)
	for aggregation, meterIDs := range metersByAggregation {
		for _, meterID := range meterIDs {
			aggregationByMeter[meterID] = aggregation
		}
	}
	for _, batch := range lo.Chunk(lo.Uniq(customerIDs), checkpointBatchSize) {
		pending := batch
		for attempt := 0; attempt < recomputeAttempts && len(pending) > 0; attempt++ {
			if pending, err = s.recomputeSegments(ctx, pending, aggregationByMeter); err != nil {
				return err
			}
		}
		if len(pending) > 0 {
			return ierr.NewErrorf("usage segments of %d customers changed during every recompute", len(pending)).
				WithHint("The hourly checkpoint job kept advancing them; retry the recompute.").
				Mark(ierr.ErrSystem)
		}
	}
	return nil
}

// recomputeSegments recomputes one batch and returns the customers skipped because their watermark moved.
func (s *usageCheckpointService) recomputeSegments(
	ctx context.Context,
	customerIDs []string,
	aggregationByMeter map[string]types.AggregationType,
) ([]string, error) {
	customerFilter := types.NewNoLimitCustomerFilter()
	customerFilter.CustomerIDs = customerIDs
	customers, err := s.CustomerRepo.List(ctx, customerFilter)
	if err != nil || len(customers) == 0 {
		return nil, err
	}
	subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerIDs:        customerIDs,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
	})
	if err != nil {
		return nil, err
	}
	subsByCustomer := lo.GroupBy(subs, func(sub *subscription.Subscription) string { return sub.CustomerID })
	lineItemsBySub, err := s.usageLineItems(ctx, subs)
	if err != nil {
		return nil, err
	}
	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, customerIDs)
	if err != nil {
		return nil, err
	}
	watermarkByCustomer := lo.SliceToMap(watermarks, func(w *meterusagecheckpoint.MeterUsageCheckpointWatermark) (string, time.Time) {
		return w.CustomerID, w.AggregatedUntil.UTC()
	})

	// One ClickHouse read per segment window and aggregation, shared by every customer and meter that has it.
	type segmentRead struct {
		window      usageWindow
		aggregation types.AggregationType
	}
	type segmentTarget struct {
		externalCustomerID, meterID string
		window                      usageWindow
	}
	reads := make(map[segmentRead][]segmentTarget)
	targets := make(map[segmentTarget][]*meterusagecheckpoint.MeterSegmentsReplacement)
	var replacements []*meterusagecheckpoint.MeterSegmentsReplacement
	for _, cust := range customers {
		watermark, ok := watermarkByCustomer[cust.ID]
		if !ok {
			continue
		}
		for periodStart, byMeter := range newPeriodSegments(subsByCustomer[cust.ID], lineItemsBySub) {
			if !watermark.After(periodStart) {
				continue
			}
			// A meter with no rows in a period the watermark is already past (a subscription created backdated, or
			// a meter with no usage yet) has never been read from the period start, so it is read in full.
			rows, err := s.MeterUsageCheckpointRepo.ListPeriodTotals(ctx, cust.ID, periodStart)
			if err != nil {
				return nil, err
			}
			stored := lo.SliceToMap(rows, func(row *meterusagecheckpoint.MeterUsageCheckpoint) (string, bool) { return row.MeterID, true })
			for meterID, starts := range byMeter {
				aggregation, checkpointed := aggregationByMeter[meterID]
				changed := lo.SomeBy(starts, func(b time.Time) bool { return b.After(periodStart) && b.Before(watermark) })
				if !checkpointed || (!changed && stored[meterID]) {
					continue
				}
				replacement := &meterusagecheckpoint.MeterSegmentsReplacement{
					CustomerID: cust.ID, Watermark: watermark, PeriodStart: periodStart,
					MeterID: meterID, AggregationType: aggregation,
				}
				replacements = append(replacements, replacement)
				for _, piece := range splitWindow(usageWindow{start: periodStart, end: watermark}, starts) {
					target := segmentTarget{externalCustomerID: cust.ExternalID, meterID: meterID, window: piece}
					read := segmentRead{window: piece, aggregation: aggregation}
					reads[read] = append(reads[read], target)
					targets[target] = append(targets[target], replacement)
				}
			}
		}
	}
	if len(replacements) == 0 {
		return nil, nil
	}

	for read, readTargets := range reads {
		totals, err := s.MeterUsageRepo.GetUsageByCustomerAndMeter(ctx, &events.MeterUsageQueryParams{
			TenantID:            types.GetTenantID(ctx),
			EnvironmentID:       types.GetEnvironmentID(ctx),
			ExternalCustomerIDs: lo.Uniq(lo.Map(readTargets, func(t segmentTarget, _ int) string { return t.externalCustomerID })),
			MeterIDs:            lo.Uniq(lo.Map(readTargets, func(t segmentTarget, _ int) string { return t.meterID })),
			AggregationType:     read.aggregation,
			StartTime:           read.window.start,
			EndTime:             read.window.end,
			UseFinal:            true,
		})
		if err != nil {
			return nil, err
		}
		for _, t := range totals {
			target := segmentTarget{externalCustomerID: t.ExternalCustomerID, meterID: t.MeterID, window: read.window}
			for _, replacement := range targets[target] {
				replacement.Segments = append(replacement.Segments, meterusagecheckpoint.SegmentTotal{
					SegmentStart: read.window.start, Quantity: t.Quantity,
				})
			}
		}
	}

	skipped, err := s.MeterUsageCheckpointRepo.ReplaceMeterSegments(ctx, replacements)
	if err != nil {
		metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(replacements)), metrics.L(metrics.KeyOutcome, "error"))
		return nil, err
	}
	skippedCount := lo.CountBy(replacements, func(r *meterusagecheckpoint.MeterSegmentsReplacement) bool { return lo.Contains(skipped, r.CustomerID) })
	metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(replacements)-skippedCount), metrics.L(metrics.KeyOutcome, "replaced"))
	metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(skippedCount), metrics.L(metrics.KeyOutcome, "skipped"))
	if s.RedisCache != nil {
		for _, replacement := range replacements {
			if !lo.Contains(skipped, replacement.CustomerID) {
				s.RedisCache.ForceCacheDelete(ctx, usageSnapshotKey(ctx, replacement.CustomerID, replacement.PeriodStart))
			}
		}
	}
	return skipped, nil
}
