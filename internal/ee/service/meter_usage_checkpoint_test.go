package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func (s *MeterUsageServiceSuite) checkpointRequest(aggType types.AggregationType, until time.Time) CheckpointedUsageRequest {
	return CheckpointedUsageRequest{
		CustomerID:          s.customer.ID,
		ExternalCustomerIDs: []string{s.customer.ExternalID},
		MeterID:             s.meterAPI.ID,
		AggregationType:     aggType,
		Until:               until,
	}
}

func (s *MeterUsageServiceSuite) TestGetCheckpointedUsage_RejectsUnsupportedType() {
	ctx := s.GetContext()
	nov1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	_, err := s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationMax, nov1))
	s.Error(err)
	_, err = s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationLatest, nov1), nil)
	s.Error(err)
}

func (s *MeterUsageServiceSuite) TestGetCheckpointedUsage_Sum() {
	ctx := s.GetContext()
	oct1 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	nov1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, oct1.Add(-48*time.Hour), 40)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, oct1.Add(24*time.Hour), 10)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, oct1.Add(10*24*time.Hour), -4)

	total, err := s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationSum, nov1))
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(46).Equal(total), "no checkpoint aggregates all history, got %s", total)

	_, err = s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationSum, oct1), nil)
	s.Require().NoError(err)

	total, err = s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationSum, nov1))
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(46).Equal(total), "checkpoint plus changes since, got %s", total)

}

func (s *MeterUsageServiceSuite) TestGetCheckpointedUsage_SumGoesBelowZero() {
	ctx := s.GetContext()
	nov1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, nov1.Add(-48*time.Hour), 10)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, nov1.Add(-24*time.Hour), -15)

	total, err := s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationSum, nov1))
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(-5).Equal(total), "stored totals stay exact, got %s", total)
}

func (s *MeterUsageServiceSuite) TestSaveUsageCheckpoint_RecomputeReplaces() {
	ctx := s.GetContext()
	oct1 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	nov1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, oct1.Add(-time.Hour), 40)
	_, err := s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationSum, oct1), nil)
	s.Require().NoError(err)

	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, oct1.Add(5*24*time.Hour), 6)
	first, err := s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationSum, nov1), nil)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(46).Equal(first.Total), "got %s", first.Total)

	// A change inside the period lands before the invoice is recomputed.
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, oct1.Add(20*24*time.Hour), -10)
	second, err := s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationSum, nov1), nil)
	s.Require().NoError(err)

	s.Equal(first.ID, second.ID, "the same instant keeps one checkpoint")
	s.True(decimal.NewFromInt(36).Equal(second.Total), "recompute adds the period once, got %s", second.Total)
}

func (s *MeterUsageServiceSuite) TestCheckpointCutoffCountsBoundaryEventOnce() {
	ctx := s.GetContext()
	cutoff := s.periodStart
	end := cutoff.Add(time.Hour)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, cutoff.Add(-time.Minute), 40)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, cutoff, -10)
	checkpoint, err := s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationSum, cutoff), nil)
	s.Require().NoError(err)
	s.True(checkpoint.Total.Equal(decimal.NewFromInt(40)))
	got, err := s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationSum, end))
	s.Require().NoError(err)
	s.True(got.Equal(decimal.NewFromInt(30)), "boundary event belongs to the tail, got %s", got)
	atCutoff, err := s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationSum, cutoff))
	s.Require().NoError(err)
	s.True(atCutoff.Equal(decimal.NewFromInt(40)), "the event at cutoff is excluded")
}

func (s *MeterUsageServiceSuite) TestCheckpointNegativePrefixSurvivesLaterIncrease() {
	ctx := s.GetContext()
	cutoff := s.periodStart
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, cutoff.Add(-time.Hour), -20)
	_, err := s.svc.SaveUsageCheckpoint(ctx, s.checkpointRequest(types.AggregationSum, cutoff), nil)
	s.Require().NoError(err)
	s.insertMeterUsage(ctx, s.meterAPI.ID, s.customer.ExternalID, cutoff.Add(time.Minute), 30)
	got, err := s.svc.GetCheckpointedUsage(ctx, s.checkpointRequest(types.AggregationSum, cutoff.Add(time.Hour)))
	s.Require().NoError(err)
	s.True(got.Equal(decimal.NewFromInt(10)), "negative prefix must not be floored, got %s", got)
}

