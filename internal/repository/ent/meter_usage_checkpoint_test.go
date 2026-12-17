package ent

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestMeterUsageCheckpointRepository(t *testing.T) {
	client := newRealPostgresTestClient(t)
	repo := NewMeterUsageCheckpointRepository(client, logger.NewNoopLogger())
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_checkpoint")
	ctx = types.SetUserID(ctx, "checkpoint_test")
	cutoff := time.Now().UTC().Truncate(time.Second)
	checkpoint := func(total int64) *meterusagecheckpoint.MeterUsageCheckpoint {
		return &meterusagecheckpoint.MeterUsageCheckpoint{
			ID: types.GenerateUUIDWithPrefix("muc"), CustomerID: "cust_checkpoint", MeterID: "meter_checkpoint",
			AggregationType: types.AggregationSum, Total: decimal.NewFromInt(total), AggregatedUntil: cutoff,
			EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		}
	}
	params := meterusagecheckpoint.GetLatestBeforeParams{CustomerID: "cust_checkpoint", MeterID: "meter_checkpoint", AggregationType: types.AggregationSum, Before: cutoff.Add(time.Second)}
	first, err := repo.Upsert(ctx, checkpoint(-20))
	require.NoError(t, err)
	second, err := repo.Upsert(ctx, checkpoint(-30))
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.True(t, second.Total.Equal(decimal.NewFromInt(-30)))
	atBoundary := params
	atBoundary.Before = cutoff
	got, err := repo.GetLatestBefore(ctx, atBoundary)
	require.NoError(t, err)
	require.Nil(t, got)
	for _, other := range []context.Context{
		types.SetTenantID(ctx, types.GenerateUUIDWithPrefix("tenant")),
		types.SetEnvironmentID(ctx, "env_other"),
	} {
		got, err := repo.GetLatestBefore(other, params)
		require.NoError(t, err)
		require.Nil(t, got)
		_, err = repo.Upsert(other, checkpoint(999))
		require.Error(t, err, "writes cannot change scope through a model field")
	}
	var wg sync.WaitGroup
	ids := make(chan string, 4)
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			saved, err := repo.Upsert(ctx, checkpoint(-40))
			if err != nil {
				errs <- err
				return
			}
			ids <- saved.ID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	for id := range ids {
		require.Equal(t, first.ID, id)
	}
	got, err = repo.GetLatestBefore(ctx, params)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.True(t, got.Total.Equal(decimal.NewFromInt(-40)))
}

