package ent

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect/sql/schema"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/migrate"
	"github.com/flexprice/flexprice/internal/cache"
	domainSub "github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// FLEXPRICE_TEST_POSTGRES_DSN must be a PostgreSQL URL; each run uses an isolated schema.
func newSubscriptionTestRepository(t *testing.T) (context.Context, postgres.IClient, *subscriptionRepository) {
	t.Helper()
	dsn := os.Getenv("FLEXPRICE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLEXPRICE_TEST_POSTGRES_DSN to run PostgreSQL repository tests")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, u.Scheme)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	schemaName := strings.ToLower(types.GenerateUUIDWithPrefix("trial_test"))
	_, err = db.Exec("CREATE SCHEMA " + pq.QuoteIdentifier(schemaName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec("DROP SCHEMA " + pq.QuoteIdentifier(schemaName) + " CASCADE")
		require.NoError(t, err)
	})
	query := u.Query()
	query.Set("search_path", schemaName)
	u.RawQuery = query.Encode()
	client, err := ent.Open("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "trial_test_tenant"), "trial_test_env")
	table := *migrate.SubscriptionsTable
	table.ForeignKeys = nil
	require.NoError(t, migrate.Create(ctx, client.Schema, []*schema.Table{&table}, migrate.WithForeignKeys(false)))
	log := logger.NewNoopLogger()
	database := postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil)
	repo := NewSubscriptionRepository(database, log, newFakeRedisCache()).(*subscriptionRepository)
	return ctx, database, repo
}

func TestSubscriptionUpdate_PersistsTrialBounds(t *testing.T) {
	ctx, database, repo := newSubscriptionTestRepository(t)
	start := time.Date(2026, 10, 15, 18, 41, 41, 5412000, time.UTC)

	for _, clear := range []bool{false, true} {
		name := "conversion"
		if clear {
			name = "clear bounds"
		}
		t.Run(name, func(t *testing.T) {
			original := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusTrialing,
				lo.ToPtr(start.Add(-time.Hour)), lo.ToPtr(start.AddDate(0, 0, 30)))
			require.NoError(t, repo.Create(ctx, original))
			updated := subscriptionTestFixture(ctx, original.ID, types.SubscriptionStatusIncomplete, lo.ToPtr(start.Add(-2*time.Hour)), &start)
			if clear {
				updated = subscriptionTestFixture(ctx, original.ID, types.SubscriptionStatusIncomplete, nil, nil)
			}
			require.NoError(t, database.WithTx(ctx, func(txCtx context.Context) error {
				return repo.Update(txCtx, updated)
			}))
			require.NoError(t, database.WithTx(ctx, func(txCtx context.Context) error {
				stored, err := repo.GetForUpdate(txCtx, original.ID)
				if err != nil {
					return err
				}
				require.Equal(t, updated.TrialStart, stored.TrialStart)
				require.Equal(t, updated.TrialEnd, stored.TrialEnd)
				require.Equal(t, updated.SubscriptionStatus, stored.SubscriptionStatus)
				return nil
			}))
		})
	}
}

func TestSubscriptionRepository_ActivatedAtIsSetOnceOnFirstActive(t *testing.T) {
	ctx, _, repo := newSubscriptionTestRepository(t)
	id := types.GenerateUUIDWithPrefix("subs")
	require.NoError(t, repo.Create(ctx, subscriptionTestFixture(ctx, id, types.SubscriptionStatusIncomplete, nil, nil)))

	var first *time.Time
	for _, status := range []types.SubscriptionStatus{
		types.SubscriptionStatusIncomplete,
		types.SubscriptionStatusActive,
		types.SubscriptionStatusIncomplete,
		types.SubscriptionStatusActive,
		types.SubscriptionStatusCancelled,
	} {
		sub, err := repo.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, first, sub.ActivatedAt)

		sub.SubscriptionStatus = status
		require.NoError(t, repo.Update(ctx, sub))

		stored, err := repo.Get(ctx, id)
		require.NoError(t, err)
		if first == nil && status == types.SubscriptionStatusActive {
			require.NotNil(t, stored.ActivatedAt)
			first = stored.ActivatedAt
		}
		require.Equal(t, first, stored.ActivatedAt)
	}

	active := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusActive, nil, nil)
	require.NoError(t, repo.Create(ctx, active))
	stored, err := repo.Get(ctx, active.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.ActivatedAt)
}

