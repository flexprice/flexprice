package ent

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/migrate"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	domainCoupon "github.com/flexprice/flexprice/internal/domain/coupon"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// noopRedisCache is a minimal no-op cache.RedisCache implementation used only
// to satisfy NewCouponRepository's constructor signature in this test file.
// Cannot use testutil.NewInMemoryRedis() here: internal/testutil imports
// internal/repository/ent (via webhook/publisher), so importing testutil from
// a _test.go file in this package would create an import cycle.
type noopRedisCache struct{}

func (noopRedisCache) IsEnabled() bool                                     { return false }
func (noopRedisCache) IsRedisCache() bool                                  { return true }
func (noopRedisCache) Get(_ context.Context, _ string) (interface{}, bool) { return nil, false }
func (noopRedisCache) Set(_ context.Context, _ string, _ interface{}, _ time.Duration) {
}
func (noopRedisCache) Delete(_ context.Context, _ string)         {}
func (noopRedisCache) DeleteByPrefix(_ context.Context, _ string) {}
func (noopRedisCache) Flush(_ context.Context)                    {}
func (noopRedisCache) ForceCacheGet(_ context.Context, _ string) (interface{}, bool) {
	return nil, false
}
func (noopRedisCache) ForceCacheSet(_ context.Context, _ string, _ interface{}, _ time.Duration) {
}
func (noopRedisCache) ForceCacheDelete(_ context.Context, _ string) {}
func (noopRedisCache) DeleteBulk(_ context.Context, _ []string)     {}
func (noopRedisCache) ForceCacheGetWithTTL(_ context.Context, _ string) (interface{}, time.Duration, bool) {
	return nil, 0, false
}

func (noopRedisCache) Incr(_ context.Context, _ string, _ time.Duration) (int64, error) {
	return 0, nil
}

func (noopRedisCache) TrySetNX(_ context.Context, _ string, _ interface{}, _ time.Duration) (bool, error) {
	return false, nil
}

func (noopRedisCache) ForceCacheGetWithError(_ context.Context, _ string) (interface{}, bool, error) {
	return nil, false, nil
}

var _ cache.RedisCache = noopRedisCache{}

// newRealPostgresTestClient builds a real postgres.IClient backed by an actual
// Postgres instance (as opposed to testutil.MockPostgresClient, which never
// hits a real database and therefore cannot exercise a WHERE-clause-level
// atomic guard or real concurrent transaction/connection behavior).
//
// Configuration comes from FLEXPRICE_TEST_POSTGRES_* env vars, defaulting to
// localhost:55432 (an ad-hoc local Postgres instance with Ent-generated
// schema migrated, used to develop/verify this fix — the flexprice
// docker-compose "postgres" service normally binds host port 5432, which was
// occupied by an unrelated project's container in this environment).
//
// This repo has no pre-existing real-DB test harness under
// internal/repository/ent/ (no *_test.go files existed there before this
// change) — this is the harness this task introduces. The test skips
// (instead of failing) when no reachable Postgres is configured, so it does
// not break `make test` / CI runs without a live database.
func newRealPostgresTestClient(t *testing.T) postgres.IClient {
	t.Helper()

	host := envOrDefault("FLEXPRICE_TEST_POSTGRES_HOST", "localhost")
	port := envOrDefault("FLEXPRICE_TEST_POSTGRES_PORT", "55432")
	user := envOrDefault("FLEXPRICE_TEST_POSTGRES_USER", "flexprice")
	password := envOrDefault("FLEXPRICE_TEST_POSTGRES_PASSWORD", "flexprice123")
	dbname := envOrDefault("FLEXPRICE_TEST_POSTGRES_DBNAME", "flexprice")
	sslmode := envOrDefault("FLEXPRICE_TEST_POSTGRES_SSLMODE", "disable")

	dsn := "host=" + host + " port=" + port + " user=" + user +
		" password=" + password + " dbname=" + dbname + " sslmode=" + sslmode

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Skipf("skipping: real Postgres test DB not reachable at %s:%s (%v)", host, port, err)
		return nil
	}
	if err := db.Ping(); err != nil {
		t.Skipf("skipping: real Postgres test DB not reachable at %s:%s (%v)", host, port, err)
		return nil
	}

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(drv))

	t.Cleanup(func() {
		_ = client.Close()
	})

	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)

	return postgres.NewClient(&postgres.EntClients{
		Writer:    client,
		Reader:    client,
		HasReader: false,
	}, log, nil)
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func newTestCouponRepository(t *testing.T) domainCoupon.Repository {
	t.Helper()
	client := newRealPostgresTestClient(t)
	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)
	return NewCouponRepository(client, log, noopRedisCache{})
}