func TestMeterUsageCheckpointRepositoryUpdateCustomerCheckpoints(t *testing.T) {
	client := newRealPostgresTestClient(t)
	repo := NewMeterUsageCheckpointRepository(client, logger.NewNoopLogger())
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.GenerateUUIDWithPrefix("tenant")), "env_daily")
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	hour := func(h int) time.Time { return day.Add(time.Duration(h) * time.Hour) }
	total := func(meterID string, aggregation types.AggregationType, start time.Time, qty int64) meterusagecheckpoint.DailyTotal {
		return meterusagecheckpoint.DailyTotal{MeterID: meterID, AggregationType: aggregation,
			StartTime: start, EndTime: start.AddDate(0, 0, 1), Quantity: decimal.NewFromInt(qty)}
	}
	update := func(customerID string, from, to time.Time, totals ...meterusagecheckpoint.DailyTotal) *meterusagecheckpoint.CustomerCheckpointUpdate {
		return &meterusagecheckpoint.CustomerCheckpointUpdate{CustomerID: customerID, From: from, To: to, Totals: totals}
	}
	// totals returns the customer's daily totals overlapping [from, to) by meter@day.
	totals := func(customerID string, from, to time.Time) map[string]string {
		rows, err := repo.ListDailyTotals(ctx, customerID, from, to)
		require.NoError(t, err)
		got := map[string]string{}
		for _, r := range rows {
			require.True(t, r.EndTime.Equal(r.StartTime.AddDate(0, 0, 1)))
			got[r.MeterID+"@"+r.StartTime.Format("01-02")] = r.Quantity.String()
		}
		return got
	}

	n, err := repo.UpdateCustomerCheckpoints(ctx, []*meterusagecheckpoint.CustomerCheckpointUpdate{
		update("cust_a", time.Time{}, hour(3), total("m_sum", types.AggregationSum, day, 5), total("m_max", types.AggregationMax, day, -4)),
		update("cust_b", time.Time{}, hour(3), total("m_sum", types.AggregationSum, day, 1)),
	})
	require.NoError(t, err)
	require.Equal(t, 2, n, "customers without a watermark get one at To")

	n, err = repo.UpdateCustomerCheckpoints(ctx, []*meterusagecheckpoint.CustomerCheckpointUpdate{
		update("cust_a", hour(3), hour(28), total("m_sum", types.AggregationSum, day, 3), total("m_max", types.AggregationMax, day, -9),
			total("m_count", types.AggregationCount, day, 2), total("m_sum", types.AggregationSum, day.AddDate(0, 0, 1), 6)),
		update("cust_b", hour(2), hour(4), total("m_sum", types.AggregationSum, day, 100)),
	})
	require.NoError(t, err)
	require.Equal(t, 1, n, "cust_b's watermark is no longer at From, so its usage is not added again")
	require.Equal(t, map[string]string{"m_sum@11-01": "8", "m_max@11-01": "-4", "m_count@11-01": "2", "m_sum@11-02": "6"},
		totals("cust_a", day, day.AddDate(0, 0, 2)), "SUM and COUNT add, MAX keeps the higher value, each day has its own row")
	require.Equal(t, map[string]string{"m_sum@11-02": "6"}, totals("cust_a", hour(30), hour(31)), "only days overlapping the range")
	require.Equal(t, map[string]string{"m_sum@11-01": "1"}, totals("cust_b", day, day.AddDate(0, 0, 2)))

	watermarks, err := repo.ListMeterUsageCheckpointWatermarks(ctx, []string{"cust_a", "cust_b", "cust_none"})
	require.NoError(t, err)
	until := map[string]time.Time{}
	for _, w := range watermarks {
		until[w.CustomerID] = w.AggregatedUntil
	}
	require.Len(t, until, 2)
	require.True(t, until["cust_a"].Equal(hour(28)))
	require.True(t, until["cust_b"].Equal(hour(3)))

	other, err := repo.ListMeterUsageCheckpointWatermarks(types.SetEnvironmentID(ctx, "env_other"), []string{"cust_a"})
	require.NoError(t, err)
	require.Empty(t, other, "watermarks are scoped to the environment")
	otherTotals, err := repo.ListDailyTotals(types.SetEnvironmentID(ctx, "env_other"), "cust_a", day, day.AddDate(0, 0, 2))
	require.NoError(t, err)
	require.Empty(t, otherTotals, "daily totals are scoped to the environment")

	// Running totals live on other meters (never-reset SUM), in their own table.
	_, err = repo.Upsert(ctx, &meterusagecheckpoint.MeterUsageCheckpoint{
		ID: types.GenerateUUIDWithPrefix("muc"), CustomerID: "cust_a", MeterID: "m_running", AggregationType: types.AggregationSum,
		Total: decimal.NewFromInt(42), AggregatedUntil: hour(4), EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	})
	require.NoError(t, err)
	latest, err := repo.GetLatestBefore(ctx, meterusagecheckpoint.GetLatestBeforeParams{
		CustomerID: "cust_a", MeterID: "m_running", AggregationType: types.AggregationSum, Before: hour(5),
	})
	require.NoError(t, err)
	require.True(t, latest.Total.Equal(decimal.NewFromInt(42)))
}