func TestSubscriptionRepository_OverdueSweepDatesUnstampedActivation(t *testing.T) {
	ctx, database, repo := newSubscriptionTestRepository(t)
	client := database.Writer(ctx)
	invoices, customers := *migrate.InvoicesTable, *migrate.CustomersTable
	invoices.ForeignKeys, customers.ForeignKeys = nil, nil
	require.NoError(t, migrate.Create(ctx, client.Schema, []*schema.Table{&invoices, &customers}, migrate.WithForeignKeys(false)))

	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	start := now.AddDate(0, -2, 0)
	trialEnd := start.AddDate(0, 0, 14)
	stamped := trialEnd.AddDate(0, 0, 3)
	for _, tc := range []struct {
		name        string
		activatedAt *time.Time
		want        time.Time
	}{
		{"missing date falls back to trial end", nil, trialEnd},
		{"existing date is kept", &stamped, stamped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusActive, &start, &trialEnd)
			sub.StartDate, sub.PaymentBehavior, sub.ActivatedAt = start, string(types.PaymentBehaviorAllowIncomplete), tc.activatedAt
			require.NoError(t, repo.Create(ctx, sub))
			if tc.activatedAt == nil {
				require.NoError(t, client.Subscription.UpdateOneID(sub.ID).ClearActivatedAt().Exec(ctx))
			}
			require.NoError(t, client.Invoice.Create().
				SetID(types.GenerateUUIDWithPrefix("inv")).
				SetTenantID(types.GetTenantID(ctx)).SetEnvironmentID(types.GetEnvironmentID(ctx)).
				SetCustomerID(sub.CustomerID).SetSubscriptionID(sub.ID).SetCurrency("usd").
				SetInvoiceType(types.InvoiceTypeSubscription).SetBillingReason(string(types.InvoiceBillingReasonSubscriptionCycle)).
				SetInvoiceStatus(types.InvoiceStatusFinalized).SetPaymentStatus(types.PaymentStatusFailed).
				SetAmountDue(decimal.NewFromInt(10)).SetAmountPaid(decimal.Zero).SetAmountRemaining(decimal.NewFromInt(10)).
				SetDueDate(now.AddDate(0, 0, -1)).
				Exec(ctx))

			ids, err := repo.MarkOverdueGatedSubscriptionsIncomplete(ctx, now, 7)
			require.NoError(t, err)
			require.Equal(t, []string{sub.ID}, ids)
			stored, err := repo.Get(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, types.SubscriptionStatusIncomplete, stored.SubscriptionStatus)
			require.NotNil(t, stored.ActivatedAt)
			require.True(t, tc.want.Equal(*stored.ActivatedAt), "got %s", stored.ActivatedAt)
		})
	}
}

// Invalidation must wait for the commit; a delete before it lets a concurrent read re-cache the old row.
func TestSubscriptionRepository_InvalidateCacheAfterCommit(t *testing.T) {
	tests := []struct {
		name            string
		inTx            bool
		finish          func(context.Context)
		wantCachedAfter bool
	}{
		{name: "no transaction deletes immediately"},
		{name: "commit deletes after commit", inTx: true, finish: types.RunPostCommitHooks},
		{name: "rollback keeps the committed row cached", inTx: true, finish: types.DiscardPostCommitHooks, wantCachedAfter: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redis := newFakeRedisCache()
			repo := &subscriptionRepository{redisCache: redis}
			ctx := entitlementCacheTestContext()
			if tt.inTx {
				ctx = types.WithPostCommitHooks(ctx)
			}
			keys := []string{
				cache.GenerateKey(ctx, cache.PrefixSubscription, "subs-1"),
				cache.GenerateKey(ctx, cache.PrefixSubscription, "subs-2"),
			}
			for _, key := range keys {
				redis.Set(ctx, key, "cached", 0)
			}

			repo.invalidateCache(ctx, "subs-1", "subs-2")

			for _, key := range keys {
				_, cached := redis.Get(ctx, key)
				require.Equal(t, tt.inTx, cached, "cache state before the transaction ends")
			}
			if tt.finish != nil {
				tt.finish(ctx)
			}
			for _, key := range keys {
				_, cached := redis.Get(ctx, key)
				require.Equal(t, tt.wantCachedAfter, cached, "cache state after the transaction ends")
			}
		})
	}
}

