package marketplace

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerecord"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/integration/awsmarketplace"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	subscriptionworkflow "github.com/flexprice/flexprice/internal/temporal/workflows/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

func TestMarketplaceUsagePolicy(t *testing.T) {
	conn := &connection.Connection{ProviderType: types.SecretProviderAWSMarketplace}
	cfg, err := conn.MarketplaceUsage()
	require.NoError(t, err)
	require.Equal(t, types.MarketplaceUsagePolicyStandard, cfg.Policy)
	for _, policy := range []types.MarketplaceUsagePolicy{types.MarketplaceUsagePolicyStandard, types.MarketplaceUsagePolicyDaily} {
		for _, value := range []any{policy, string(policy)} {
			conn.Metadata = map[string]any{"marketplace_config": map[string]any{"policy": value}}
			cfg, err = conn.MarketplaceUsage()
			require.NoError(t, err)
			require.Equal(t, policy, cfg.Policy)
		}
	}
	for _, invalid := range []any{"INVALID", "", 42, nil, []string{string(types.MarketplaceUsagePolicyDaily)}} {
		conn.Metadata = map[string]any{"marketplace_config": map[string]any{"policy": invalid}}
		_, err = conn.MarketplaceUsage()
		require.Error(t, err)
	}
}

func TestPreviousLocalDay(t *testing.T) {
	for _, tt := range []struct {
		date, zone, start string
		hours             int
	}{
		{"2026-02-02", "", "2026-02-01T00:00:00Z", 24},
		{"2026-02-02", "Asia/Kolkata", "2026-01-31T18:30:00Z", 24},
		{"2026-02-02", "America/Los_Angeles", "2026-01-31T08:00:00Z", 24},
		{"2026-03-10", "America/New_York", "2026-03-08T05:00:00Z", 23},
		{"2026-11-03", "America/New_York", "2026-11-01T04:00:00Z", 25},
	} {
		at, err := time.Parse(time.DateOnly, tt.date)
		require.NoError(t, err)
		start, end, err := previousLocalDay(at, tt.zone)
		require.NoError(t, err)
		require.Equal(t, tt.start, start.Format(time.RFC3339))
		require.Equal(t, time.Duration(tt.hours)*time.Hour, end.Sub(start))
	}
	_, _, err := previousLocalDay(time.Time{}, "Bad/Timezone")
	require.Error(t, err)
}

type dailyUsageSource struct {
	service.SubscriptionService
	windows [][2]time.Time
}

func (s *dailyUsageSource) GetMeterUsageBySubscription(_ context.Context, req *dto.GetUsageBySubscriptionRequest) (*dto.GetUsageBySubscriptionResponse, error) {
	s.windows = append(s.windows, [2]time.Time{req.StartTime, req.EndTime})
	return &dto.GetUsageBySubscriptionResponse{Currency: "usd"}, nil
}

type dailyBilling struct {
	service.BillingService
	totals []string
}

func (s *dailyBilling) CalculateMeterUsageCharges(context.Context, *subscription.Subscription, *dto.GetUsageBySubscriptionResponse, time.Time, time.Time, types.UsageSource, *time.Time) ([]dto.CreateInvoiceLineItemRequest, decimal.Decimal, error) {
	total := s.totals[0]
	s.totals = s.totals[1:]
	return nil, decimal.RequireFromString(total), nil
}

