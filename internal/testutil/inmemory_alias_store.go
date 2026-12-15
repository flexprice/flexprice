package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/alias"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryAliasStore implements alias.Repository.
type InMemoryAliasStore struct {
	mu   sync.Mutex
	rows []*alias.Alias
}

func NewInMemoryAliasStore() *InMemoryAliasStore {
	return &InMemoryAliasStore{}
}

func (s *InMemoryAliasStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = nil
}

// active is a live alias of the tenant and environment in ctx, as every SQL query scopes it.
func (s *InMemoryAliasStore) active(ctx context.Context, row *alias.Alias) bool {
	return row.Status != types.StatusDeleted && row.TenantID == types.GetTenantID(ctx) && row.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryAliasStore) Create(ctx context.Context, a *alias.Alias) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if s.active(ctx, row) && row.EntityType == a.EntityType && row.ValueNormalized == a.ValueNormalized {
			if row.EntityID == a.EntityID {
				row.SourceType, row.SourceID = a.SourceType, a.SourceID
				return nil
			}
			row.Status = types.StatusDeleted
		}
	}
	copied := *a
	copied.Status = types.StatusPublished
	copied.TenantID, copied.EnvironmentID = types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	s.rows = append(s.rows, &copied)
	return nil
}

func (s *InMemoryAliasStore) Get(ctx context.Context, id string) (*alias.Alias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && s.active(ctx, row) {
			copied := *row
			return &copied, nil
		}
	}
	return nil, ierr.NewError("not found").WithHint("Alias not found").Mark(ierr.ErrNotFound)
}

// List filters and pages like the SQL; it orders newest first whatever the sort.
func (s *InMemoryAliasStore) List(ctx context.Context, filter *types.AliasFilter) ([]*alias.Alias, int, error) {
	if filter == nil {
		filter = types.NewDefaultAliasFilter()
	}
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	entityID := filter.EntityID
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []*alias.Alias
	for _, row := range s.rows {
		if s.active(ctx, row) && (entityID == "" || row.EntityID == entityID) {
			copied := *row
			active = append(active, &copied)
		}
	}
	// Newest first, then id descending, as the SQL orders them.
	sort.SliceStable(active, func(i, j int) bool {
		if !active[i].CreatedAt.Equal(active[j].CreatedAt) {
			return active[i].CreatedAt.After(active[j].CreatedAt)
		}
		return active[i].ID > active[j].ID
	})
	total := len(active)
	if !filter.IsUnlimited() {
		active = lo.Subset(active, filter.GetOffset(), uint(filter.GetLimit()))
	}
	return active, total, nil
}

func (s *InMemoryAliasStore) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && s.active(ctx, row) {
			row.Status = types.StatusDeleted
			return nil
		}
	}
	return ierr.NewError("not found").WithHint("Alias not found").Mark(ierr.ErrNotFound)
}

func (s *InMemoryAliasStore) Find(ctx context.Context, entityType types.AliasEntityType, values []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]string{}
	for _, row := range s.rows {
		if s.active(ctx, row) && row.EntityType == entityType && lo.Contains(values, row.ValueNormalized) {
			result[row.ValueNormalized] = row.EntityID
		}
	}
	return result, nil
}

// All returns every alias, for assertions.
func (s *InMemoryAliasStore) All() []*alias.Alias {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*alias.Alias(nil), s.rows...)
}
