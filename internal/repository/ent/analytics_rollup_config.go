package ent

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	cfg "github.com/flexprice/flexprice/ent/analyticsrollupconfig"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

const rollupConfigTTL = 10 * time.Minute

type rollupConfigRepository struct {
	client postgres.IClient
	cache  cache.BaseCache
}

func NewRollupConfigRepository(client postgres.IClient, shared cache.BaseCache) usageanalytics.RollupConfigRepository {
	return &rollupConfigRepository{client: client, cache: shared}
}

type rollupCacheEntry struct {
	Config *usageanalytics.RollupConfig
}

func (r *rollupConfigRepository) LookupForIngestion(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	if r.cache == nil || r.client.TxFromContext(ctx) != nil {
		return r.Lookup(types.WithForceWriter(ctx))
	}
	key := cache.GenerateKey(ctx, cache.PrefixAnalyticsRollupConfig)
	cacheCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if value, found := r.cache.Get(cacheCtx, key); found {
		if config, ok := cache.UnmarshalCacheValue[rollupCacheEntry](value); ok {
			return config.Config, nil
		}
	}
	// A lagging replica could refill the cache with a just-archived configuration.
	config, err := r.Lookup(types.WithForceWriter(ctx))
	if err != nil {
		return nil, err
	}
	// The envelope also represents a cached miss when serialized by Redis.
	if cacheCtx.Err() == nil {
		r.cache.Set(cacheCtx, key, rollupCacheEntry{Config: config}, rollupConfigTTL)
	}
	return config, nil
}

func (r *rollupConfigRepository) invalidateAfterCommit(ctx context.Context) {
	key := cache.GenerateKey(ctx, cache.PrefixAnalyticsRollupConfig)
	if r.cache == nil {
		return
	}
	afterCommit(ctx, func() {
		purge, cancel := context.WithTimeout(context.WithoutCancel(ctx), 200*time.Millisecond)
		defer cancel()
		r.cache.Delete(purge, key)
	})
}

func (r *rollupConfigRepository) Lookup(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	span := StartRepositorySpan(ctx, "analytics_rollup_config", "lookup", nil)
	defer FinishSpan(span)

	row, err := r.client.Reader(ctx).AnalyticsRollupConfig.Query().Where(
		cfg.TenantID(types.GetTenantID(ctx)),
		cfg.EnvironmentID(types.GetEnvironmentID(ctx)),
		cfg.StatusIn(string(types.StatusPublished), string(types.StatusArchived)),
	).
		Only(ctx)
	if ent.IsNotFound(err) {
		SetSpanSuccess(span)
		return nil, nil
	}
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to load analytics rollup configuration").Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)

	return usageanalytics.RollupConfigFromEnt(row), nil
}

func (r *rollupConfigRepository) Create(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	span := StartRepositorySpan(ctx, "analytics_rollup_config", "create", nil)
	defer FinishSpan(span)

	row, err := r.client.Writer(ctx).AnalyticsRollupConfig.Create().
		SetID(c.ID).
		SetTenantID(types.GetTenantID(ctx)).
		SetEnvironmentID(types.GetEnvironmentID(ctx)).
		SetPropertyMappings(c.PropertyMappings).
		SetNillableLiveIngestionFrom(c.LiveIngestionFrom).
		SetCreatedBy(c.CreatedBy).
		SetUpdatedBy(c.UpdatedBy).
		SetCreatedAt(c.CreatedAt).
		SetUpdatedAt(c.UpdatedAt).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			return nil, ierr.WithError(err).WithHint("Rollup configuration already exists").Mark(ierr.ErrAlreadyExists)
		}
		return nil, ierr.WithError(err).WithHint("Failed to create rollup configuration").Mark(ierr.ErrDatabase)
	}

	r.invalidateAfterCommit(ctx)
	SetSpanSuccess(span)

	return usageanalytics.RollupConfigFromEnt(row), nil
}

func (r *rollupConfigRepository) UpdateRollupState(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	span := StartRepositorySpan(ctx, "analytics_rollup_config", "update_rollup_state", map[string]any{"id": c.ID})
	defer FinishSpan(span)

	update := r.client.Writer(ctx).AnalyticsRollupConfig.UpdateOneID(c.ID).
		Where(
			cfg.TenantID(types.GetTenantID(ctx)),
			cfg.EnvironmentID(types.GetEnvironmentID(ctx)),
			cfg.Version(c.Version),
		).
		SetBackfillComplete(false).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetUpdatedAt(clock.Now()).
		SetStatus(string(c.Status)).
		AddVersion(1)

	if c.Status == types.StatusArchived {
		update.ClearLiveIngestionFrom()
	} else {
		update.SetNillableLiveIngestionFrom(c.LiveIngestionFrom)
	}

	row, err := update.Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).WithHint("Reload the rollup configuration before saving").Mark(ierr.ErrVersionConflict)
		}
		return nil, ierr.WithError(err).WithHint("Failed to update rollup configuration").Mark(ierr.ErrDatabase)
	}

	r.invalidateAfterCommit(ctx)
	SetSpanSuccess(span)

	return usageanalytics.RollupConfigFromEnt(row), nil
}

func (r *rollupConfigRepository) MarkBackfilled(ctx context.Context, id string, version int64) error {
	span := StartRepositorySpan(ctx, "analytics_rollup_config", "mark_backfilled", nil)
	defer FinishSpan(span)

	err := r.client.Writer(ctx).AnalyticsRollupConfig.UpdateOneID(id).
		Where(
			cfg.TenantID(types.GetTenantID(ctx)),
			cfg.EnvironmentID(types.GetEnvironmentID(ctx)),
			cfg.Version(version),
			cfg.Status(string(types.StatusPublished)),
		).
		SetBackfillComplete(true).
		Exec(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.ErrVersionConflict
		}
		return ierr.WithError(err).WithHint("Failed to publish analytics backfill").Mark(ierr.ErrDatabase)
	}

	r.invalidateAfterCommit(ctx)
	SetSpanSuccess(span)

	return nil
}
