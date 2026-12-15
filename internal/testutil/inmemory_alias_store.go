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
				row.UpdatedAt, row.UpdatedBy = a.UpdatedAt, a.UpdatedBy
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

// List filters, sorts and pages like the SQL: the requested status (published when unset), created_at or updated_at
// in the requested order (newest first by default), the id breaking ties.
func (s *InMemoryAliasStore) List(ctx context.Context, filter *types.AliasFilter) ([]*alias.Alias, int, error) {
	if filter == nil {
		filter = types.NewDefaultAliasFilter()
	}
	if filter.QueryFilter == nil {
		copied := *filter
		copied.QueryFilter = types.NewDefaultQueryFilter()
		filter = &copied
	}
	status := lo.CoalesceOrEmpty(types.Status(filter.GetStatus()), types.StatusPublished)
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []*alias.Alias
	for _, row := range s.rows {
		if row.Status == status && row.TenantID == types.GetTenantID(ctx) && row.EnvironmentID == types.GetEnvironmentID(ctx) &&
			(filter.EntityID == "" || row.EntityID == filter.EntityID) {
			copied := *row
			active = append(active, &copied)
		}
	}
	asc := filter.GetOrder() == "asc"
	sort.SliceStable(active, func(i, j int) bool {
		a, b := active[i].CreatedAt, active[j].CreatedAt
		if filter.GetSort() == "updated_at" {
			a, b = active[i].UpdatedAt, active[j].UpdatedAt
		}
		if !a.Equal(b) {
			return a.Before(b) == asc
		}
		return (active[i].ID < active[j].ID) == asc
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

// GetLinkedCustomerID returns the customer a customer alias points at, in any status.
func (s *InMemoryAliasStore) GetLinkedCustomerID(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && row.TenantID == types.GetTenantID(ctx) && row.EnvironmentID == types.GetEnvironmentID(ctx) {
			if row.EntityType != types.AliasEntityTypeCustomer {
				return "", nil
			}
			return row.EntityID, nil
		}
	}
	return "", ierr.NewError("not found").WithHint("Alias not found").Mark(ierr.ErrNotFound)
}
