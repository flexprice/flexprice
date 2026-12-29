package service

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type AnalyticsRollupConfigService interface {
	Create(context.Context, map[string]string) (*usageanalytics.RollupConfig, error)
	Get(context.Context) (*usageanalytics.RollupConfig, error)
	Delete(context.Context) error
}

type analyticsRollupConfigService struct {
	repo usageanalytics.RollupConfigRepository
}

func NewAnalyticsRollupConfigService(repo usageanalytics.RollupConfigRepository) AnalyticsRollupConfigService {
	return &analyticsRollupConfigService{repo: repo}
}

func validateRollupScope(ctx context.Context) error {
	if types.GetTenantID(ctx) == "" || types.GetEnvironmentID(ctx) == "" {
		return ierr.Validationf("tenant and environment are required")
	}
	return nil
}

// rollupSlotNumber returns the one-based column number, or zero for an invalid slot.
func rollupSlotNumber(slot string) int {
	digit, ok := strings.CutPrefix(slot, "property_")
	if !ok || len(digit) != 1 || digit[0] < '1' || digit[0] > '8' {
		return 0
	}
	return int(digit[0] - '0')
}

func validateRollupSlots(slots map[string]string) error {
	if len(slots) > 8 || slots == nil {
		return ierr.Validationf("provide property_slots with up to eight mappings")
	}
	seen := make(map[string]bool, len(slots))
	for slot, name := range slots {
		if rollupSlotNumber(slot) == 0 {
			return ierr.Validationf("property slots must be property_1 through property_8")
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

func (s *analyticsRollupConfigService) Create(ctx context.Context, slots map[string]string) (*usageanalytics.RollupConfig, error) {
	if err := validateRollupScope(ctx); err != nil {
		return nil, err
	}
	if err := validateRollupSlots(slots); err != nil {
		return nil, err
	}
	prev, err := s.repo.Lookup(ctx)
	if err != nil {
		return nil, err
	}
	cutover := nextRollupCutover()
	if prev != nil {
		// A config created before cutovers existed needs its first activation.
		if prev.Status == types.StatusPublished && !prev.BackfillComplete && maps.Equal(prev.PropertySlots, slots) {
			if prev.LiveIngestionFrom == nil || prev.LiveIngestionFrom.IsZero() {
				prev.LiveIngestionFrom = &cutover
				return s.saveLifecycle(ctx, prev)
			}
			return prev, nil
		}
		if prev.Status != types.StatusArchived {
			return nil, ierr.NewError("rollup configuration already exists").Mark(ierr.ErrAlreadyExists)
		}
		if !maps.Equal(prev.PropertySlots, slots) {
			return nil, ierr.Validationf("restoring a rollup configuration requires the original property slots")
		}
		prev.Status = types.StatusPublished
		prev.LiveIngestionFrom = &cutover
		return s.saveLifecycle(ctx, prev)
	}
	return s.repo.Create(ctx, &usageanalytics.RollupConfig{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig), EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel: types.GetDefaultBaseModel(ctx), Version: 1,
		LiveIngestionFrom: &cutover, PropertySlots: maps.Clone(slots),
	})
}

func nextRollupCutover() time.Time {
	return clock.Now().Add(15 * time.Minute).Truncate(time.Second)
}

// A new version keeps an in-flight backfill from publishing after a repair
// becomes necessary. Canonical reads continue until the manual rebuild finishes.
func requireRollupRepair(ctx context.Context, repo usageanalytics.RollupConfigRepository) error {
	cfg, err := repo.Lookup(ctx)
	if err != nil || cfg == nil || cfg.Status != types.StatusPublished {
		return err
	}
	if !cfg.BackfillComplete && cfg.LiveIngestionFrom != nil && cfg.LiveIngestionFrom.After(clock.Now()) {
		return nil
	}
	cutover := nextRollupCutover()
	cfg.LiveIngestionFrom = &cutover
	_, err = (&analyticsRollupConfigService{repo: repo}).saveLifecycle(ctx, cfg)
	return err
}

func (s *analyticsRollupConfigService) saveLifecycle(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	c.UpdatedBy = types.GetUserID(ctx)
	c.UpdatedAt = clock.Now()
	return s.repo.SetLifecycle(ctx, c)
}

func (s *analyticsRollupConfigService) Delete(ctx context.Context) error {
	c, err := s.Get(ctx)
	if err != nil {
		return err
	}
	c.Status = types.StatusArchived
	_, err = s.saveLifecycle(ctx, c)
	return err
}
