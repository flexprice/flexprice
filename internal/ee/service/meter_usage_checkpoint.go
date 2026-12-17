package service

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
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

	externalCustomerIDs, err := s.resolveExternalCustomerIDs(ctx, sub, true, false)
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

// UsageCheckpointOptions customizes a single checkpoint run (e.g. a manual Temporal backfill).
type UsageCheckpointOptions struct {
	// ExternalCustomerIDs, when non-empty, checkpoints only these customers and skips activity/backlog discovery.
	ExternalCustomerIDs []string
	// UncheckpointedLimit overrides the configured cap on uncheckpointed eligible customers for this run.
	UncheckpointedLimit int
}

// UsageCheckpointService adds finalized ClickHouse usage to daily meter totals for customers
// whose usage is in the Redis hourly totals.
type UsageCheckpointService interface {
	// ActiveEnvironments returns every environment of the tenants with usage rollup on.
	ActiveEnvironments(ctx context.Context) ([]UsageCheckpointEnvironment, error)

	// UpdateCustomerCheckpoints brings the daily totals of the customers active in the hour before
	// cutoff, and of up to the configured cap of eligible customers never checkpointed, in the tenant and
	// environment in ctx, up to cutoff.
	UpdateCustomerCheckpoints(ctx context.Context, cutoff time.Time) (*UsageCheckpointResult, error)

	// UpdateCustomerCheckpointsWithOptions runs UpdateCustomerCheckpoints with optional manual targeting
	// or backlog-limit overrides.
	UpdateCustomerCheckpointsWithOptions(ctx context.Context, cutoff time.Time, opts UsageCheckpointOptions) (*UsageCheckpointResult, error)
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
	usageCheckpointConflict       usageCheckpointOutcome = "conflict"
	usageCheckpointNoSubscription usageCheckpointOutcome = "no_subscription"
)

// checkpointBatchSize caps the customers in one Postgres or ClickHouse IN list. At 500, even
// 255-character IDs keep a ClickHouse query well under its 256 KiB max_query_size.
const checkpointBatchSize = 500

type usageCheckpointService struct {
	ServiceParams
	// sleep overrides the inter-batch pause in tests; nil uses a context-aware timer.
	sleep func(ctx context.Context, d time.Duration) error
}

// uncheckpointedCustomerLister is implemented by Postgres-backed checkpoint repositories to fetch
// uncheckpointed eligible customers in a single indexed anti-join instead of paging in Go.
type uncheckpointedCustomerLister interface {
	ListUncheckpointedCustomerExternalIDs(ctx context.Context, limit int) ([]string, error)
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
	return s.UpdateCustomerCheckpointsWithOptions(ctx, cutoff, UsageCheckpointOptions{})
}

