package ent

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/ent"
	cfg "github.com/flexprice/flexprice/ent/analyticsrollupconfig"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

const rollupConfigTTL = 10 * time.Minute

type rollupConfigRepository struct {
	client postgres.IClient
	cache  cache.InMemoryCache
}

func NewRollupConfigRepository(client postgres.IClient, memory cache.InMemoryCache) usageanalytics.RollupConfigRepository {
	return &rollupConfigRepository{client: client, cache: memory}
}

func (r *rollupConfigRepository) LookupForIngestion(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	if r.client.TxFromContext(ctx) != nil {
		return r.Lookup(ctx)
	}
	key := cache.GenerateKey(ctx, cache.PrefixAnalyticsRollupConfig)
	if value, found := r.cache.ForceCacheGet(ctx, key); found {
		if config, ok := value.(*usageanalytics.RollupConfig); ok {
			return config, nil
		}
	}
	config, err := r.Lookup(ctx)
	if err != nil {
		return nil, err
	}
	// Cache typed nils too, so unconfigured environments avoid a lookup per batch.
	r.cache.ForceCacheSet(ctx, key, config, rollupConfigTTL)
	return config, nil
}

func (r *rollupConfigRepository) invalidateAfterCommit(ctx context.Context) {
	key := cache.GenerateKey(ctx, cache.PrefixAnalyticsRollupConfig)
	afterCommit(ctx, func() { r.cache.ForceCacheDelete(ctx, key) })
}

func (r *rollupConfigRepository) Lookup(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	span := StartRepositorySpan(ctx, "analytics_rollup_config", "lookup", nil)
	defer FinishSpan(span)
	row, err := r.client.Reader(ctx).AnalyticsRollupConfig.Query().Where(
		cfg.TenantID(types.GetTenantID(ctx)), cfg.EnvironmentID(types.GetEnvironmentID(ctx)),
		cfg.StatusIn(string(types.StatusPublished), string(types.StatusArchived))).Only(ctx)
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
		SetID(c.ID).SetTenantID(types.GetTenantID(ctx)).SetEnvironmentID(types.GetEnvironmentID(ctx)).
		SetPropertySlots(c.PropertySlots).
		SetCreatedBy(c.CreatedBy).SetUpdatedBy(c.UpdatedBy).SetCreatedAt(c.CreatedAt).SetUpdatedAt(c.UpdatedAt).Save(ctx)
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

func (r *rollupConfigRepository) SetLifecycle(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	span := StartRepositorySpan(ctx, "analytics_rollup_config", "set_lifecycle", map[string]any{"id": c.ID})
	defer FinishSpan(span)
	row, err := r.client.Writer(ctx).AnalyticsRollupConfig.UpdateOneID(c.ID).
		Where(cfg.TenantID(types.GetTenantID(ctx)), cfg.EnvironmentID(types.GetEnvironmentID(ctx)), cfg.Version(c.Version)).
		SetUpdatedBy(c.UpdatedBy).SetUpdatedAt(c.UpdatedAt).SetStatus(string(c.Status)).AddVersion(1).Save(ctx)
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