var checkpointPeriodStart = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func checkpointHour(h int) time.Time { return checkpointPeriodStart.Add(time.Duration(h) * time.Hour) }

// countingMeterUsageStore counts GetUsageByCustomerAndMeter calls to prove customers sharing a window share
// its queries: one per checkpointed aggregation (SUM, COUNT, MAX).
type countingMeterUsageStore struct {
	*testutil.InMemoryMeterUsageStore
	totalsCalls int
	finalCalls  int
}

func (s *countingMeterUsageStore) GetUsageByCustomerAndMeter(ctx context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterTotal, error) {
	s.totalsCalls++
	if params.UseFinal {
		s.finalCalls++
	}
	return s.InMemoryMeterUsageStore.GetUsageByCustomerAndMeter(ctx, params)
}

type checkpointHarness struct {
	svc         *usageCheckpointService
	usage       *countingMeterUsageStore
	checkpoints *testutil.InMemoryMeterUsageCheckpointStore
	lineItems   *testutil.InMemorySubscriptionLineItemStore
}

// newCheckpointHarness seeds customers cust_1 and cust_2 (internal cus_1 and cus_2), each with one
// subscription from November 1 to periodEnd, and five meters: SUM, COUNT and MAX (checkpointed),
// COUNT_UNIQUE and a never-reset SUM (not).
func newCheckpointHarness(t *testing.T, periodEnd time.Time) *checkpointHarness {
	t.Helper()
	ctx := usageRollupCtx()
	customers := testutil.NewInMemoryCustomerStore()
	subs := testutil.NewInMemorySubscriptionStore()
	for _, n := range []string{"1", "2"} {
		require.NoError(t, customers.Create(ctx, &customer.Customer{
			ID: "cus_" + n, ExternalID: "cust_" + n, EnvironmentID: "env_1",
			BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
		}))
		require.NoError(t, subs.Create(ctx, &subscription.Subscription{
			ID: "sub_" + n, CustomerID: "cus_" + n, EnvironmentID: "env_1",
			SubscriptionStatus: types.SubscriptionStatusActive,
			CurrentPeriodStart: checkpointPeriodStart, CurrentPeriodEnd: periodEnd,
			BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
		}))
	}
	meters := testutil.NewInMemoryMeterStore()
	for id, aggregation := range map[string]types.AggregationType{
		"m_sum": types.AggregationSum, "m_count": types.AggregationCount,
		"m_max": types.AggregationMax, "m_unique": types.AggregationCountUnique,
	} {
		require.NoError(t, meters.CreateMeter(ctx, &meter.Meter{
			ID: id, EventName: "api_call", Aggregation: meter.Aggregation{Type: aggregation},
			BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
		}))
	}
	require.NoError(t, meters.CreateMeter(ctx, &meter.Meter{
		ID: "m_never", EventName: "api_call", Aggregation: meter.Aggregation{Type: types.AggregationSum},
		ResetUsage: types.ResetUsageNever,
		BaseModel:  types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))
	require.NoError(t, meters.CreateMeter(ctx, &meter.Meter{
		ID: "m_bucketed", EventName: "api_call",
		Aggregation: meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeHour},
		BaseModel:   types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))

	h := &checkpointHarness{
		usage:       &countingMeterUsageStore{InMemoryMeterUsageStore: testutil.NewInMemoryMeterUsageStore()},
		checkpoints: testutil.NewInMemoryMeterUsageCheckpointStore(),
		lineItems:   testutil.NewInMemorySubscriptionLineItemStore(),
	}
	h.svc = &usageCheckpointService{
		ServiceParams: ServiceParams{
			Logger:                   logger.NewNoopLogger(),
			Config:                   &config.Configuration{UsageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}}},
			CustomerRepo:             customers,
			SubRepo:                  subs,
			MeterRepo:                meters,
			MeterUsageRepo:           h.usage,
			MeterUsageCheckpointRepo: h.checkpoints,
			SubscriptionLineItemRepo: h.lineItems,
			RedisCache:               testutil.NewInMemoryRedis(),
		},
		sleep: func(context.Context, time.Duration) error { return nil },
	}
	for _, n := range []string{"1", "2"} {
		h.planLineItems(t, "sub_"+n, "cus_"+n, checkpointPeriodStart)
	}
	return h
}