func TestMeterUsageCheckpointRepository_DeleteAfter(t *testing.T) {
	client := newRealPostgresTestClient(t)
	repo := NewMeterUsageCheckpointRepository(client, logger.NewNoopLogger())
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_checkpoint"), "checkpoint_test")
	start := time.Now().UTC().Truncate(time.Second)

	save := func(customerID, meterID string, until time.Time) {
		_, err := repo.Upsert(ctx, &meterusagecheckpoint.MeterUsageCheckpoint{
			ID: types.GenerateUUIDWithPrefix("muc"), CustomerID: customerID, MeterID: meterID,
			AggregationType: types.AggregationSum, Total: decimal.NewFromInt(1), AggregatedUntil: until,
			EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		})
		require.NoError(t, err)
	}
	latest := func(callCtx context.Context, customerID, meterID string) *meterusagecheckpoint.MeterUsageCheckpoint {
		got, err := repo.GetLatestBefore(callCtx, meterusagecheckpoint.GetLatestBeforeParams{
			CustomerID: customerID, MeterID: meterID, AggregationType: types.AggregationSum, Before: start.Add(100 * time.Hour),
		})
		require.NoError(t, err)
		return got
	}

	save("cust_a", "meter_1", start)
	save("cust_a", "meter_1", start.Add(time.Hour))
	save("cust_a", "meter_2", start.Add(time.Hour))
	save("cust_b", "meter_1", start.Add(time.Hour))

	otherTenant := types.SetTenantID(ctx, types.GenerateUUIDWithPrefix("tenant"))
	require.NoError(t, repo.DeleteAfter(otherTenant, meterusagecheckpoint.DeleteAfterParams{CustomerIDs: []string{"cust_a"}, After: start}))
	require.NotNil(t, latest(ctx, "cust_a", "meter_2"), "another tenant cannot delete")

	require.NoError(t, repo.DeleteAfter(ctx, meterusagecheckpoint.DeleteAfterParams{
		CustomerIDs: []string{"cust_a"}, MeterIDs: []string{"meter_1"}, After: start,
	}))
	require.True(t, latest(ctx, "cust_a", "meter_1").AggregatedUntil.Equal(start), "the checkpoint at After is kept")
	require.NotNil(t, latest(ctx, "cust_a", "meter_2"))
	require.NotNil(t, latest(ctx, "cust_b", "meter_1"))

	require.NoError(t, repo.DeleteAfter(ctx, meterusagecheckpoint.DeleteAfterParams{CustomerIDs: []string{"cust_a"}, After: start}))
	require.Nil(t, latest(ctx, "cust_a", "meter_2"), "no meters named deletes every meter")

	_, err := repo.UpdateCustomerCheckpoints(ctx, []*meterusagecheckpoint.CustomerCheckpointUpdate{{
		CustomerID: "cust_a",
		To:         start.Add(2 * time.Hour),
		Totals: []meterusagecheckpoint.DailyTotal{{
			MeterID: "meter_1", AggregationType: types.AggregationSum,
			StartTime: start, EndTime: start.AddDate(0, 0, 1), Quantity: decimal.NewFromInt(5),
		}},
	}})
	require.NoError(t, err)
	require.NoError(t, repo.DeleteAfter(ctx, meterusagecheckpoint.DeleteAfterParams{CustomerIDs: []string{"cust_a"}, After: start}))
	dailyTotals, err := repo.ListDailyTotals(ctx, "cust_a", start, start.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Len(t, dailyTotals, 1, "daily totals are not running totals")
}

func TestCustomerRepositoryListUncheckpointedCustomerExternalIDs(t *testing.T) {
	client := newRealPostgresTestClient(t)
	log := logger.NewNoopLogger()
	repo := NewMeterUsageCheckpointRepository(client, log)
	custRepo := NewCustomerRepository(client, log, nil)
	subRepo := NewSubscriptionRepository(client, log, nil)
	tenantID := types.GenerateUUIDWithPrefix("tenant")
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), "env_unck"), "unck_test")
	// Per-run prefix avoids PK collisions across repeated runs while preserving lexical suffix order.
	prefix := types.GenerateUUIDWithPrefix("cus")

	makeCust := func(suffix string, eligible *bool, subStatus types.SubscriptionStatus) string {
		id := prefix + "_" + suffix
		c := &customer.Customer{
			ID:            id,
			ExternalID:    "ext_" + suffix,
			Name:          "Customer " + suffix,
			TaxTreatment:  types.TaxTreatmentTaxable,
			EnvironmentID: types.GetEnvironmentID(ctx),
			BaseModel:     types.GetDefaultBaseModel(ctx),
		}
		require.NoError(t, custRepo.Create(ctx, c))
		if eligible != nil {
			require.NoError(t, custRepo.SetUsageRollupEligible(ctx, id, *eligible))
		}
		if subStatus != "" {
			sub := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), subStatus, nil, nil)
			sub.CustomerID = id
			require.NoError(t, subRepo.Create(ctx, sub))
		}
		return id
	}
	tTrue, tFalse := true, false
	makeCust("001", &tTrue, types.SubscriptionStatusTrialing)
	cus2 := makeCust("002", &tTrue, types.SubscriptionStatusActive)
	cus3 := makeCust("003", &tTrue, types.SubscriptionStatusTrialing)
	extra := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusActive, nil, nil)
	extra.CustomerID = cus3
	require.NoError(t, subRepo.Create(ctx, extra))
	makeCust("004", &tFalse, types.SubscriptionStatusActive)   // ineligible
	makeCust("005", nil, types.SubscriptionStatusActive)       // unevaluated
	makeCust("006", &tTrue, types.SubscriptionStatusCancelled) // no active/trialing subscription
	makeCust("007", &tTrue, "")                                // no subscription at all

	// Give cus2 a watermark so it is excluded.
	_, err := repo.UpdateCustomerCheckpoints(ctx, []*meterusagecheckpoint.CustomerCheckpointUpdate{{
		CustomerID: cus2, To: time.Now().UTC().Truncate(time.Hour),
	}})
	require.NoError(t, err)

	got, err := custRepo.ListUncheckpointedCustomerExternalIDs(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{"ext_003", "ext_001"}, got, "only eligible active/trialing uncheckpointed customers, newest ID first")

	limited, err := custRepo.ListUncheckpointedCustomerExternalIDs(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, []string{"ext_003"}, limited, "respects limit in descending ID order")

	otherEnv := types.SetEnvironmentID(ctx, "env_other")
	other, err := custRepo.ListUncheckpointedCustomerExternalIDs(otherEnv, 10)
	require.NoError(t, err)
	require.Empty(t, other, "scoped to environment")
}