func TestSubscriptionRepository_ConcurrentReadBeforeCommit(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		name := "commit evicts old row refilled by outside reader"
		if rollback {
			name = "rollback preserves committed state"
		}
		t.Run(name, func(t *testing.T) {
			ctx, database, repo := newSubscriptionTestRepository(t)
			sub := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusIncomplete, nil, nil)
			require.NoError(t, repo.Create(ctx, sub))
			rollbackErr := errors.New("roll back activation")
			err := database.WithTx(ctx, func(txCtx context.Context) error {
				lockedSub, err := repo.GetForUpdate(txCtx, sub.ID)
				if err != nil {
					return err
				}
				lockedSub.SubscriptionStatus = types.SubscriptionStatusActive
				if err := repo.Update(txCtx, lockedSub); err != nil {
					return err
				}
				uncommitted, err := repo.Get(txCtx, sub.ID)
				require.NoError(t, err)
				require.Equal(t, types.SubscriptionStatusActive, uncommitted.SubscriptionStatus)
				require.Nil(t, repo.GetCache(ctx, sub.ID), "uncommitted state must not enter the shared cache")

				// A cache miss outside the open transaction reads the previously committed row.
				repo.DeleteCache(ctx, sub.ID)
				outside, err := repo.Get(ctx, sub.ID)
				require.NoError(t, err)
				require.Equal(t, types.SubscriptionStatusIncomplete, outside.SubscriptionStatus)
				require.Equal(t, types.SubscriptionStatusIncomplete, repo.GetCache(ctx, sub.ID).SubscriptionStatus)

				// Mutation paths explicitly lock instead of trusting that cached snapshot.
				current, err := repo.GetForUpdate(txCtx, sub.ID)
				require.NoError(t, err)
				require.Equal(t, types.SubscriptionStatusActive, current.SubscriptionStatus)
				if rollback {
					return rollbackErr
				}
				return nil
			})
			wantStatus := types.SubscriptionStatusActive
			if rollback {
				require.ErrorIs(t, err, rollbackErr)
				wantStatus = types.SubscriptionStatusIncomplete
			} else {
				require.NoError(t, err)
				require.Nil(t, repo.GetCache(ctx, sub.ID))
			}
			stored, err := repo.Get(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, wantStatus, stored.SubscriptionStatus)
		})
	}
}

func TestSubscriptionRepository_GetTimezone(t *testing.T) {
	ctx, database, repo := newSubscriptionTestRepository(t)
	sub := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusIncomplete, nil, nil)
	sub.Timezone = "Asia/Kolkata"
	require.NoError(t, repo.Create(ctx, sub))
	timezone, err := repo.GetTimezone(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, sub.Timezone, timezone)
	require.Nil(t, repo.GetCache(ctx, sub.ID), "timezone lookup must not fill the entity cache")

	cached := *sub
	cached.Timezone = "UTC"
	repo.SetCache(ctx, &cached)
	timezone, err = repo.GetTimezone(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, sub.Timezone, timezone, "timezone lookup must not use the entity cache")
	require.Equal(t, "UTC", repo.GetCache(ctx, sub.ID).Timezone, "timezone lookup must not replace the entity cache")

	for _, otherCtx := range []context.Context{
		types.SetTenantID(ctx, "another_tenant"),
		types.SetEnvironmentID(ctx, "another_environment"),
	} {
		_, err := repo.GetTimezone(otherCtx, sub.ID)
		require.True(t, ierr.IsNotFound(err), "timezone lookup must remain tenant/environment scoped")
	}
	_, err = repo.GetTimezone(ctx, "missing")
	require.True(t, ierr.IsNotFound(err))
	require.NoError(t, database.WithTx(ctx, func(txCtx context.Context) error {
		return repo.Delete(txCtx, sub.ID)
	}))
	_, err = repo.GetTimezone(ctx, sub.ID)
	require.True(t, ierr.IsNotFound(err), "archived subscriptions must not be returned")
}

func TestSubscriptionRepository_SetCacheSkipsTransaction(t *testing.T) {
	ctx, database, repo := newSubscriptionTestRepository(t)
	sub := subscriptionTestFixture(ctx, types.GenerateUUIDWithPrefix("subs"), types.SubscriptionStatusActive, nil, nil)
	require.NoError(t, database.WithTx(ctx, func(txCtx context.Context) error {
		repo.SetCache(txCtx, sub)
		require.Nil(t, repo.GetCache(ctx, sub.ID))
		return nil
	}))
	require.Nil(t, repo.GetCache(ctx, sub.ID))
	repo.SetCache(ctx, sub)
	require.Nil(t, repo.GetCache(ctx, sub.ID), "an active entry cached before activated_at existed must be a miss")
	sub.ActivatedAt = &sub.StartDate
	repo.SetCache(ctx, sub)
	require.NotNil(t, repo.GetCache(ctx, sub.ID))
}

func subscriptionTestFixture(ctx context.Context, id string, status types.SubscriptionStatus, trialStart, trialEnd *time.Time) *domainSub.Subscription {
	start := time.Date(2026, 10, 15, 18, 41, 41, 5412000, time.UTC)
	return &domainSub.Subscription{
		ID: id, CustomerID: "customer", PlanID: "plan", Currency: "usd",
		SubscriptionStatus: status, SubscriptionType: types.SubscriptionTypeStandalone,
		StartDate: start.Add(-time.Hour), BillingAnchor: start,
		CurrentPeriodStart: start, CurrentPeriodEnd: start.AddDate(0, 1, 0),
		TrialStart: trialStart, TrialEnd: trialEnd,
		BillingCadence: types.BILLING_CADENCE_RECURRING,
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BillingCycle: types.BillingCycleAnniversary, Timezone: "UTC",
		PaymentBehavior:  string(types.PaymentBehaviorDefaultActive),
		CollectionMethod: string(types.CollectionMethodChargeAutomatically),
		PauseStatus:      types.PauseStatusNone, ProrationBehavior: types.ProrationBehaviorNone,
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
}