func TestDailySnapshotAndFinalFlush(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant"), "env")
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()
	rows := testutil.NewInMemoryUsageRecordStore()
	log := logger.NewNoopLogger()
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "sub", CustomerID: "cust", SubscriptionStatus: types.SubscriptionStatusActive, EnvironmentID: "env", BaseModel: types.GetDefaultBaseModel(ctx)}))
	source := &dailyUsageSource{}
	billing := &dailyBilling{totals: []string{"0", "120", "120", "105", "130", "15"}}
	snapshot := &SnapshotActivities{db: testutil.NewMockPostgresClient(log), subscriptionRepo: subs, customerRepo: customers, usageRecordRepo: rows, subscriptionService: source, billingService: billing, logger: log}
	at := time.Date(2026, 2, 2, 6, 0, 0, 0, time.UTC)
	start := time.Date(2026, 1, 31, 18, 30, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	runSnapshot := func() {
		run := &snapshotRun{result: &models.MarketplaceUsageSnapshotWorkflowResult{}}
		target := &snapshotTarget{
			policy: types.MarketplaceUsagePolicyDaily,
			connections: []*snapshotConnection{{
				conn:      &connection.Connection{BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: "env"},
				customers: map[string]bool{"cust": true},
			}},
		}
		snapshot.snapshotSubscription(ctx, "sub", target, models.MarketplaceUsageSnapshotActivityInput{ScheduledTime: at}, run)
		require.EqualValues(t, 1, run.result.Succeeded)
	}
	runSnapshot()
	stored, err := rows.List(ctx, types.NewNoLimitUsageRecordFilter())
	require.NoError(t, err)
	require.Empty(t, stored)

	// Two historical runs. The first has already synced, the second is pending.
	for i, amount := range []string{"100.009", "110"} {
		rec := &usagerecord.UsageRecord{
			ID: amount, SubscriptionID: "sub", Currency: "usd", Amount: decimal.RequireFromString(amount),
			PeriodStart: start, PeriodEnd: end, BaseModel: types.GetDefaultBaseModel(ctx),
		}
		rec.CreatedAt = end.Add(time.Duration(i) * 6 * time.Hour)
		require.NoError(t, snapshot.recordIncrease(ctx, rec))
		if i == 0 {
			require.NoError(t, rows.MarkSynced(ctx, rec.ID, nil, true))
		}
	}
	for range 3 {
		runSnapshot()
		records, err := rows.List(ctx, types.NewNoLimitUsageRecordFilter())
		require.NoError(t, err)
		require.Len(t, records, 3)
	}
	records, err := rows.List(ctx, types.NewNoLimitUsageRecordFilter())
	require.NoError(t, err)
	var amounts []string
	for _, r := range records {
		require.Equal(t, start, r.PeriodStart)
		require.Equal(t, end, r.PeriodEnd)
		require.Equal(t, r.CreatedAt, r.ReportingTimestamp)
		amounts = append(amounts, r.Amount.String())
	}
	require.ElementsMatch(t, []string{"100", "10", "10"}, amounts)
	flush := &FlushActivities{subscriptionRepo: subs, customerRepo: customers, usageRecordRepo: rows, subscriptionService: source, billingService: billing, logger: log}
	final, err := flush.createOrGetDailyPolicyCancellationRecord(ctx, "sub", at, start)
	require.NoError(t, err)
	require.NotNil(t, final)
	require.Equal(t, "25", final.Amount.String())
	require.NotEqual(t, at, final.CreatedAt)
	require.Equal(t, at, final.PeriodEnd)
	require.Equal(t, at.Add(-time.Second), final.ReportingTimestamp)
	require.Equal(t, [][2]time.Time{{start, end}, {end, at}}, source.windows[4:])
	retry, err := flush.createOrGetDailyPolicyCancellationRecord(ctx, "sub", at, start)
	require.NoError(t, err)
	require.Equal(t, final.ID, retry.ID)
	require.Equal(t, final.ReportingTimestamp, retry.ReportingTimestamp)
}

func TestDailyRetryWindow(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant"), "env")
	store := testutil.NewInMemoryUsageRecordStore()
	base := types.GetDefaultBaseModel(ctx)
	for _, id := range []string{"daily", "standard"} {
		rec := &usagerecord.UsageRecord{ID: id, SubscriptionID: id, PeriodEnd: base.CreatedAt.Add(-25 * time.Hour), BaseModel: base}
		if id == "daily" {
			rec.ReportingTimestamp = rec.CreatedAt
		}
		require.NoError(t, store.Create(ctx, rec))
	}
	pending, err := store.ListUnsynced(ctx, "tenant", "env")
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "daily", pending[0].ID)
}

