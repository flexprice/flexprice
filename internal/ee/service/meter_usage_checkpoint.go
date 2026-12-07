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

	// RecomputeCustomerSegments rereads the customers' checkpointed usage from ClickHouse, split at their current
	// line items, and replaces the stored totals. Call it after a line item change behind the watermark.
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

// checkpointBatch is what a checkpoint run reads from Postgres for a batch of customers.
type checkpointBatch struct {
	customers      []*customer.Customer
	subsByCustomer map[string][]*subscription.Subscription
	// segments is each customer's segments from their usage line items, by external customer ID.
	segments map[string]periodSegments
	// watermarks is how far each customer is checkpointed, by customer ID. A customer never checkpointed has none.
	watermarks map[string]time.Time
}

// loadCheckpointBatch reads the customers matching filter, their active subscriptions and line items, and their
// watermarks. It returns nil when no customer matches.
func (s *usageCheckpointService) loadCheckpointBatch(ctx context.Context, filter *types.CustomerFilter) (*checkpointBatch, error) {
	customers, err := s.CustomerRepo.List(ctx, filter)
	if err != nil || len(customers) == 0 {
		return nil, err
	}
	customerIDs := lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID })
	subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerIDs:        customerIDs,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
	})
	if err != nil {
		return nil, err
	}
	lineItemsBySub, err := s.usageLineItems(ctx, subs)
	if err != nil {
		return nil, err
	}
	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, customerIDs)
	if err != nil {
		return nil, err
	}

	batch := &checkpointBatch{
		customers:      customers,
		subsByCustomer: lo.GroupBy(subs, func(sub *subscription.Subscription) string { return sub.CustomerID }),
		segments:       make(map[string]periodSegments, len(customers)),
		watermarks: lo.SliceToMap(watermarks, func(w *meterusagecheckpoint.MeterUsageCheckpointWatermark) (string, time.Time) {
			return w.CustomerID, w.AggregatedUntil.UTC()
		}),
	}
	for _, cust := range customers {
		batch.segments[cust.ExternalID] = newPeriodSegments(batch.subsByCustomer[cust.ID], lineItemsBySub)
	}
	return batch, nil
}

// windowReads is what a run reads from ClickHouse: the customers to read per window, and the billing periods each
// customer's usage in a window belongs to.
type windowReads struct {
	customers    map[usageWindow][]string
	periodStarts map[customerWindow][]time.Time
}

func newWindowReads() *windowReads {
	return &windowReads{customers: make(map[usageWindow][]string), periodStarts: make(map[customerWindow][]time.Time)}
}

// add reads the customer's usage in window, which belongs to the period starting at periodStart, split at the
// period's segment boundaries.
func (r *windowReads) add(externalCustomerID string, segments periodSegments, periodStart time.Time, window usageWindow) {
	for _, piece := range splitWindow(window, segments.boundaries(periodStart)) {
		key := customerWindow{externalCustomerID: externalCustomerID, window: piece}
		if len(r.periodStarts[key]) == 0 {
			r.customers[piece] = append(r.customers[piece], externalCustomerID)
		}
		r.periodStarts[key] = append(r.periodStarts[key], periodStart)
	}
}