// planLineItems gives a subscription an open usage line item, li_<sub>_<meter>, on every meter from start.
func (h *checkpointHarness) planLineItems(t *testing.T, subID, customerID string, start time.Time) {
	t.Helper()
	for _, meterID := range []string{"m_sum", "m_count", "m_max", "m_unique", "m_never", "m_bucketed"} {
		require.NoError(t, h.lineItems.Create(usageRollupCtx(), &subscription.SubscriptionLineItem{
			ID: "li_" + subID + "_" + meterID, SubscriptionID: subID, CustomerID: customerID, MeterID: meterID,
			PriceType: types.PRICE_TYPE_USAGE, StartDate: start, EnvironmentID: "env_1",
			BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
		}))
	}
}

// ingest adds one usage row for every meter at ts.
func (h *checkpointHarness) ingest(t *testing.T, externalCustomerID, id string, ts time.Time, qty int64) {
	t.Helper()
	var records []*events.MeterUsage
	for _, meterID := range []string{"m_sum", "m_count", "m_max", "m_unique", "m_never", "m_bucketed"} {
		records = append(records, &events.MeterUsage{
			Event: events.Event{
				ID: id, TenantID: "tenant_on", EnvironmentID: "env_1", ExternalCustomerID: externalCustomerID, Timestamp: ts,
			},
			MeterID:  meterID,
			QtyTotal: decimal.NewFromInt(qty),
		})
	}
	require.NoError(t, h.usage.BulkInsertMeterUsage(usageRollupCtx(), records))
}

// totals returns a customer's November usage by meter, folded across their daily rows (MAX keeps the highest),
// and requires their watermark is at wantUntil.
func (h *checkpointHarness) totals(t *testing.T, customerID string, wantUntil time.Time) map[string]string {
	t.Helper()
	got := make(map[string]string)
	for meterID, quantity := range h.foldDays(t, customerID, wantUntil) {
		got[meterID] = quantity.String()
	}
	return got
}

func (h *checkpointHarness) foldDays(t *testing.T, customerID string, wantUntil time.Time) map[string]decimal.Decimal {
	t.Helper()
	ctx := usageRollupCtx()
	watermarks, err := h.checkpoints.ListMeterUsageCheckpointWatermarks(ctx, []string{customerID})
	require.NoError(t, err)
	require.Len(t, watermarks, 1)
	require.True(t, watermarks[0].AggregatedUntil.Equal(wantUntil), "watermark at %s, want %s", watermarks[0].AggregatedUntil, wantUntil)
	rows, err := h.checkpoints.ListDailyTotals(ctx, customerID, checkpointPeriodStart, checkpointPeriodStart.AddDate(0, 1, 0))
	require.NoError(t, err)
	got := make(map[string]decimal.Decimal)
	for _, r := range rows {
		require.True(t, r.EndTime.Equal(r.StartTime.AddDate(0, 0, 1)), "a row covers one UTC day")
		stored, ok := got[r.MeterID]
		switch {
		case !ok:
			got[r.MeterID] = r.Quantity
		case r.AggregationType == types.AggregationMax:
			got[r.MeterID] = decimal.Max(stored, r.Quantity)
		default:
			got[r.MeterID] = stored.Add(r.Quantity)
		}
	}
	return got
}

// days returns a customer's m_sum daily rows by day of month.
func (h *checkpointHarness) days(t *testing.T, customerID string) map[int]string {
	t.Helper()
	rows, err := h.checkpoints.ListDailyTotals(usageRollupCtx(), customerID, checkpointPeriodStart.AddDate(0, -1, 0), checkpointPeriodStart.AddDate(0, 1, 0))
	require.NoError(t, err)
	got := make(map[int]string)
	for _, r := range rows {
		if r.MeterID == "m_sum" {
			got[r.StartTime.Day()] = r.Quantity.String()
		}
	}
	return got
}