func TestDailyAWSMeteringTimestamp(t *testing.T) {
	var sent []time.Time
	aws := &fakeAWSClient{meterFn: func(in awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error) {
		sent = append(sent, in.Timestamp)
		return &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess}, nil
	}}
	f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, aws, nil, nil)
	conn, err := f.reporter.prepareMarketplaceConnection(f.ctx, f.conn)
	require.NoError(t, err)
	rec := f.rec
	// The period and creation time stay fixed. Both first attempts and retries
	// must send the saved timestamp, including at an hour boundary.
	rec.CreatedAt = rec.PeriodEnd.Add(7 * time.Hour)
	for _, timestamp := range []time.Time{rec.PeriodEnd, rec.CreatedAt, rec.PeriodEnd.Add(-time.Second)} {
		rec.ReportingTimestamp = timestamp
		for range 2 {
			_, failure := f.reporter.reportAWSRecord(f.ctx, rec, conn)
			require.Nil(t, failure)
		}
		require.Equal(t, []time.Time{timestamp, timestamp}, sent)
		sent = nil
	}
}

func TestDailyFinalMeteringHourConflict(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant"), "env")
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()
	rows := testutil.NewInMemoryUsageRecordStore()
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust", BaseModel: types.GetDefaultBaseModel(ctx)}))
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "sub", CustomerID: "cust", EnvironmentID: "env", BaseModel: types.GetDefaultBaseModel(ctx)}))
	end := time.Date(2026, 2, 2, 12, 0, 0, 0, time.UTC)
	today := end.Truncate(24 * time.Hour)
	previous := &usagerecord.UsageRecord{
		ID: "prior", SubscriptionID: "sub", PeriodStart: today.AddDate(0, 0, -1), PeriodEnd: today,
		Amount:    decimal.NewFromInt(10),
		BaseModel: types.GetDefaultBaseModel(ctx), Synced: true,
	}
	previous.CreatedAt = end.Add(-20 * time.Minute)
	previous.ReportingTimestamp = previous.CreatedAt
	require.NoError(t, rows.Create(ctx, previous))
	flush := &FlushActivities{
		subscriptionRepo: subs, customerRepo: customers, usageRecordRepo: rows,
		subscriptionService: &dailyUsageSource{}, billingService: &dailyBilling{totals: []string{"10", "15"}},
		logger: logger.NewNoopLogger(),
	}
	final, err := flush.createOrGetDailyPolicyCancellationRecord(ctx, "sub", end, previous.PeriodStart)
	require.ErrorContains(t, err, "metering hour already occupied")
	require.Nil(t, final)
	stored, err := rows.List(ctx, types.NewNoLimitUsageRecordFilter())
	require.NoError(t, err)
	require.Len(t, stored, 1)
}