func testCouponContext() context.Context {
	ctx := context.Background()
	ctx = types.SetTenantID(ctx, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, types.DefaultUserID)
	return ctx
}

func newTestCoupon(name string, maxRedemptions *int) *domainCoupon.Coupon {
	ctx := testCouponContext()
	pct := decimal.NewFromInt(10)
	c := &domainCoupon.Coupon{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON),
		Name:           name,
		Type:           types.CouponTypePercentage,
		Cadence:        types.CouponCadenceOnce,
		PercentageOff:  &pct,
		MaxRedemptions: maxRedemptions,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	c.Status = types.StatusPublished
	return c
}

func TestIncrementRedemptions_RespectsMaxRedemptions(t *testing.T) {
	repo := newTestCouponRepository(t)
	ctx := testCouponContext()

	maxRedemptions := 1
	c := newTestCoupon("race-test", &maxRedemptions)
	require.NoError(t, repo.Create(ctx, c))

	// First increment should succeed (0 < 1)
	err1 := repo.IncrementRedemptions(ctx, c.ID, &maxRedemptions)
	require.NoError(t, err1)

	// Second increment should fail — already at max
	err2 := repo.IncrementRedemptions(ctx, c.ID, &maxRedemptions)
	require.Error(t, err2)
	require.True(t, ierr.IsValidation(err2), "expected a validation-class error when limit reached, got: %v", err2)

	got, err := repo.Get(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalRedemptions, "total_redemptions must not exceed max_redemptions")
}

func TestIncrementRedemptions_ConcurrentRequestsRespectLimit(t *testing.T) {
	repo := newTestCouponRepository(t)
	ctx := testCouponContext()

	maxRedemptions := 1
	c := newTestCoupon("concurrent-race-test", &maxRedemptions)
	require.NoError(t, repo.Create(ctx, c))

	const n = 5
	var wg sync.WaitGroup
	results := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = repo.IncrementRedemptions(ctx, c.ID, &maxRedemptions)
		}(i)
	}
	wg.Wait()

	successCount := 0
	for _, err := range results {
		if err == nil {
			successCount++
			continue
		}
		require.True(t, ierr.IsValidation(err),
			"expected losing increment to return a validation error (limit reached), got: %v", err)
	}
	require.Equal(t, 1, successCount, "exactly one concurrent increment should succeed under max_redemptions=1")

	got, err := repo.Get(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalRedemptions)
}

func TestIncrementRedemptions_UnlimitedCouponAlwaysSucceeds(t *testing.T) {
	repo := newTestCouponRepository(t)
	ctx := testCouponContext()

	c := newTestCoupon("unlimited-test", nil)
	require.NoError(t, repo.Create(ctx, c))

	for i := 0; i < 3; i++ {
		require.NoError(t, repo.IncrementRedemptions(ctx, c.ID, nil))
	}

	got, err := repo.Get(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, 3, got.TotalRedemptions)
}

func (noopRedisCache) GetBulk(_ context.Context, keys []string) (map[string]interface{}, []string) {
	return nil, keys
}

func (noopRedisCache) HSetIncrementBulk(context.Context, []cache.HashIncrement) error { return nil }
func (noopRedisCache) SetMaxBulk(context.Context, []cache.MaxScore) error             { return nil }
func (noopRedisCache) GetHashBulk(context.Context, []string) ([]map[string]string, error) {
	return nil, nil
}
func (noopRedisCache) GetMaxBulk(context.Context, []string) ([]map[string]float64, error) {
	return nil, nil
}

// FLEXPRICE_TEST_POSTGRES_DSN must be a PostgreSQL URL; each run uses an isolated schema.
func newCouponCacheTestRepository(t *testing.T) (context.Context, postgres.IClient, domainCoupon.Repository) {
	t.Helper()
	dsn := os.Getenv("FLEXPRICE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLEXPRICE_TEST_POSTGRES_DSN to run PostgreSQL repository tests")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	schemaName := strings.ToLower(types.GenerateUUIDWithPrefix("coupon_test"))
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

	ctx := testCouponContext()
	require.NoError(t, migrate.Create(ctx, client.Schema, []*schema.Table{migrate.CouponsTable}, migrate.WithForeignKeys(false)))

	log := logger.NewNoopLogger()
	database := postgres.NewClient(&postgres.EntClients{Writer: client, Reader: client}, log, nil)
	return ctx, database, NewCouponRepository(database, log, newFakeRedisCache())
}