func TestUpdateCustomerCheckpoints(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	h.ingest(t, "cust_1", "e1", checkpointHour(5).Add(10*time.Minute), 4)
	h.ingest(t, "cust_1", "e2", checkpointHour(6).Add(20*time.Minute), 9)
	h.ingest(t, "cust_1", "e3", checkpointHour(7).Add(30*time.Minute), 2) // after the first cutoff

	result, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(7))
	require.NoError(t, err)
	require.Equal(t, 1, result.Customers)
	require.Equal(t, 1, result.Outcomes["updated"])
	require.Equal(t, map[string]string{"m_sum": "13", "m_count": "2", "m_max": "9"}, h.totals(t, "cus_1", checkpointHour(7)),
		"first run counts from the period start; COUNT_UNIQUE, never-reset SUM and bucketed MAX are not checkpointed")

	result, err = h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(8))
	require.NoError(t, err)
	require.Equal(t, 1, result.Outcomes["updated"])
	require.Equal(t, map[string]string{"m_sum": "15", "m_count": "3", "m_max": "9"}, h.totals(t, "cus_1", checkpointHour(8)),
		"second run adds only [07:00, 08:00); MAX keeps the higher stored value")

	h.usage.totalsCalls = 0
	result, err = h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(8))
	require.NoError(t, err)
	require.Empty(t, result.Outcomes, "a re-run at the same cutoff skips the customer")
	require.Zero(t, h.usage.totalsCalls, "and reads nothing")
	require.Equal(t, map[string]string{"m_sum": "15", "m_count": "3", "m_max": "9"}, h.totals(t, "cus_1", checkpointHour(8)))
}

func TestUsageCheckpointReadsSharedWindowOnce(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	h.ingest(t, "cust_1", "e1", checkpointHour(6), 4)
	h.ingest(t, "cust_2", "e2", checkpointHour(6).Add(time.Minute), 7)

	_, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(7))
	require.NoError(t, err)
	require.Equal(t, 3, h.usage.totalsCalls, "both customers start from the period start, so one window's queries cover them")
	require.Equal(t, 3, h.usage.finalCalls, "stored totals read with FINAL")
	require.Equal(t, map[string]string{"m_sum": "4", "m_count": "1", "m_max": "4"}, h.totals(t, "cus_1", checkpointHour(7)))
	require.Equal(t, map[string]string{"m_sum": "7", "m_count": "1", "m_max": "7"}, h.totals(t, "cus_2", checkpointHour(7)))
}

func TestUsageCheckpointGroupsCustomersByWindow(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	h.ingest(t, "cust_1", "e1", checkpointHour(6), 4)
	_, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(7))
	require.NoError(t, err)

	h.usage.totalsCalls = 0
	h.ingest(t, "cust_1", "e2", checkpointHour(7), 1)
	h.ingest(t, "cust_2", "e3", checkpointHour(7), 3)
	_, err = h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(8))
	require.NoError(t, err)
	require.Equal(t, 6, h.usage.totalsCalls, "cust_1 adds [07:00, 08:00) while new cust_2 reads from the period start")
	require.Equal(t, map[string]string{"m_sum": "5", "m_count": "2", "m_max": "4"}, h.totals(t, "cus_1", checkpointHour(8)))
	require.Equal(t, map[string]string{"m_sum": "3", "m_count": "1", "m_max": "3"}, h.totals(t, "cus_2", checkpointHour(8)))
}

// Daily rows know nothing of billing periods: usage after a period end is stored too, and the wallet read leaves
// it out because no line item of the period covers it.
func TestUsageCheckpointStoresUsageAfterPeriodEnd(t *testing.T) {
	periodEnd := checkpointHour(6)
	h := newCheckpointHarness(t, periodEnd)
	h.ingest(t, "cust_1", "e1", checkpointHour(5), 4)
	h.ingest(t, "cust_1", "e2", checkpointHour(7), 100) // next period's usage, in the hour the run reads

	_, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(8))
	require.NoError(t, err)
	require.Equal(t, map[string]string{"m_sum": "104", "m_count": "2", "m_max": "100"}, h.totals(t, "cus_1", checkpointHour(8)))
}

func TestUsageCheckpointReadsOnlyTheFinalizedHour(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	h.ingest(t, "cust_1", "e1", checkpointHour(5), 4)

	result, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(7))
	require.NoError(t, err)
	require.Zero(t, result.Customers, "cust_1 had no usage in [06:00, 07:00)")

	h.ingest(t, "cust_1", "e2", checkpointHour(7), 1)
	_, err = h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(8))
	require.NoError(t, err)
	require.Equal(t, map[string]string{"m_sum": "5", "m_count": "2", "m_max": "4"}, h.totals(t, "cus_1", checkpointHour(8)),
		"the next active hour catches up from the period start")
}