func TestSnapshotConnectionPolicy(t *testing.T) {
	at := time.Date(2026, 2, 2, 12, 0, 0, 0, time.UTC)
	input := models.MarketplaceUsageSnapshotActivityInput{ScheduledTime: at}
	end := time.Date(2026, 2, 1, 18, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		daily      bool
		registered time.Time
		skip       bool
	}{
		{"standard window", false, end.Add(-48 * time.Hour), false},
		{"full local day", true, end.Add(-24 * time.Hour), false},
		{"first partial day", true, end.Add(-5 * time.Hour), false},
		{"registered at day end", true, end, true},
		{"registered after day end", true, end.Add(time.Hour), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, nil, nil, nil)
			f.conn.EnvironmentID = types.GetEnvironmentID(f.ctx)
			mapping, err := f.mappingStore.Get(f.ctx, "eim_subs_1")
			require.NoError(t, err)
			mapping.CreatedAt = tc.registered
			require.NoError(t, f.mappingStore.Update(f.ctx, mapping))
			if tc.daily {
				f.conn.Metadata = map[string]any{"marketplace_config": map[string]any{"policy": types.MarketplaceUsagePolicyDaily}}
			}
			require.NoError(t, f.connStore.Update(f.ctx, f.conn))
			customers := testutil.NewInMemoryCustomerStore()
			require.NoError(t, customers.Create(f.ctx, &customer.Customer{
				ID: "cust_1", Timezone: "Asia/Kolkata", BaseModel: types.GetDefaultBaseModel(f.ctx),
			}))
			log := logger.NewNoopLogger()
			source := &dailyUsageSource{}
			store := testutil.NewInMemoryUsageRecordStore()
			a := &SnapshotActivities{
				db:                           testutil.NewMockPostgresClient(log),
				logger:                       log,
				connectionRepo:               f.connStore,
				entityIntegrationMappingRepo: f.mappingStore,
				subscriptionRepo:             f.subStore,
				customerRepo:                 customers,
				usageRecordRepo:              store,
				subscriptionService:          source,
				billingService:               &dailyBilling{totals: []string{"5", "5"}},
			}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(a.MarketplaceUsageSnapshotActivity)
			for range 2 {
				_, err := env.ExecuteActivity(a.MarketplaceUsageSnapshotActivity, input)
				require.NoError(t, err)
			}
			records, err := store.List(f.ctx, types.NewNoLimitUsageRecordFilter())
			require.NoError(t, err)
			if tc.skip {
				require.Empty(t, source.windows)
				require.Empty(t, records)
				return
			}
			require.Len(t, records, 1)
			rec := records[0]
			if tc.daily {
				require.Len(t, source.windows, 2)
				for _, window := range source.windows {
					require.Equal(t, tc.registered, window[0])
					require.Equal(t, end, window[1])
				}
				require.Equal(t, rec.CreatedAt, rec.ReportingTimestamp)
				require.Equal(t, "5", rec.Amount.String())
				require.Equal(t, "2026-01-31T18:30:00Z", rec.PeriodStart.Format(time.RFC3339))
				require.Equal(t, "2026-02-01T18:30:00Z", rec.PeriodEnd.Format(time.RFC3339))
			} else {
				require.Len(t, source.windows, 1)
				require.Equal(t, rec.PeriodEnd, rec.ReportingTimestamp)
				require.Equal(t, "2026-02-02T02:00:00Z", rec.PeriodStart.Format(time.RFC3339))
				require.Equal(t, "2026-02-02T08:00:00Z", rec.PeriodEnd.Format(time.RFC3339))
			}
		})
	}
}

func TestDailyFlushDelay(t *testing.T) {
	f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, nil, nil, nil)
	f.conn.EnvironmentID = types.GetEnvironmentID(f.ctx)
	config := map[string]any{"policy": types.MarketplaceUsagePolicyDaily}
	f.conn.Metadata = map[string]any{"marketplace_config": config}
	require.NoError(t, f.connStore.Update(f.ctx, f.conn))
	flush := &FlushActivities{
		connectionRepo: f.connStore, entityIntegrationMappingRepo: f.mappingStore,
		logger: logger.NewNoopLogger(),
	}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(flush.MarketplaceSubscriptionFinalUsageFlushActivity)
	cancelAt := clock.Now().Add(-5 * time.Minute)
	for _, minutes := range []int{30, 12} {
		if minutes != 30 {
			config["final_flush_delay_minutes"] = float64(minutes)
			require.NoError(t, f.connStore.Update(f.ctx, f.conn))
		}
		value, err := env.ExecuteActivity(flush.MarketplaceSubscriptionFinalUsageFlushActivity, models.MarketplaceSubscriptionFinalUsageFlushActivityInput{
			SubscriptionID: "subs_1", CancelAt: cancelAt, TenantID: "tenant_mkt", EnvironmentID: "env_mkt", AllowDelay: true,
		})
		require.NoError(t, err)
		var result models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult
		require.NoError(t, value.Get(&result))
		require.NotNil(t, result.DeferUntil)
		require.True(t, result.DeferUntil.Equal(cancelAt.Add(time.Duration(minutes)*time.Minute)))
		require.Empty(t, result.FinalRecordID)
	}
}

