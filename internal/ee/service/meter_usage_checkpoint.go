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
	aggregations, err := s.checkpointMeters(ctx)
	if err != nil {
		return nil, err
	}

	result := &UsageCheckpointResult{Customers: len(activity.ExternalCustomerIDs), Outcomes: make(map[string]int)}
	for _, batch := range lo.Chunk(activity.ExternalCustomerIDs, checkpointBatchSize) {
		if err := s.updateCustomerCheckpoints(ctx, batch, cutoff, aggregations, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// checkpointMeters returns the aggregation of each meter a period total holds, leaving out unsupported
// aggregations, never-reset SUM meters, which keep running totals instead, and bucketed meters, which bill
// each bucket separately.
func (s *usageCheckpointService) checkpointMeters(ctx context.Context) (map[string]types.AggregationType, error) {
	meters, err := s.MeterRepo.List(ctx, types.NewNoLimitMeterFilter())
	if err != nil {
		return nil, err
	}
	aggregations := make(map[string]types.AggregationType)
	for _, m := range meters {
		if usagerollup.SupportsAggregation(m.Aggregation.Type) && !keepsRunningAggregate(m) && !m.HasBucketSize() {
			aggregations[m.ID] = m.Aggregation.Type
		}
	}
	return aggregations, nil
}

// meterSegment is the span of a usage line item within its subscription's current billing period.
type meterSegment struct {
	meterID     string
	periodStart time.Time
	start, end  time.Time
}

// meterSegments returns each usage line item's segment in its subscription's current period.
func meterSegments(subs []*subscription.Subscription, lineItemsBySub map[string][]*subscription.SubscriptionLineItem) []meterSegment {
	var segments []meterSegment
	for _, sub := range subs {
		for _, li := range lineItemsBySub[sub.ID] {
			if segment, ok := lineItemSegment(li, sub.CurrentPeriodStart, sub.CurrentPeriodEnd); ok {
				segments = append(segments, segment)
			}
		}
	}
	// Two subscriptions in one period can carry the same meter over the same span.
	return lo.Uniq(segments)
}

// lineItemSegment is a usage line item's span within the billing period, if it has one.
func lineItemSegment(li *subscription.SubscriptionLineItem, periodStart, periodEnd time.Time) (meterSegment, bool) {
	if li.PriceType != types.PRICE_TYPE_USAGE || li.MeterID == "" {
		return meterSegment{}, false
	}
	periodStart, periodEnd = periodStart.UTC(), periodEnd.UTC()
	start, end := types.LatestOf(periodStart, li.StartDate.UTC()), periodEnd
	if !li.EndDate.IsZero() {
		end = types.EarliestOf(periodEnd, li.EndDate.UTC())
	}
	return meterSegment{meterID: li.MeterID, periodStart: periodStart, start: start, end: end}, end.After(start)
}

// customerSegments is each customer's segments of checkpointed meters, with the subscriptions and watermarks a
// checkpoint run needs to read and write them.
type customerSegments struct {
	customers      []*customer.Customer
	subsByCustomer map[string][]*subscription.Subscription
	// segments is each customer's segments of checkpointed meters, by customer ID.
	segments map[string][]meterSegment
	// watermarks is how far each customer is checkpointed, by customer ID. A customer never checkpointed has none.
	watermarks map[string]time.Time
}

// loadCustomerSegments reads the customers matching filter, their active subscriptions and line items, and their
// watermarks. It returns nil when no customer matches.
func (s *usageCheckpointService) loadCustomerSegments(
	ctx context.Context,
	filter *types.CustomerFilter,
	aggregations map[string]types.AggregationType,
) (*customerSegments, error) {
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
	// One query for the customers' usage line items: those live since the earliest period start, by subscription.
	lineItemsBySub := make(map[string][]*subscription.SubscriptionLineItem)
	if len(subs) > 0 {
		subIDs := make([]string, 0, len(subs))
		earliest := subs[0].CurrentPeriodStart
		for _, sub := range subs {
			subIDs = append(subIDs, sub.ID)
			earliest = types.EarliestOf(earliest, sub.CurrentPeriodStart)
		}
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = subIDs
		filter.ActiveFilter = true
		filter.CurrentPeriodStart = lo.ToPtr(earliest)
		lineItems, err := s.SubscriptionLineItemRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, li := range lineItems {
			lineItemsBySub[li.SubscriptionID] = append(lineItemsBySub[li.SubscriptionID], li)
		}
	}
	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, customerIDs)
	if err != nil {
		return nil, err
	}

	loaded := &customerSegments{
		customers:      customers,
		subsByCustomer: lo.GroupBy(subs, func(sub *subscription.Subscription) string { return sub.CustomerID }),
		segments:       make(map[string][]meterSegment, len(customers)),
		watermarks: lo.SliceToMap(watermarks, func(w *meterusagecheckpoint.MeterUsageCheckpointWatermark) (string, time.Time) {
			return w.CustomerID, w.AggregatedUntil.UTC()
		}),
	}
	for _, cust := range customers {
		loaded.segments[cust.ID] = lo.Filter(meterSegments(loaded.subsByCustomer[cust.ID], lineItemsBySub), func(seg meterSegment, _ int) bool {
			_, checkpointed := aggregations[seg.meterID]
			return checkpointed
		})
	}
	return loaded, nil
}

// pendingSegment is one customer's segment and its window not yet checkpointed, to read from ClickHouse.
type pendingSegment struct {
	externalCustomerID string
	segment            meterSegment
	window             usageWindow
}

// updateCustomerCheckpoints brings up to checkpointBatchSize customers up to cutoff: four Postgres reads,
// one ClickHouse read per distinct window and aggregation, and one Postgres transaction.
func (s *usageCheckpointService) updateCustomerCheckpoints(
	ctx context.Context,
	externalCustomerIDs []string,
	cutoff time.Time,
	aggregations map[string]types.AggregationType,
	result *UsageCheckpointResult,
) error {
	customerFilter := types.NewNoLimitCustomerFilter()
	customerFilter.ExternalIDs = externalCustomerIDs
	loaded, err := s.loadCustomerSegments(ctx, customerFilter, aggregations)
	if err != nil || loaded == nil {
		return err
	}

	updates := make(map[string]*meterusagecheckpoint.CustomerCheckpointUpdate)
	var pending []pendingSegment
	for _, cust := range loaded.customers {
		customerSubs := loaded.subsByCustomer[cust.ID]
		if len(customerSubs) == 0 {
			result.record(ctx, usageCheckpointNoSubscription, 1)
			continue
		}
		watermark := loaded.watermarks[cust.ID]
		// Stop at the earliest period end, so usage after it waits for the next period instead of being skipped.
		to := cutoff.UTC()
		for _, sub := range customerSubs {
			to = types.EarliestOf(to, sub.CurrentPeriodEnd.UTC())
		}
		customerReads := 0
		for _, seg := range loaded.segments[cust.ID] {
			window := usageWindow{start: types.LatestOf(watermark, seg.start), end: types.EarliestOf(to, seg.end)}
			if window.end.After(window.start) {
				pending = append(pending, pendingSegment{externalCustomerID: cust.ExternalID, segment: seg, window: window})
				customerReads++
			}
		}
		if customerReads == 0 {
			result.record(ctx, usageCheckpointCurrent, 1)
			continue
		}
		updates[cust.ExternalID] = &meterusagecheckpoint.CustomerCheckpointUpdate{CustomerID: cust.ID, From: watermark, To: to}
	}
	if len(updates) == 0 {
		return nil
	}

	if err := s.readSegments(ctx, pending, aggregations, updates); err != nil {
		return err
	}
	applied, err := s.MeterUsageCheckpointRepo.UpdateCustomerCheckpoints(ctx, lo.Values(updates))
	if err != nil {
		return err
	}
	for _, cust := range loaded.customers {
		if _, ok := updates[cust.ExternalID]; ok {
			s.dropSnapshots(ctx, cust.ID, loaded.subsByCustomer[cust.ID])
		}
	}
	result.record(ctx, usageCheckpointUpdated, applied)
	result.record(ctx, usageCheckpointConflict, len(updates)-applied)
	return nil
}

// readSegments reads usage window by window and adds each total to the segments it covers.
func (s *usageCheckpointService) readSegments(
	ctx context.Context,
	pending []pendingSegment,
	aggregations map[string]types.AggregationType,
	updates map[string]*meterusagecheckpoint.CustomerCheckpointUpdate,
) error {
	pendingByWindow := lo.GroupBy(pending, func(p pendingSegment) usageWindow { return p.window })
	for window, windowPending := range pendingByWindow {
		if err := s.readWindow(ctx, window, windowPending, aggregations, updates); err != nil {
			return err
		}
	}
	return nil
}

// readWindow runs one ClickHouse query per aggregation for every customer reading the window.
func (s *usageCheckpointService) readWindow(
	ctx context.Context,
	window usageWindow,
	pending []pendingSegment,
	aggregations map[string]types.AggregationType,
	updates map[string]*meterusagecheckpoint.CustomerCheckpointUpdate,
) error {
	customerIDs := lo.Uniq(lo.Map(pending, func(p pendingSegment, _ int) string { return p.externalCustomerID }))
	meterIDs := lo.Uniq(lo.Map(pending, func(p pendingSegment, _ int) string { return p.segment.meterID }))
	meterIDsByAggregation := lo.GroupBy(meterIDs, func(id string) types.AggregationType { return aggregations[id] })
	pendingByCustomerMeter := lo.GroupBy(pending, func(p pendingSegment) customerMeter {
		return customerMeter{externalCustomerID: p.externalCustomerID, meterID: p.segment.meterID}
	})

	for aggregation, ids := range meterIDsByAggregation {
		totals, err := s.MeterUsageRepo.GetUsageByCustomerAndMeter(ctx, &events.MeterUsageQueryParams{
			TenantID:            types.GetTenantID(ctx),
			EnvironmentID:       types.GetEnvironmentID(ctx),
			ExternalCustomerIDs: customerIDs,
			MeterIDs:            ids,
			AggregationType:     aggregation,
			StartTime:           window.start,
			EndTime:             window.end,
			// Stored totals, so FINAL merges duplicate rows.
			UseFinal: true,
		})
		if err != nil {
			return err
		}

		for _, total := range totals {
			key := customerMeter{externalCustomerID: total.ExternalCustomerID, meterID: total.MeterID}
			update := updates[total.ExternalCustomerID]
			// A customer with two billing periods can read one meter for both in the same window.
			for _, p := range pendingByCustomerMeter[key] {
				update.Totals = append(update.Totals, meterusagecheckpoint.PeriodTotal{
					PeriodStart:     p.segment.periodStart,
					SegmentStart:    p.segment.start,
					SegmentEnd:      p.segment.end,
					MeterID:         total.MeterID,
					AggregationType: aggregation,
					Quantity:        total.Quantity,
				})
			}
		}
	}
	return nil
}

// customerMeter is one customer's meter, the key a ClickHouse total comes back under.
type customerMeter struct {
	externalCustomerID string
	meterID            string
}

// dropSnapshots drops the wallet read's cached totals of the subscriptions' current periods.
func (s *usageCheckpointService) dropSnapshots(ctx context.Context, customerID string, subs []*subscription.Subscription) {
	keys := make([]string, 0, len(subs))
	for _, sub := range subs {
		keys = append(keys, usageSnapshotKey(ctx, customerID, sub.CurrentPeriodStart.UTC()))
	}
	s.RedisCache.DeleteBulk(ctx, keys)
}

// recomputeAttempts bounds the retries of a batch in which the hourly job moved a watermark during the recompute.
const recomputeAttempts = 3

func (s *usageCheckpointService) RecomputeCustomerSegments(ctx context.Context, customerIDs []string) error {
	aggregations, err := s.checkpointMeters(ctx)
	if err != nil {
		return err
	}
	for _, batch := range lo.Chunk(lo.Uniq(customerIDs), checkpointBatchSize) {
		skipped := 0
		for attempt := 0; attempt < recomputeAttempts; attempt++ {
			if skipped, err = s.recomputeSegments(ctx, batch, aggregations); err != nil || skipped == 0 {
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

// recomputeSegments compares each customer's stored segment rows with the segments of their current line items, up
// to the watermark: a row whose segment is gone is deleted, and a new segment is read from ClickHouse and inserted.
// The watermark stays where it is. It returns how many customers were skipped because the hourly job moved their
// watermark meanwhile.
func (s *usageCheckpointService) recomputeSegments(
	ctx context.Context,
	customerIDs []string,
	aggregations map[string]types.AggregationType,
) (int, error) {
	customerFilter := types.NewNoLimitCustomerFilter()
	customerFilter.CustomerIDs = customerIDs
	loaded, err := s.loadCustomerSegments(ctx, customerFilter, aggregations)
	if err != nil || loaded == nil {
		return 0, err
	}
	stored, err := s.MeterUsageCheckpointRepo.ListCustomerPeriodTotals(ctx, customerIDs)
	if err != nil {
		return 0, err
	}
	storedByCustomer := lo.GroupBy(stored, func(row *meterusagecheckpoint.MeterUsageCheckpoint) string { return row.CustomerID })

	updates := make(map[string]*meterusagecheckpoint.CustomerCheckpointUpdate)
	var pending []pendingSegment
	for _, cust := range loaded.customers {
		watermark, checkpointed := loaded.watermarks[cust.ID]
		if !checkpointed {
			continue
		}
		current := lo.Filter(loaded.segments[cust.ID], func(seg meterSegment, _ int) bool { return seg.start.Before(watermark) })
		periodStarts := lo.Map(loaded.subsByCustomer[cust.ID], func(sub *subscription.Subscription, _ int) time.Time {
			return sub.CurrentPeriodStart.UTC()
		})
		var storedSegments []meterSegment
		update := &meterusagecheckpoint.CustomerCheckpointUpdate{CustomerID: cust.ID, From: watermark, To: watermark}
		for _, row := range storedByCustomer[cust.ID] {
			seg := storedSegment(row)
			if !lo.Contains(periodStarts, seg.periodStart) {
				continue
			}
			storedSegments = append(storedSegments, seg)
			if !lo.Contains(current, seg) {
				update.DeleteTotalIDs = append(update.DeleteTotalIDs, row.ID)
			}
		}
		newReads := 0
		for _, seg := range current {
			if !lo.Contains(storedSegments, seg) {
				pending = append(pending, pendingSegment{
					externalCustomerID: cust.ExternalID, segment: seg,
					window: usageWindow{start: seg.start, end: types.EarliestOf(seg.end, watermark)},
				})
				newReads++
			}
		}
		if newReads > 0 || len(update.DeleteTotalIDs) > 0 {
			updates[cust.ExternalID] = update
		}
	}
	if len(updates) == 0 {
		return 0, nil
	}

	if err := s.readSegments(ctx, pending, aggregations, updates); err != nil {
		return 0, err
	}
	applied, err := s.MeterUsageCheckpointRepo.UpdateCustomerCheckpoints(ctx, lo.Values(updates))
	if err != nil {
		metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(updates)), metrics.L(metrics.KeyOutcome, "error"))
		return 0, err
	}
	for _, update := range updates {
		s.dropSnapshots(ctx, update.CustomerID, loaded.subsByCustomer[update.CustomerID])
	}
	metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(applied), metrics.L(metrics.KeyOutcome, "replaced"))
	metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(updates)-applied), metrics.L(metrics.KeyOutcome, "skipped"))
	return len(updates) - applied, nil
}

// storedSegment is the segment a stored per-period row holds.
func storedSegment(row *meterusagecheckpoint.MeterUsageCheckpoint) meterSegment {
	return meterSegment{
		meterID:     row.MeterID,
		periodStart: lo.FromPtr(row.PeriodStart).UTC(),
		start:       lo.FromPtr(row.SegmentStart).UTC(),
		end:         lo.FromPtr(row.SegmentEnd).UTC(),
	}
}