// A redemption counted inside a transaction must not reach the cache until that transaction commits.
func TestIncrementRedemptions_CacheFollowsTransactionOutcome(t *testing.T) {
	tests := []struct {
		name            string
		rollback        bool
		wantRedemptions int
	}{
		{name: "rollback keeps the committed count", rollback: true, wantRedemptions: 0},
		{name: "commit shows the new count", wantRedemptions: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, database, repo := newCouponCacheTestRepository(t)
			maxRedemptions := 5
			c := newTestCoupon("cache-tx-test", &maxRedemptions)
			require.NoError(t, repo.Create(ctx, c))

			cached, err := repo.Get(ctx, c.ID)
			require.NoError(t, err)
			require.Equal(t, 0, cached.TotalRedemptions)

			errPaymentFailed := errors.New("payment failed")
			err = database.WithTx(ctx, func(txCtx context.Context) error {
				if err := repo.IncrementRedemptions(txCtx, c.ID, &maxRedemptions); err != nil {
					return err
				}
				inTx, err := repo.Get(txCtx, c.ID)
				if err != nil {
					return err
				}
				require.Equal(t, 1, inTx.TotalRedemptions, "the transaction sees its own redemption")
				if tt.rollback {
					return errPaymentFailed
				}
				return nil
			})
			if tt.rollback {
				require.ErrorIs(t, err, errPaymentFailed)
			} else {
				require.NoError(t, err)
			}

			got, err := repo.Get(ctx, c.ID)
			require.NoError(t, err)
			require.Equal(t, tt.wantRedemptions, got.TotalRedemptions)
		})
	}
}

// rowsAffectedDriver reports one updated row for every write and fails every read.
type rowsAffectedDriver struct{ stubDriver }

func (d *rowsAffectedDriver) Exec(_ context.Context, _ string, _ any, v any) error {
	if res, ok := v.(*sql.Result); ok {
		*res = driverRowsAffected(1)
	}
	return nil
}

type driverRowsAffected int64

func (n driverRowsAffected) LastInsertId() (int64, error) { return 0, nil }
func (n driverRowsAffected) RowsAffected() (int64, error) { return int64(n), nil }

func newCachedCouponRepo(t *testing.T) (*couponRepository, *rowsAffectedDriver, context.Context) {
	t.Helper()
	log, err := logger.NewLogger(&config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
	})
	require.NoError(t, err)

	drv := &rowsAffectedDriver{}
	repo := &couponRepository{
		client:     &stubClient{ent: ent.NewClient(ent.Driver(drv))},
		log:        log,
		redisCache: newFakeRedisCache(),
	}
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1")
	repo.SetCache(ctx, &domainCoupon.Coupon{ID: "coupon_1", TotalRedemptions: 0})
	require.NotNil(t, repo.GetCache(ctx, "coupon_1"))
	return repo, drv, ctx
}

func TestCouponGet_CacheOnlyOutsideTx(t *testing.T) {
	t.Run("outside a transaction the cached coupon is returned", func(t *testing.T) {
		repo, drv, ctx := newCachedCouponRepo(t)

		c, err := repo.Get(ctx, "coupon_1")

		require.NoError(t, err)
		require.Equal(t, "coupon_1", c.ID)
		require.Equal(t, 0, drv.queries)
	})

	t.Run("inside a transaction the database is read", func(t *testing.T) {
		repo, drv, ctx := newCachedCouponRepo(t)

		_, err := repo.Get(context.WithValue(ctx, txFlagKey{}, true), "coupon_1")

		require.Error(t, err)
		require.Equal(t, 1, drv.queries)
	})
}

func TestCouponIncrementRedemptions_InvalidatesCacheOnlyAfterCommit(t *testing.T) {
	tests := []struct {
		name        string
		finish      func(context.Context)
		wantCleared bool
	}{
		{name: "rollback keeps the cached coupon", finish: types.DiscardPostCommitHooks},
		{name: "commit clears the cached coupon", finish: types.RunPostCommitHooks, wantCleared: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, _, ctx := newCachedCouponRepo(t)
			txCtx := types.WithPostCommitHooks(context.WithValue(ctx, txFlagKey{}, true))

			require.NoError(t, repo.IncrementRedemptions(txCtx, "coupon_1", nil))
			require.NotNil(t, repo.GetCache(ctx, "coupon_1"), "the cache is untouched before the transaction ends")

			tt.finish(txCtx)

			require.Equal(t, tt.wantCleared, repo.GetCache(ctx, "coupon_1") == nil)
		})
	}
}