// An eligible customer idle since usage rollup started is never active; a run still gives it its first checkpoint,
// once. Customers not evaluated as eligible are left out.
func TestUsageCheckpointFirstCheckpointsIdleEligibleCustomers(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	ctx := usageRollupCtx()
	require.NoError(t, h.svc.CustomerRepo.SetUsageRollupEligible(ctx, "cus_1", true))
	h.ingest(t, "cust_1", "e1", checkpointHour(5), 4)

	result, err := h.svc.UpdateCustomerCheckpoints(ctx, checkpointHour(7))
	require.NoError(t, err)
	require.Equal(t, map[string]int{"updated": 1}, result.Outcomes, "cus_1 only: cus_2 is not evaluated")
	require.Equal(t, map[string]string{"m_sum": "4", "m_count": "1", "m_max": "4"}, h.totals(t, "cus_1", checkpointHour(7)),
		"idle in [06:00, 07:00), still read from its period start")

	require.NoError(t, h.svc.CustomerRepo.SetUsageRollupEligible(ctx, "cus_2", true))
	_, err = h.svc.UpdateCustomerCheckpoints(ctx, checkpointHour(8))
	require.NoError(t, err)
	require.Empty(t, h.totals(t, "cus_2", checkpointHour(8)), "no usage: a watermark and no daily rows")

	result, err = h.svc.UpdateCustomerCheckpoints(ctx, checkpointHour(9))
	require.NoError(t, err)
	require.Zero(t, result.Customers, "checkpointed customers with no new usage are not read again")
}

func TestUsageCheckpointStoresOneSetOfRowsForEveryPeriod(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	require.NoError(t, h.svc.SubRepo.Create(usageRollupCtx(), &subscription.Subscription{
		ID: "sub_1b", CustomerID: "cus_1", EnvironmentID: "env_1", SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: checkpointHour(3), CurrentPeriodEnd: checkpointPeriodStart.AddDate(0, 1, 0),
		BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))
	h.planLineItems(t, "sub_1b", "cus_1", checkpointHour(3))
	h.ingest(t, "cust_1", "e1", checkpointHour(2), 4)
	h.ingest(t, "cust_1", "e2", checkpointHour(6), 5)

	result, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(7))
	require.NoError(t, err)
	require.Equal(t, 1, result.Outcomes["updated"])
	require.Equal(t, map[string]string{"m_sum": "9", "m_count": "2", "m_max": "5"}, h.totals(t, "cus_1", checkpointHour(7)),
		"one set of daily rows from the earliest period's day, which both subscriptions read")
}

