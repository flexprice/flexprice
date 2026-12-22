package service

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	enumspb "go.temporal.io/api/enums/v1"
)

type AnalyticsRollupConfigService interface {
	Create(context.Context, dto.CreateAnalyticsRollupConfig) (*usageanalytics.RollupConfig, error)
	Get(context.Context) (*usageanalytics.RollupConfig, error)
	Delete(context.Context) error
}

type analyticsRollupConfigService struct {
	repo     usageanalytics.RollupConfigRepository
	temporal temporalclient.TemporalClient
}

func NewAnalyticsRollupConfigService(repo usageanalytics.RollupConfigRepository, temporal temporalclient.TemporalClient) AnalyticsRollupConfigService {
	return &analyticsRollupConfigService{repo: repo, temporal: temporal}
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
	cutover := clock.Now().Add(15 * time.Minute).Truncate(time.Second)
	if prev != nil {
		// Retrying the same POST recovers a committed configuration if Temporal was unavailable.
		if prev.Status == types.StatusPublished && !prev.BackfillComplete && maps.Equal(prev.PropertySlots, req.PropertySlots) {
			return s.startBackfill(ctx, prev)
		}
		if prev.Status != types.StatusArchived {
			return nil, ierr.NewError("rollup configuration already exists").Mark(ierr.ErrAlreadyExists)
		}
		if !maps.Equal(prev.PropertySlots, req.PropertySlots) {
			return nil, ierr.Validationf("restoring a rollup configuration requires the original property slots")
		}
		prev.Status = types.StatusPublished
		prev.LiveIngestionFrom = &cutover
		restored, err := s.saveLifecycle(ctx, prev)
		if err != nil {
			return nil, err
		}
		return s.startBackfill(ctx, restored)
	}
	created, err := s.repo.Create(ctx, &usageanalytics.RollupConfig{
		ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig), EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel: types.GetDefaultBaseModel(ctx), Version: 1,
		LiveIngestionFrom: &cutover, PropertySlots: maps.Clone(req.PropertySlots),
	})
	if err != nil {
		return nil, err
	}
	return s.startBackfill(ctx, created)
}

func (s *analyticsRollupConfigService) startBackfill(ctx context.Context, c *usageanalytics.RollupConfig) (*usageanalytics.RollupConfig, error) {
	if c.LiveIngestionFrom == nil {
		return nil, ierr.Validationf("Restore the mapping to establish an ingestion cutover")
	}
	in := models.AnalyticsBackfill{TenantID: c.TenantID, EnvironmentID: c.EnvironmentID, ConfigID: c.ID, Version: c.Version, Cutover: c.LiveIngestionFrom.UTC()}
	_, err := s.temporal.StartWorkflow(ctx, models.StartWorkflowOptions{
		ID:                    fmt.Sprintf("analytics-backfill-%s-%d", c.ID, c.Version),
		TaskQueue:             string(types.TemporalTaskQueueCron),
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, string(types.TemporalAnalyticsBackfillWorkflow), in)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Configuration saved. Retry the same request to start analytics backfill.").Mark(ierr.ErrInternal)
	}
	return c, nil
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