func (s *usageCheckpointService) UpdateCustomerCheckpointsWithOptions(
	ctx context.Context,
	cutoff time.Time,
	opts UsageCheckpointOptions,
) (*UsageCheckpointResult, error) {
	var batches [][]string
	if len(opts.ExternalCustomerIDs) > 0 {
		targeted := lo.Uniq(lo.Filter(opts.ExternalCustomerIDs, func(id string, _ int) bool { return id != "" }))
		batches = lo.Chunk(targeted, checkpointBatchSize)
	} else {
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
		limit := opts.UncheckpointedLimit
		if limit <= 0 {
			limit = s.uncheckpointedLimit()
		}
		// An eligible customer with no usage since usage rollup started is never active, so it would never get a
		// watermark and every read of it would go to ClickHouse from its period start.
		uncheckpointed, err := s.uncheckpointedCustomers(ctx, limit)
		if err != nil {
			return nil, err
		}

		activeIDs := lo.Uniq(activity.ExternalCustomerIDs)
		seen := make(map[string]bool, len(activeIDs))
		for _, id := range activeIDs {
			seen[id] = true
		}
		idleIDs := make([]string, 0, len(uncheckpointed))
		for _, id := range uncheckpointed {
			if !seen[id] {
				seen[id] = true
				idleIDs = append(idleIDs, id)
			}
		}

		// Keep active (1-hour) batches separate from uncheckpointed (multi-day first-checkpoint) batches
		// so a multi-day first scan never widens an active batch or mixes distant signup dates.
		batches = append(lo.Chunk(activeIDs, checkpointBatchSize), lo.Chunk(idleIDs, checkpointBatchSize)...)
	}

	totalCustomers := 0
	for _, batch := range batches {
		totalCustomers += len(batch)
	}
	result := &UsageCheckpointResult{Customers: totalCustomers, Outcomes: make(map[string]int)}
	if len(batches) == 0 {
		return result, nil
	}

	aggregations, err := s.checkpointMeters(ctx)
	if err != nil {
		return nil, err
	}

	for i, batch := range batches {
		if i > 0 {
			if err := s.waitBetweenBatches(ctx); err != nil {
				return result, err
			}
		}
		if err := s.updateCustomerCheckpoints(ctx, batch, cutoff, aggregations, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (s *usageCheckpointService) uncheckpointedLimit() int {
	if s.Config == nil {
		return config.DefaultUsageRollupUncheckpointedLimit
	}
	return s.Config.UsageRollup.GetCheckpointUncheckpointedLimit()
}

func (s *usageCheckpointService) batchDelay() time.Duration {
	if s.Config == nil {
		return config.DefaultUsageRollupBatchDelay
	}
	return s.Config.UsageRollup.GetCheckpointBatchDelay()
}

func (s *usageCheckpointService) waitBetweenBatches(ctx context.Context) error {
	d := s.batchDelay()
	if d <= 0 {
		return nil
	}
	if s.sleep != nil {
		return s.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// uncheckpointedCustomers returns the external IDs of up to limit eligible customers with no watermark,
// newest first (ID descending) so recent signups are checkpointed ahead of older dormant accounts.
func (s *usageCheckpointService) uncheckpointedCustomers(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	if lister, ok := s.MeterUsageCheckpointRepo.(uncheckpointedCustomerLister); ok {
		return lister.ListUncheckpointedCustomerExternalIDs(ctx, limit)
	}

	filter := types.NewNoLimitCustomerFilter()
	filter.UsageRollupEligible = lo.ToPtr(true)

	var candidates []*customer.Customer
	after := ""
	for {
		page, err := s.CustomerRepo.ListByFilterPage(ctx, filter, after, checkpointBatchSize)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		after = page[len(page)-1].ID

		customerIDs := lo.Map(page, func(c *customer.Customer, _ int) string { return c.ID })
		watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, customerIDs)
		if err != nil {
			return nil, err
		}
		checkpointed := lo.SliceToMap(watermarks, func(w *meterusagecheckpoint.MeterUsageCheckpointWatermark) (string, bool) {
			return w.CustomerID, true
		})
		for _, c := range page {
			if !checkpointed[c.ID] {
				candidates = append(candidates, c)
			}
		}
		if len(page) < checkpointBatchSize {
			break
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID > candidates[j].ID })
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return lo.Map(candidates, func(c *customer.Customer, _ int) string { return c.ExternalID }), nil
}

// checkpointMeters returns the aggregation of each meter a daily total holds, leaving out unsupported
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

// lineItemWindow is a usage line item's dates within its subscription's current billing period.
type lineItemWindow struct {
	meterID     string
	periodStart time.Time
	start, end  time.Time
}

// lineItemWindows returns each usage line item's window in its subscription's current period.
func lineItemWindows(subs []*subscription.Subscription, lineItemsBySub map[string][]*subscription.SubscriptionLineItem) []lineItemWindow {
	var windows []lineItemWindow
	for _, sub := range subs {
		for _, li := range lineItemsBySub[sub.ID] {
			if liWindow, ok := newLineItemWindow(li, sub.CurrentPeriodStart, sub.CurrentPeriodEnd); ok {
				windows = append(windows, liWindow)
			}
		}
	}
	// Two subscriptions in one period can carry the same meter over the same dates.
	return lo.Uniq(windows)
}

// newLineItemWindow is a usage line item's window within the billing period, if it has one.
func newLineItemWindow(li *subscription.SubscriptionLineItem, periodStart, periodEnd time.Time) (lineItemWindow, bool) {
	if li.PriceType != types.PRICE_TYPE_USAGE || li.MeterID == "" {
		return lineItemWindow{}, false
	}
	periodStart, periodEnd = periodStart.UTC(), periodEnd.UTC()
	start, end := types.LatestOf(periodStart, li.StartDate.UTC()), periodEnd
	if !li.EndDate.IsZero() {
		end = types.EarliestOf(periodEnd, li.EndDate.UTC())
	}
	return lineItemWindow{meterID: li.MeterID, periodStart: periodStart, start: start, end: end}, end.After(start)
}

// checkpointCustomers is a batch's customers with their active subscriptions and watermarks.
type checkpointCustomers struct {
	customers      []*customer.Customer
	subsByCustomer map[string][]*subscription.Subscription
	// watermarks is how far each customer is checkpointed, by customer ID. A customer never checkpointed has none.
	watermarks map[string]time.Time
}

// loadCheckpointCustomers reads the customers with these external IDs, their active subscriptions and their
// watermarks. It returns nil when no customer matches.
func (s *usageCheckpointService) loadCheckpointCustomers(ctx context.Context, externalCustomerIDs []string) (*checkpointCustomers, error) {
	customerFilter := types.NewNoLimitCustomerFilter()
	customerFilter.ExternalIDs = externalCustomerIDs
	customers, err := s.CustomerRepo.List(ctx, customerFilter)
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
	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, customerIDs)
	if err != nil {
		return nil, err
	}

	return &checkpointCustomers{
		customers:      customers,
		subsByCustomer: lo.GroupBy(subs, func(sub *subscription.Subscription) string { return sub.CustomerID }),
		watermarks: lo.SliceToMap(watermarks, func(w *meterusagecheckpoint.MeterUsageCheckpointWatermark) (string, time.Time) {
			return w.CustomerID, w.AggregatedUntil.UTC()
		}),
	}, nil
}

// updateCustomerCheckpoints brings up to checkpointBatchSize customers up to cutoff: three Postgres reads,
// one ClickHouse read per distinct start and aggregation, and one Postgres transaction. A customer never
// checkpointed is read from the UTC day of their earliest period start.
func (s *usageCheckpointService) updateCustomerCheckpoints(
	ctx context.Context,
	externalCustomerIDs []string,
	cutoff time.Time,
	aggregations map[string]types.AggregationType,
	result *UsageCheckpointResult,
) error {
	loaded, err := s.loadCheckpointCustomers(ctx, externalCustomerIDs)
	if err != nil || loaded == nil {
		return err
	}

	updates := make(map[string]*meterusagecheckpoint.CustomerCheckpointUpdate)
	// reads groups the customers by where their read starts: each customer's own start, by external ID.
	reads := make(map[time.Time]map[string]time.Time)
	firstStarts := make(map[string]time.Time)
	for _, cust := range loaded.customers {
		customerSubs := loaded.subsByCustomer[cust.ID]
		if len(customerSubs) == 0 {
			result.record(ctx, usageCheckpointNoSubscription, 1)
			continue
		}

		watermark, checkpointed := loaded.watermarks[cust.ID]
		switch {
		case !checkpointed:
			firstStarts[cust.ExternalID] = firstCheckpointStart(customerSubs)
		case !watermark.Before(cutoff):
			// Already checkpointed up to this cutoff: a re-run of the hour.
			continue
		default:
			if reads[watermark] == nil {
				reads[watermark] = make(map[string]time.Time)
			}
			reads[watermark][cust.ExternalID] = watermark
		}
		updates[cust.ExternalID] = &meterusagecheckpoint.CustomerCheckpointUpdate{CustomerID: cust.ID, From: watermark, To: cutoff}
	}
	if len(updates) == 0 {
		return nil
	}

	// First checkpoints share one read from the earliest of their starts; each keeps only its own days.
	if len(firstStarts) > 0 {
		earliest := cutoff
		for _, start := range firstStarts {
			earliest = types.EarliestOf(earliest, start)
		}
		if reads[earliest] == nil {
			reads[earliest] = make(map[string]time.Time)
		}
		for externalID, start := range firstStarts {
			reads[earliest][externalID] = start
		}
	}

	for start, customerStarts := range reads {
		if err := s.readDailyTotals(ctx, start, cutoff, customerStarts, aggregations, updates); err != nil {
			return err
		}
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

// firstCheckpointStart is the UTC day of the subscriptions' earliest current period start.
func firstCheckpointStart(subs []*subscription.Subscription) time.Time {
	earliest := subs[0].CurrentPeriodStart
	for _, sub := range subs {
		earliest = types.EarliestOf(earliest, sub.CurrentPeriodStart)
	}
	return earliest.UTC().Truncate(24 * time.Hour)
}

// readDailyTotals reads [start, cutoff) from ClickHouse for the customers, one query per aggregation, and adds
// each customer's totals from the day of their own start to their update.
func (s *usageCheckpointService) readDailyTotals(
	ctx context.Context,
	start, cutoff time.Time,
	customerStarts map[string]time.Time,
	aggregations map[string]types.AggregationType,
	updates map[string]*meterusagecheckpoint.CustomerCheckpointUpdate,
) error {
	externalIDs := lo.Keys(customerStarts)
	meterIDsByAggregation := make(map[types.AggregationType][]string)
	for meterID, aggregation := range aggregations {
		meterIDsByAggregation[aggregation] = append(meterIDsByAggregation[aggregation], meterID)
	}

	for aggregation, meterIDs := range meterIDsByAggregation {
		totals, err := s.MeterUsageRepo.GetUsageByCustomerAndMeter(ctx, &events.MeterUsageQueryParams{
			TenantID:            types.GetTenantID(ctx),
			EnvironmentID:       types.GetEnvironmentID(ctx),
			ExternalCustomerIDs: externalIDs,
			MeterIDs:            meterIDs,
			AggregationType:     aggregation,
			WindowSize:          types.WindowSizeDay,
			StartTime:           start,
			EndTime:             cutoff,
			// Stored totals, so FINAL merges duplicate rows.
			UseFinal: true,
		})
		if err != nil {
			return err
		}

		for _, total := range totals {
			if total.Day.Before(customerStarts[total.ExternalCustomerID].UTC().Truncate(24 * time.Hour)) {
				continue
			}
			update := updates[total.ExternalCustomerID]
			update.Totals = append(update.Totals, meterusagecheckpoint.DailyTotal{
				MeterID:         total.MeterID,
				AggregationType: aggregation,
				StartTime:       total.Day,
				EndTime:         total.Day.AddDate(0, 0, 1),
				Quantity:        total.Quantity,
			})
		}
	}
	return nil
}

// dropSnapshots drops the wallet read's cached totals of the subscriptions' current periods.
func (s *usageCheckpointService) dropSnapshots(ctx context.Context, customerID string, subs []*subscription.Subscription) {
	keys := make([]string, 0, len(subs))
	for _, sub := range subs {
		keys = append(keys, usageSnapshotKey(ctx, customerID, sub.CurrentPeriodStart.UTC()))
	}
	s.RedisCache.DeleteBulk(ctx, keys)
}