func TestUsageCheckpointCustomerWithoutSubscription(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	require.NoError(t, h.svc.CustomerRepo.Create(usageRollupCtx(), &customer.Customer{
		ID: "cus_3", ExternalID: "cust_3", EnvironmentID: "env_1",
		BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))
	h.ingest(t, "cust_3", "e1", checkpointHour(6), 4)

	result, err := h.svc.UpdateCustomerCheckpoints(usageRollupCtx(), checkpointHour(7))
	require.NoError(t, err)
	require.Equal(t, 1, result.Outcomes["no_subscription"])
	require.Zero(t, h.usage.totalsCalls)
}

func TestUsageCheckpointActiveEnvironments(t *testing.T) {
	environments := testutil.NewInMemoryEnvironmentStore()
	// The in-memory store doesn't scope by tenant (the Postgres repository does), so only tenant_on is seeded.
	ctx := context.WithValue(context.Background(), types.CtxTenantID, "tenant_on")
	for _, id := range []string{"env_1", "env_2"} {
		require.NoError(t, environments.Create(ctx, &environment.Environment{
			ID: id, BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
		}))
	}
	svc := &usageCheckpointService{ServiceParams: ServiceParams{
		Config:          &config.Configuration{UsageRollup: config.UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_on"}}},
		EnvironmentRepo: environments,
	}}

	got, err := svc.ActiveEnvironments(context.Background())
	require.NoError(t, err)
	require.ElementsMatch(t, []UsageCheckpointEnvironment{
		{TenantID: "tenant_on", EnvironmentID: "env_1"},
		{TenantID: "tenant_on", EnvironmentID: "env_2"},
	}, got, "every environment of each enabled tenant")

	svc.Config.UsageRollup = config.UsageRollupConfig{Enabled: true, ShadowTenants: []string{"tenant_on"}}
	got, err = svc.ActiveEnvironments(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 2, "shadow tenants are checkpointed too")

	svc.Config.UsageRollup.Enabled = false
	got, err = svc.ActiveEnvironments(context.Background())
	require.NoError(t, err)
	require.Empty(t, got, "the master switch off lists nothing")
}

// A customer never checkpointed is read from the UTC day of their earliest period start: the whole of that day,
// and each later day in its own row.
func TestUsageCheckpointFirstCheckpointStartsAtPeriodStartDay(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	ctx := usageRollupCtx()
	sub, err := h.svc.SubRepo.Get(ctx, "sub_1")
	require.NoError(t, err)
	sub.CurrentPeriodStart = checkpointPeriodStart.AddDate(0, 0, 1).Add(9*time.Hour + 30*time.Minute) // Nov 2 09:30
	require.NoError(t, h.svc.SubRepo.Update(ctx, sub))
	h.ingest(t, "cust_1", "e1", checkpointPeriodStart.Add(12*time.Hour), 100)                         // Nov 1, before the period's day
	h.ingest(t, "cust_1", "e2", checkpointPeriodStart.AddDate(0, 0, 1).Add(8*time.Hour), 4)           // Nov 2 08:00
	h.ingest(t, "cust_1", "e3", checkpointPeriodStart.AddDate(0, 0, 1).Add(20*time.Hour), 5)          // Nov 2 20:00
	h.ingest(t, "cust_1", "e4", checkpointPeriodStart.AddDate(0, 0, 2).Add(time.Hour+time.Minute), 7) // Nov 3 01:01
	cutoff := checkpointPeriodStart.AddDate(0, 0, 2).Add(2 * time.Hour)

	result, err := h.svc.UpdateCustomerCheckpoints(ctx, cutoff)
	require.NoError(t, err)
	require.Equal(t, 1, result.Outcomes["updated"])
	require.Equal(t, map[int]string{2: "9", 3: "7"}, h.days(t, "cus_1"),
		"Nov 2 from midnight, before the 09:30 period start too; Nov 1 is left out")
	require.Equal(t, map[string]string{"m_sum": "16", "m_count": "3", "m_max": "7"}, h.totals(t, "cus_1", cutoff))
}

func TestLineItemWindows(t *testing.T) {
	periodStart := checkpointPeriodStart
	periodEnd := periodStart.AddDate(0, 1, 0)
	day := func(d int) time.Time { return periodStart.AddDate(0, 0, d-1) }
	lineItem := func(meterID string, start, end time.Time) *subscription.SubscriptionLineItem {
		return &subscription.SubscriptionLineItem{MeterID: meterID, PriceType: types.PRICE_TYPE_USAGE, StartDate: start, EndDate: end}
	}
	subs := []*subscription.Subscription{{ID: "sub_1", CurrentPeriodStart: periodStart, CurrentPeriodEnd: periodEnd}}
	lineItems := map[string][]*subscription.SubscriptionLineItem{"sub_1": {
		lineItem("m_a", day(-10), day(15)), // started last period, price changed on day 15
		lineItem("m_a", day(15), time.Time{}),
		lineItem("m_b", day(5), day(10)), // added on day 5, removed on day 10
		{MeterID: "m_c", PriceType: types.PRICE_TYPE_FIXED, StartDate: day(1)},
	}}

	got := lineItemWindows(subs, lineItems)
	require.ElementsMatch(t, []lineItemWindow{
		{meterID: "m_a", periodStart: periodStart, start: periodStart, end: day(15)},
		{meterID: "m_a", periodStart: periodStart, start: day(15), end: periodEnd},
		{meterID: "m_b", periodStart: periodStart, start: day(5), end: day(10)},
	}, got, "one window per usage line item, clipped to the period; fixed line items get none")
}

func TestUsageCheckpointUncheckpointedNewestFirstAndLimit(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	ctx := usageRollupCtx()
	// Add cus_3 so we have cus_1 < cus_2 < cus_3.
	require.NoError(t, h.svc.CustomerRepo.Create(ctx, &customer.Customer{
		ID: "cus_3", ExternalID: "cust_3", EnvironmentID: "env_1",
		BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))
	require.NoError(t, h.svc.SubRepo.Create(ctx, &subscription.Subscription{
		ID: "sub_3", CustomerID: "cus_3", EnvironmentID: "env_1",
		SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: checkpointPeriodStart, CurrentPeriodEnd: checkpointPeriodStart.AddDate(0, 1, 0),
		BaseModel: types.BaseModel{TenantID: "tenant_on", Status: types.StatusPublished},
	}))
	for _, id := range []string{"cus_1", "cus_2", "cus_3"} {
		require.NoError(t, h.svc.CustomerRepo.SetUsageRollupEligible(ctx, id, true))
	}

	// Limit to 2: newest IDs (cus_3, cus_2) must be checkpointed first.
	result, err := h.svc.UpdateCustomerCheckpointsWithOptions(ctx, checkpointHour(7), UsageCheckpointOptions{UncheckpointedLimit: 2})
	require.NoError(t, err)
	require.Equal(t, 2, result.Customers)
	require.Equal(t, 2, result.Outcomes["updated"])

	wms, err := h.checkpoints.ListMeterUsageCheckpointWatermarks(ctx, []string{"cus_1", "cus_2", "cus_3"})
	require.NoError(t, err)
	wmIDs := make([]string, 0, len(wms))
	for _, w := range wms {
		wmIDs = append(wmIDs, w.CustomerID)
	}
	require.ElementsMatch(t, []string{"cus_3", "cus_2"}, wmIDs, "newest eligible customers are checkpointed first")

	// Next run picks up the remaining cus_1.
	result, err = h.svc.UpdateCustomerCheckpointsWithOptions(ctx, checkpointHour(8), UsageCheckpointOptions{UncheckpointedLimit: 2})
	require.NoError(t, err)
	require.Equal(t, 1, result.Customers)
	require.Equal(t, 1, result.Outcomes["updated"])
	wms, err = h.checkpoints.ListMeterUsageCheckpointWatermarks(ctx, []string{"cus_1"})
	require.NoError(t, err)
	require.Len(t, wms, 1)
}

func TestUsageCheckpointManualExternalCustomerIDs(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	ctx := usageRollupCtx()
	h.ingest(t, "cust_1", "e1", checkpointHour(6), 4)
	h.ingest(t, "cust_2", "e2", checkpointHour(6), 7)

	result, err := h.svc.UpdateCustomerCheckpointsWithOptions(ctx, checkpointHour(7), UsageCheckpointOptions{
		ExternalCustomerIDs: []string{"cust_2", "cust_2", ""},
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.Customers)
	require.Equal(t, 1, result.Outcomes["updated"])
	require.Equal(t, map[string]string{"m_sum": "7", "m_count": "1", "m_max": "7"}, h.totals(t, "cus_2", checkpointHour(7)))

	wms, err := h.checkpoints.ListMeterUsageCheckpointWatermarks(ctx, []string{"cus_1"})
	require.NoError(t, err)
	require.Empty(t, wms, "manual run skips active customers not in ExternalCustomerIDs")
}

func TestUsageCheckpointSeparatesActiveAndIdleBatchesAndPaces(t *testing.T) {
	h := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	ctx := usageRollupCtx()
	// cust_1 is active in [06:00, 07:00); cus_2 is idle & eligible.
	h.ingest(t, "cust_1", "e1", checkpointHour(6), 4)
	require.NoError(t, h.svc.CustomerRepo.SetUsageRollupEligible(ctx, "cus_2", true))

	var sleeps []time.Duration
	h.svc.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	result, err := h.svc.UpdateCustomerCheckpoints(ctx, checkpointHour(7))
	require.NoError(t, err)
	require.Equal(t, 2, result.Customers)
	require.Equal(t, 2, result.Outcomes["updated"])
	require.Equal(t, []time.Duration{config.DefaultUsageRollupBatchDelay}, sleeps,
		"active and uncheckpointed customers run in separate batches with a pause between them")

	// Cancellation during inter-batch pause stops the run before the second batch.
	h2 := newCheckpointHarness(t, checkpointPeriodStart.AddDate(0, 1, 0))
	h2.ingest(t, "cust_1", "e1", checkpointHour(6), 4)
	require.NoError(t, h2.svc.CustomerRepo.SetUsageRollupEligible(ctx, "cus_2", true))
	h2.svc.sleep = func(_ context.Context, _ time.Duration) error {
		return context.Canceled
	}
	res2, err := h2.svc.UpdateCustomerCheckpoints(ctx, checkpointHour(7))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, res2.Outcomes["updated"], "first batch committed before cancel stopped the second")
	wms, err := h2.checkpoints.ListMeterUsageCheckpointWatermarks(ctx, []string{"cus_2"})
	require.NoError(t, err)
	require.Empty(t, wms)
}