func TestMarketplaceFinalFlushDelayConfig(t *testing.T) {
	config := map[string]any{"policy": types.MarketplaceUsagePolicyDaily}
	conn := &connection.Connection{ProviderType: types.SecretProviderAWSMarketplace, Metadata: map[string]any{"marketplace_config": config}}
	for _, invalid := range []any{-1, 31, 1.5, "5", nil, true} {
		config["final_flush_delay_minutes"] = invalid
		_, err := conn.MarketplaceUsage()
		require.Error(t, err)
	}
	config["final_flush_delay_minutes"] = 0
	cfg, err := conn.MarketplaceUsage()
	require.NoError(t, err)
	require.Equal(t, types.MarketplaceUsagePolicyDaily, cfg.Policy)
	require.Zero(t, cfg.FinalFlushDelay)
	config["policy"] = types.MarketplaceUsagePolicyStandard
	config["final_flush_delay_minutes"] = 5
	_, err = conn.MarketplaceUsage()
	require.Error(t, err)
	delete(config, "final_flush_delay_minutes")
	cfg, err = conn.MarketplaceUsage()
	require.NoError(t, err)
	require.Zero(t, cfg.FinalFlushDelay)
}

func TestDailyCancellationReceivesUsageDuringWait(t *testing.T) {
	cancelAt := clock.Now().Truncate(time.Second)
	var sent []awsmarketplace.UsageRecordInput
	aws := &fakeAWSClient{meterFn: func(in awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error) {
		sent = append(sent, in)
		return &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess}, nil
	}}
	f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, aws, nil, nil)
	f.conn.EnvironmentID = types.GetEnvironmentID(f.ctx)
	f.conn.Metadata = map[string]any{"marketplace_config": map[string]any{"policy": types.MarketplaceUsagePolicyDaily}}
	require.NoError(t, f.connStore.Update(f.ctx, f.conn))
	mapping, err := f.mappingStore.Get(f.ctx, "eim_subs_1")
	require.NoError(t, err)
	mapping.CreatedAt = cancelAt.Add(-72 * time.Hour)
	require.NoError(t, f.mappingStore.Update(f.ctx, mapping))
	customers := testutil.NewInMemoryCustomerStore()
	require.NoError(t, customers.Create(f.ctx, &customer.Customer{ID: "cust_1", Timezone: "UTC", BaseModel: types.GetDefaultBaseModel(f.ctx)}))
	billing := &dailyBilling{totals: []string{"0", "0"}}
	flush := &FlushActivities{
		connectionRepo: f.connStore, entityIntegrationMappingRepo: f.mappingStore, subscriptionRepo: f.subStore,
		customerRepo: customers, usageRecordRepo: testutil.NewInMemoryUsageRecordStore(), mktplaceReporter: f.reporter,
		logger: logger.NewNoopLogger(), subscriptionService: &dailyUsageSource{}, billingService: billing,
	}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.SetStartTime(cancelAt)
	env.RegisterActivity(flush.MarketplaceSubscriptionFinalUsageFlushActivity)
	env.RegisterActivityWithOptions(func(context.Context, models.MarketplaceFlushWebhookInput) error { return nil }, activity.RegisterOptions{Name: subscriptionworkflow.ActivityPublishMarketplaceFlushWebhook})
	env.RegisterDelayedCallback(func() {
		billing.totals = []string{"12.34", "0"}
	}, 10*time.Minute)
	env.ExecuteWorkflow(subscriptionworkflow.MarketplaceSubscriptionFinalUsageFlushWorkflow, models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput{
		SubscriptionID: "subs_1", CancelAt: cancelAt, TenantID: "tenant_mkt", EnvironmentID: "env_mkt",
	})
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, 30*time.Minute, env.Now().Sub(cancelAt))
	require.Len(t, sent, 1)
	require.EqualValues(t, 1234, sent[0].Quantity)
	require.True(t, sent[0].Timestamp.Equal(cancelAt.Add(-time.Second)))
}

