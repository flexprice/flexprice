package testutil

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/planversion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryPlanVersionStore implements planversion.Repository in memory.
type InMemoryPlanVersionStore struct {
	*InMemoryStore[*planversion.PlanVersion]
}

// NewInMemoryPlanVersionStore returns an empty in-memory plan version store.
func NewInMemoryPlanVersionStore() *InMemoryPlanVersionStore {
	return &InMemoryPlanVersionStore{
		InMemoryStore: NewInMemoryStore[*planversion.PlanVersion](),
	}
}

func (s *InMemoryPlanVersionStore) Create(ctx context.Context, v *planversion.PlanVersion) error {
	filter := types.NewNoLimitPlanVersionFilter()
	filter.PlanIDs = []string{v.PlanID}
	filter.Versions = []int{v.Version}
	existing, err := s.Count(ctx, filter)
	if err != nil {
		return err
	}
	if existing > 0 {
		return ierr.NewError("plan version already exists").
			WithHint("This plan version already exists").
			WithReportableDetails(map[string]any{"plan_id": v.PlanID, "version": v.Version}).
			Mark(ierr.ErrAlreadyExists)
	}

	row := *v
	if row.EnvironmentID == "" {
		row.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	return s.InMemoryStore.Create(ctx, row.ID, &row)
}

// planVersionFilterFn mirrors the ent repository's List and Count filters.
func planVersionFilterFn(ctx context.Context, v *planversion.PlanVersion, filter interface{}) bool {
	if v == nil || !CheckTenantFilter(ctx, v.TenantID) || !CheckEnvironmentFilter(ctx, v.EnvironmentID) {
		return false
	}

	f, ok := filter.(*types.PlanVersionFilter)
	if !ok || f == nil {
		return v.Status == types.StatusPublished
	}

	status := types.StatusPublished
	if f.GetStatus() != "" {
		status = types.Status(f.GetStatus())
	}
	if v.Status != status {
		return false
	}
	if len(f.PlanIDs) > 0 && !lo.Contains(f.PlanIDs, v.PlanID) {
		return false
	}
	if len(f.Versions) > 0 && !lo.Contains(f.Versions, v.Version) {
		return false
	}
	if len(f.Audiences) > 0 && !lo.Contains(f.Audiences, v.Audience) {
		return false
	}
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil && v.PublishedAt.Before(*f.StartTime) {
			return false
		}
		if f.EndTime != nil && v.PublishedAt.After(*f.EndTime) {
			return false
		}
	}

	return true
}

func (s *InMemoryPlanVersionStore) List(ctx context.Context, filter *types.PlanVersionFilter) ([]*planversion.PlanVersion, error) {
	// Versions are created in order, so the version number stands in for every sort field.
	ascending := filter != nil && filter.GetOrder() == "asc"
	rows, err := s.InMemoryStore.List(ctx, filter, planVersionFilterFn, func(i, j *planversion.PlanVersion) bool {
		if ascending {
			return i.Version < j.Version
		}
		return i.Version > j.Version
	})
	if err != nil {
		return nil, err
	}

	return lo.Map(rows, func(v *planversion.PlanVersion, _ int) *planversion.PlanVersion { return lo.ToPtr(*v) }), nil
}

func (s *InMemoryPlanVersionStore) Count(ctx context.Context, filter *types.PlanVersionFilter) (int, error) {
	return s.InMemoryStore.Count(ctx, filter, planVersionFilterFn)
}
