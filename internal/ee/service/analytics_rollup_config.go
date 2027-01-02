package service

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type RollupConfigCreateResult struct {
	*usageanalytics.RollupConfig
	Created bool
}

type AnalyticsRollupConfigService interface {
	Create(context.Context, []types.PropertyMapping) (*RollupConfigCreateResult, error)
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

// rollupColumnNumber returns the one-based column number, or zero for an invalid column.
func rollupColumnNumber(column string) int {
	digit, ok := strings.CutPrefix(column, "property_")
	if !ok || len(digit) != 1 || digit[0] < '1' || digit[0] > '8' {
		return 0
	}
	return int(digit[0] - '0')
}

func validatePropertyMappings(mappings []types.PropertyMapping) error {
	if len(mappings) > 8 || mappings == nil {
		return ierr.Validationf("provide property_mappings with up to eight mappings")
	}

	columns := make(map[string]bool, len(mappings))
	properties := make(map[string]bool, len(mappings))
	for _, mapping := range mappings {
		if rollupColumnNumber(mapping.Column) == 0 {
			return ierr.Validationf("column must be property_1 through property_8")
		}
		if columns[mapping.Column] {
			return ierr.Validationf("duplicate property column %q", mapping.Column)
		}

		name := mapping.EventProperty
		if strings.TrimSpace(name) == "" || properties[name] {
			return ierr.Validationf("event properties must be non-empty and distinct")
		}
		if _, err := usageanalytics.ParseKey("properties." + name); err != nil {
			return err
		}
		columns[mapping.Column] = true
		properties[name] = true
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

func (s *analyticsRollupConfigService) Create(ctx context.Context, mappings []types.PropertyMapping) (*RollupConfigCreateResult, error) {
	if err := validateRollupScope(ctx); err != nil {
		return nil, err
	}

	if err := validatePropertyMappings(mappings); err != nil {
		return nil, err
	}

	// Store mappings in column order so retries and restores can use any input order.
	mappings = slices.Clone(mappings)
	slices.SortFunc(mappings, func(a, b types.PropertyMapping) int {
		return strings.Compare(a.Column, b.Column)
	})

	prev, err := s.repo.Lookup(ctx)
	if err != nil {
		return nil, err
	}

	cutover := nextRollupCutover()
	if prev != nil {
		sameMappings := slices.Equal(prev.PropertyMappings, mappings)
		// Retrying creation while backfill is pending preserves the original cutover.
		if prev.Status == types.StatusPublished && !prev.BackfillComplete && sameMappings {
			return &RollupConfigCreateResult{RollupConfig: prev}, nil
		}
		if prev.Status != types.StatusArchived {
			return nil, ierr.NewError("rollup configuration already exists").Mark(ierr.ErrAlreadyExists)
		}
		if !sameMappings {
			return nil, ierr.Validationf("restoring a rollup configuration requires the original property mappings")
		}

		prev.Status = types.StatusPublished
		prev.LiveIngestionFrom = &cutover
		restored, err := s.repo.UpdateRollupState(ctx, prev)
		if err != nil {
			return nil, err
		}
		return &RollupConfigCreateResult{RollupConfig: restored}, nil
	}

	created, err := s.repo.Create(ctx, &usageanalytics.RollupConfig{
		ID:                types.GenerateUUIDWithPrefix(types.UUIDPrefixAnalyticsRollupConfig),
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
		Version:           1,
		LiveIngestionFrom: &cutover,
		PropertyMappings:  mappings,
	})
	if err != nil {
		return nil, err
	}

	return &RollupConfigCreateResult{RollupConfig: created, Created: true}, nil
}

func nextRollupCutover() time.Time {
	return clock.Now().Add(15 * time.Minute).Truncate(time.Second)
}

func (s *analyticsRollupConfigService) Delete(ctx context.Context) error {
	c, err := s.Get(ctx)
	if err != nil {
		return err
	}

	c.Status = types.StatusArchived
	c.LiveIngestionFrom = nil
	_, err = s.repo.UpdateRollupState(ctx, c)
	return err
}