func TestDailyMidnightFlushReusesOnlyCancellationCharge(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant"), "env")
	subs := testutil.NewInMemorySubscriptionStore()
	customers := testutil.NewInMemoryCustomerStore()
	rows := testutil.NewInMemoryUsageRecordStore()
	base := types.GetDefaultBaseModel(ctx)
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust", Timezone: "UTC", BaseModel: base}))
	require.NoError(t, subs.Create(ctx, &subscription.Subscription{ID: "sub", CustomerID: "cust", EnvironmentID: "env", BaseModel: base}))
	end := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	start := end.AddDate(0, 0, -1)
	base.CreatedAt = end
	prior := &usagerecord.UsageRecord{
		ID: "snapshot", SubscriptionID: "sub", PeriodStart: start, PeriodEnd: end, BaseModel: base,
		Amount: decimal.NewFromInt(10), Currency: "usd",
	}
	require.NoError(t, rows.Create(ctx, prior))
	flush := &FlushActivities{
		subscriptionRepo: subs, customerRepo: customers, usageRecordRepo: rows, logger: logger.NewNoopLogger(),
		subscriptionService: &dailyUsageSource{}, billingService: &dailyBilling{totals: []string{"15"}},
	}
	final, err := flush.createOrGetDailyPolicyCancellationRecord(ctx, "sub", end, start)
	require.NoError(t, err)
	require.NotNil(t, final)
	require.Equal(t, "5", final.Amount.String())
	require.Equal(t, end.Add(-time.Second), final.ReportingTimestamp)
	require.Equal(t, end, final.PeriodEnd)
	retry, err := flush.createOrGetDailyPolicyCancellationRecord(ctx, "sub", end, start)
	require.NoError(t, err)
	require.Equal(t, final.ID, retry.ID)
	stored, err := rows.List(ctx, types.NewNoLimitUsageRecordFilter())
	require.NoError(t, err)
	require.Len(t, stored, 2)
}

func TestCancellationRetryKeepsAWSReportingHour(t *testing.T) {
	var sent []time.Time
	aws := &fakeAWSClient{meterFn: func(in awsmarketplace.UsageRecordInput) (*awsmarketplace.BatchMeterUsageResult, error) {
		sent = append(sent, in.Timestamp)
		if len(sent) == 1 {
			return nil, errors.New("timeout after sending")
		}
		return &awsmarketplace.BatchMeterUsageResult{Status: awsmarketplace.StatusSuccess}, nil
	}}
	f := newWebhookFixture(t, types.SecretProviderAWSMarketplace, aws, nil, nil)
	conn, err := f.reporter.prepareMarketplaceConnection(f.ctx, f.conn)
	require.NoError(t, err)
	conns := []*marketplaceConnection{conn}
	store := testutil.NewInMemoryUsageRecordStore()
	rec := f.rec
	end := clock.Now().Truncate(time.Hour).Add(-time.Hour)
	rec.PeriodStart = end.Add(-24 * time.Hour)
	rec.PeriodEnd = end
	rec.ReportingTimestamp = end.Add(-time.Second)
	rec.BaseModel = types.GetDefaultBaseModel(f.ctx)
	require.NoError(t, store.Create(f.ctx, rec))
	flush := &FlushActivities{mktplaceReporter: f.reporter, usageRecordRepo: store, logger: logger.NewNoopLogger()}
	failed, _ := flush.reportRecord(f.ctx, rec, rec.ReportingTimestamp, conns, &models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{})
	require.True(t, failed)
	pending, err := store.ListUnsynced(f.ctx, types.GetTenantID(f.ctx), types.GetEnvironmentID(f.ctx))
	require.NoError(t, err)
	require.Len(t, pending, 1)
	cron := &ReportActivities{reporter: f.reporter, usageRecordRepo: store, logger: logger.NewNoopLogger()}
	cron.reportRecord(f.ctx, pending[0], conns, &models.MarketplaceUsageReportWorkflowResult{})
	require.Equal(t, []time.Time{end.Add(-time.Second), end.Add(-time.Second)}, sent)
}
