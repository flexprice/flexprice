package testutil

import (
	"context"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryCustomerAliasStore implements paymentmatching.CustomerAliasRepository.
type InMemoryCustomerAliasStore struct {
	mu   sync.Mutex
	rows []*paymentmatching.CustomerAlias
}

func NewInMemoryCustomerAliasStore() *InMemoryCustomerAliasStore {
	return &InMemoryCustomerAliasStore{}
}

func (s *InMemoryCustomerAliasStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = nil
}

// active is a live alias of the tenant and environment in ctx, as every SQL query scopes it.
func (s *InMemoryCustomerAliasStore) active(ctx context.Context, row *paymentmatching.CustomerAlias) bool {
	return row.Status != types.StatusDeleted && row.TenantID == types.GetTenantID(ctx) && row.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryCustomerAliasStore) Create(ctx context.Context, a *paymentmatching.CustomerAlias) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if s.active(ctx, row) && row.Kind == a.Kind && row.ValueNormalized == a.ValueNormalized {
			if row.CustomerID == a.CustomerID {
				return nil
			}
			row.Status = types.StatusDeleted
		}
	}
	copied := *a
	copied.Status = types.StatusPublished
	s.rows = append(s.rows, &copied)
	return nil
}

func (s *InMemoryCustomerAliasStore) Get(ctx context.Context, id string) (*paymentmatching.CustomerAlias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && s.active(ctx, row) {
			copied := *row
			return &copied, nil
		}
	}
	return nil, ierr.NewError("not found").WithHint("Payer alias not found").Mark(ierr.ErrNotFound)
}

func (s *InMemoryCustomerAliasStore) List(ctx context.Context, customerID string, limit, offset int) ([]*paymentmatching.CustomerAlias, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []*paymentmatching.CustomerAlias
	for i := len(s.rows) - 1; i >= 0; i-- {
		row := s.rows[i]
		if s.active(ctx, row) && (customerID == "" || row.CustomerID == customerID) {
			copied := *row
			active = append(active, &copied)
		}
	}
	total := len(active)
	if offset >= total {
		return []*paymentmatching.CustomerAlias{}, total, nil
	}
	return active[offset:min(total, offset+limit)], total, nil
}

func (s *InMemoryCustomerAliasStore) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.ID == id && s.active(ctx, row) {
			row.Status = types.StatusDeleted
			return nil
		}
	}
	return ierr.NewError("not found").WithHint("Payer alias not found").Mark(ierr.ErrNotFound)
}

func (s *InMemoryCustomerAliasStore) DeactivateLearned(ctx context.Context, bankTransactionID, customerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if s.active(ctx, row) && lo.FromPtr(row.SourceType) == types.CustomerAliasSourceBankTransaction && lo.FromPtr(row.SourceID) == bankTransactionID && row.CustomerID == customerID {
			row.Status = types.StatusDeleted
		}
	}
	return nil
}

func (s *InMemoryCustomerAliasStore) Find(ctx context.Context, kind types.CustomerAliasKind, values []string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]string{}
	for _, row := range s.rows {
		if s.active(ctx, row) && row.Kind == kind && lo.Contains(values, row.ValueNormalized) {
			result[row.ValueNormalized] = row.CustomerID
		}
	}
	return result, nil
}

// All returns every alias, for assertions.
func (s *InMemoryCustomerAliasStore) All() []*paymentmatching.CustomerAlias {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*paymentmatching.CustomerAlias(nil), s.rows...)
}
