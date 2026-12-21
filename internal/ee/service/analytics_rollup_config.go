package service

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

const rollupConfigTTL = 10 * time.Second

type AnalyticsRollupConfigService interface {
	Create(context.Context, dto.CreateAnalyticsRollupConfig) (*usageanalytics.RollupConfig, error)
	Get(context.Context) (*usageanalytics.RollupConfig, error)
	Update(context.Context, dto.UpdateAnalyticsRollupConfig) (*usageanalytics.RollupConfig, error)
	Delete(context.Context) error
}

type analyticsRollupConfigService struct {
	repo  usageanalytics.RollupConfigRepository
	cache cache.InMemoryCache
}

func NewAnalyticsRollupConfigService(repo usageanalytics.RollupConfigRepository, memory cache.InMemoryCache) AnalyticsRollupConfigService {
	return &analyticsRollupConfigService{repo: repo, cache: memory}
}

func rollupConfigKey(ctx context.Context) string {
	return cache.GenerateKey(ctx, "analytics_rollup_config:v1")
}

func validateRollupScope(ctx context.Context) error {
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return ierr.Validationf("tenant and environment are required")
	}
	return nil
}

func validateRollupSlots(slots map[string]string) error {
	if len(slots) > 8 || slots == nil {
		return ierr.Validationf("provide property_slots with up to eight mappings")
	}
	seen := make(map[string]bool, len(slots))
	for slot, name := range slots {
		if len(slot) != 2 || slot[0] != 'f' || slot[1] < '1' || slot[1] > '8' {
			return ierr.Validationf("property slots must be f1 through f8")
		}
		if strings.TrimSpace(name) == "" || seen[name] {
			return ierr.Validationf("property names must be non-empty and distinct")
		}
		if _, err := usageanalytics.ParseKey("properties." + name); err != nil {
			return err
		}
		seen[name] = true
	}
	return nil
}

func (s *analyticsRollupConfigService) Get(ctx context.Context) (*usageanalytics.RollupConfig, error) {
	if err := validateRollupScope(ctx); err != nil {
		return nil, err
	}
	c, err := s.repo.Lookup(ctx)
	if err != nil {
		return nil, err
	}
	if c == nil || c.Status != types.StatusPublished {
		return nil, ierr.NewError("rollup configuration not found").Mark(ierr.ErrNotFound)
	}
	return c, nil
}

func (s *analyticsRollupConfigService) Create(ctx context.Context, req dto.CreateAnalyticsRollupConfig) (*usageanalytics.RollupConfig, error) {
	if err := validateRollupScope(ctx); err != nil {
		return nil, err
	}
	if err := validateRollupSlots(req.PropertySlots); err != nil {
		return nil, err
	}
	prev, err := s.repo.Lookup(ctx)
	if err != nil {
		return nil, err
	}
	if prev != nil {
		if prev.Status != types.StatusArchived {
			return nil, ierr.NewError("rollup configuration already exists").Mark(ierr.ErrAlreadyExists)
		}
		return s.replace(ctx, prev, req)
	}
	c, err := s.repo.Create(ctx, &usageanalytics.RollupConfig{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig), EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel: types.GetDefaultBaseModel(ctx), Enabled: req.Enabled, Version: 1,
		PropertySlots: maps.Clone(req.PropertySlots), SlotActivatedAt: map[string]time.Time{},
	})
	if err == nil {
		s.cache.ForceCacheDelete(ctx, rollupConfigKey(ctx))
	}
	return c, err
}

func (s *analyticsRollupConfigService) Update(ctx context.Context, req dto.UpdateAnalyticsRollupConfig) (*usageanalytics.RollupConfig, error) {
	c, err := s.Get(ctx)
	if err != nil {
		return nil, err
	}
	if c.Version != req.Version {
		return nil, ierr.NewError("reload the rollup configuration before saving").Mark(ierr.ErrVersionConflict)
	}
	if err := validateRollupSlots(req.PropertySlots); err != nil {
		return nil, err
	}
	return s.replace(ctx, c, req.CreateAnalyticsRollupConfig)
}

func (s *analyticsRollupConfigService) replace(ctx context.Context, c *usageanalytics.RollupConfig, req dto.CreateAnalyticsRollupConfig) (*usageanalytics.RollupConfig, error) {
	for slot, name := range c.PropertySlots {
		if req.PropertySlots[slot] != name {
			return nil, ierr.Validationf("cannot remove or reassign historical slot %s", slot)
		}
	}
	// Initial slots cover historical imports. Allow workers to expire cached mappings before new slots take effect.
	active := clock.Now().UTC().Add(rollupConfigTTL).Truncate(time.Second).Add(time.Second)
	for slot := range req.PropertySlots {
		if _, exists := c.PropertySlots[slot]; !exists {
			c.SlotActivatedAt[slot] = active
		}
	}
	c.Status = types.StatusPublished
	c.Enabled = req.Enabled
	c.PropertySlots = maps.Clone(req.PropertySlots)
	return s.save(ctx, c)
}

func (s *analyticsRollupConfigService) save(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	c.UpdatedBy = types.GetUserID(ctx)
	c.UpdatedAt = clock.Now()
	updated, err := s.repo.Update(ctx, c)
	if err == nil {
		s.cache.ForceCacheDelete(ctx, rollupConfigKey(ctx))
	}
	return updated, err
}

func (s *analyticsRollupConfigService) Delete(ctx context.Context) error {
	c, err := s.Get(ctx)
	if err != nil {
		return err
	}
	c.Status = types.StatusArchived
	c.Enabled = false
	_, err = s.save(ctx, c)
	return err
}
