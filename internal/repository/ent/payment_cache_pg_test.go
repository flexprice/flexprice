//go:build pgintegration

package ent

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	domainPayment "github.com/flexprice/flexprice/internal/domain/payment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// A cached payment can hold a status older than the row: an asynchronous reader can fill
// the cache after a write has invalidated it. These tests plant that stale copy and check
// that status-conditioned writes are not decided by it. Run with:
//
//	go test -tags pgintegration ./internal/repository/ent -run TestPaymentRepository_StaleCache
func newPaymentCacheTestRepo(t *testing.T) (context.Context, *paymentRepository, *fakeRedisCache) {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	redis := newFakeRedisCache()
	repo := NewPaymentRepository(client, log, redis).(*paymentRepository)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_paycache_test")
	return ctx, repo, redis
}

// createPendingPaymentWithStaleCache stores a PENDING payment and caches an INITIATED copy of it.
func createPendingPaymentWithStaleCache(t *testing.T, ctx context.Context, repo *paymentRepository) *domainPayment.Payment {
	t.Helper()
	id := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT)
	p := &domainPayment.Payment{
		ID:                id,
		IdempotencyKey:    id,
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		Amount:            decimal.RequireFromString("7.99"),
		Currency:          "usd",
		PaymentStatus:     types.PaymentStatusPending,
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, repo.Create(ctx, p))

	stale := *p
	stale.PaymentStatus = types.PaymentStatusInitiated
	repo.SetCache(ctx, &stale)
	return p
}

func TestPaymentRepository_StaleCache_ForceWriterGetReadsRowAndLeavesCache(t *testing.T) {
	ctx, repo, redis := newPaymentCacheTestRepo(t)
	p := createPendingPaymentWithStaleCache(t, ctx, repo)
	cacheKey := cache.GenerateKey(ctx, cache.PrefixPayment, p.ID)
	staleEntry := redis.store[cacheKey]

	got, err := repo.Get(types.WithForceWriter(ctx), p.ID)
	require.NoError(t, err)
	require.Equal(t, types.PaymentStatusPending, got.PaymentStatus)
	require.Equal(t, staleEntry, redis.store[cacheKey], "a forced-writer read must not fill the cache")
}

func TestPaymentRepository_StaleCache_ConflictDropsCachedCopy(t *testing.T) {
	ctx, repo, redis := newPaymentCacheTestRepo(t)
	p := createPendingPaymentWithStaleCache(t, ctx, repo)
	cacheKey := cache.GenerateKey(ctx, cache.PrefixPayment, p.ID)

	stale, err := repo.Get(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, types.PaymentStatusInitiated, stale.PaymentStatus)

	stale.PaymentStatus = types.PaymentStatusSucceeded
	err = repo.UpdateWithExpectedStatus(ctx, stale, types.PaymentStatusInitiated)
	require.True(t, ierr.IsVersionConflict(err), "expected a version conflict, got %v", err)

	_, cached := redis.store[cacheKey]
	require.False(t, cached, "a conflict must drop the cached copy so a retry re-reads the row")

	reread, err := repo.Get(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, types.PaymentStatusPending, reread.PaymentStatus)
}