// updateCustomerCheckpoints brings up to checkpointBatchSize customers up to cutoff: four Postgres reads,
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
	batch, err := s.loadCheckpointBatch(ctx, customerFilter)
	if err != nil || batch == nil {
		return err
	}

	updates := make(map[string]*meterusagecheckpoint.CustomerCheckpointUpdate)
	reads := newWindowReads()
	for _, cust := range batch.customers {
		customerSubs := batch.subsByCustomer[cust.ID]
		if len(customerSubs) == 0 {
			result.record(ctx, usageCheckpointNoSubscription, 1)
			continue
		}
		watermark := batch.watermarks[cust.ID]
		// Stop at the earliest period end, so usage after it waits for the next period instead of being skipped.
		to := cutoff.UTC()
		for _, sub := range customerSubs {
			to = types.EarliestOf(to, sub.CurrentPeriodEnd.UTC())
		}
		segments := batch.segments[cust.ExternalID]
		windowed := false
		for periodStart := range segments {
			window := usageWindow{start: types.LatestOf(watermark, periodStart), end: to}
			if !window.end.After(window.start) {
				continue
			}
			reads.add(cust.ExternalID, segments, periodStart, window)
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

	if err := s.addWindowUsage(ctx, reads, batch.segments, metersByAggregation, updates); err != nil {
		return err
	}
	applied, err := s.MeterUsageCheckpointRepo.UpdateCustomerCheckpoints(ctx, lo.Values(updates))
	if err != nil {
		return err
	}
	// Reads cache each period's totals and watermark; drop them so the next read picks up the new ones.
	for _, cust := range batch.customers {
		if _, ok := updates[cust.ExternalID]; ok {
			s.dropSnapshots(ctx, cust.ID, lo.Keys(batch.segments[cust.ExternalID]))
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
	reads *windowReads,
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
	for window, externalCustomerIDs := range reads.customers {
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
				for _, start := range reads.periodStarts[customerWindow{externalCustomerID: t.ExternalCustomerID, window: window}] {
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

// dropSnapshots drops the wallet read's cached totals of the customer's periods.
func (s *usageCheckpointService) dropSnapshots(ctx context.Context, customerID string, periodStarts []time.Time) {
	if s.RedisCache == nil {
		return
	}
	for _, periodStart := range periodStarts {
		s.RedisCache.ForceCacheDelete(ctx, usageSnapshotKey(ctx, customerID, periodStart))
	}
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

// recomputeAttempts bounds the retries of a batch in which the hourly job moved a watermark during the recompute.
const recomputeAttempts = 3

func (s *usageCheckpointService) RecomputeCustomerSegments(ctx context.Context, customerIDs []string) error {
	metersByAggregation, err := s.checkpointMeters(ctx)
	if err != nil {
		return err
	}
	for _, batch := range lo.Chunk(lo.Uniq(customerIDs), checkpointBatchSize) {
		skipped := 0
		for attempt := 0; attempt < recomputeAttempts; attempt++ {
			if skipped, err = s.recomputeSegments(ctx, batch, metersByAggregation); err != nil || skipped == 0 {
				break
			}
		}
		if err != nil {
			return err
		}
		if skipped > 0 {
			return ierr.NewErrorf("usage segments of %d customers changed during every recompute", skipped).
				WithHint("The hourly checkpoint job kept advancing them; retry the recompute.").
				Mark(ierr.ErrSystem)
		}
	}
	return nil
}

// recomputeSegments rereads each customer's checkpointed periods, [period start, watermark), from ClickHouse split
// at the current segments, and replaces the stored totals. The watermark stays where it is. It returns how many
// customers were skipped because the hourly job moved their watermark meanwhile.
func (s *usageCheckpointService) recomputeSegments(
	ctx context.Context,
	customerIDs []string,
	metersByAggregation map[types.AggregationType][]string,
) (int, error) {
	customerFilter := types.NewNoLimitCustomerFilter()
	customerFilter.CustomerIDs = customerIDs
	batch, err := s.loadCheckpointBatch(ctx, customerFilter)
	if err != nil || batch == nil {
		return 0, err
	}

	updates := make(map[string]*meterusagecheckpoint.CustomerCheckpointUpdate)
	reads := newWindowReads()
	for _, cust := range batch.customers {
		watermark, checkpointed := batch.watermarks[cust.ID]
		if !checkpointed {
			continue
		}
		update := &meterusagecheckpoint.CustomerCheckpointUpdate{CustomerID: cust.ID, From: watermark, To: watermark}
		segments := batch.segments[cust.ExternalID]
		for periodStart := range segments {
			if !watermark.After(periodStart) {
				continue
			}
			update.ReplacePeriods = append(update.ReplacePeriods, periodStart)
			reads.add(cust.ExternalID, segments, periodStart, usageWindow{start: periodStart, end: watermark})
		}
		if len(update.ReplacePeriods) > 0 {
			updates[cust.ExternalID] = update
		}
	}
	if len(updates) == 0 {
		return 0, nil
	}

	if err := s.addWindowUsage(ctx, reads, batch.segments, metersByAggregation, updates); err != nil {
		return 0, err
	}
	applied, err := s.MeterUsageCheckpointRepo.UpdateCustomerCheckpoints(ctx, lo.Values(updates))
	if err != nil {
		metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(updates)), metrics.L(metrics.KeyOutcome, "error"))
		return 0, err
	}
	for _, update := range updates {
		s.dropSnapshots(ctx, update.CustomerID, update.ReplacePeriods)
	}
	metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(applied), metrics.L(metrics.KeyOutcome, "replaced"))
	metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(updates)-applied), metrics.L(metrics.KeyOutcome, "skipped"))
	return len(updates) - applied, nil
}
