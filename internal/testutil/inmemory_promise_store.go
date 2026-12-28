package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/promise"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryPromiseStore implements promise.Repository for tests.
type InMemoryPromiseStore struct {
	mu       sync.Mutex
	promises map[string]*promise.Promise
}

func NewInMemoryPromiseStore() *InMemoryPromiseStore {
	return &InMemoryPromiseStore{promises: map[string]*promise.Promise{}}
}

func (s *InMemoryPromiseStore) inScope(ctx context.Context, p *promise.Promise) bool {
	return p.TenantID == types.GetTenantID(ctx) && p.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryPromiseStore) Create(ctx context.Context, p *promise.Promise) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.promises[p.ID]; ok {
		return ierr.NewError("promise already recorded").WithHint("This promise was already recorded").Mark(ierr.ErrAlreadyExists)
	}
	next := *p
	next.TenantID, next.Status = types.GetTenantID(ctx), types.StatusPublished
	if next.EnvironmentID == "" {
		next.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	s.promises[p.ID] = &next
	return nil
}

func (s *InMemoryPromiseStore) Get(ctx context.Context, id string) (*promise.Promise, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.promises[id]
	if !ok || !s.inScope(ctx, p) || p.Status != types.StatusPublished {
		return nil, ierr.NewError("promise not found").WithHint("Promise not found").Mark(ierr.ErrNotFound)
	}
	copied := *p
	return &copied, nil
}

func (s *InMemoryPromiseStore) GetForUpdate(ctx context.Context, id string) (*promise.Promise, error) {
	return s.Get(ctx, id)
}

func (s *InMemoryPromiseStore) Update(ctx context.Context, p *promise.Promise) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.promises[p.ID]
	if !ok || !s.inScope(ctx, cur) {
		return ierr.NewError("promise not found").WithHint("Promise not found").Mark(ierr.ErrNotFound)
	}
	next := *cur
	next.State, next.GraceDays, next.PromisedDate, next.GraceUntil = p.State, p.GraceDays, p.PromisedDate, p.GraceUntil
	next.Note, next.ResolvedAt, next.ResolvedReason = p.Note, p.ResolvedAt, p.ResolvedReason
	if p.Status != "" {
		next.Status = p.Status
	}
	s.promises[p.ID] = &next
	return nil
}

func (s *InMemoryPromiseStore) List(ctx context.Context, filter *types.PromiseFilter) ([]*promise.Promise, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if filter == nil {
		filter = types.NewPromiseFilter()
	}
	out := []*promise.Promise{}
	for _, p := range s.promises {
		if s.matches(ctx, filter, p) {
			copied := *p
			out = append(out, &copied)
		}
	}
	// Newest first, tranches in order, as the repository sorts by default.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		if out[i].TrancheIndex != out[j].TrancheIndex {
			return out[i].TrancheIndex < out[j].TrancheIndex
		}
		return out[i].ID > out[j].ID
	})
	if !filter.IsUnlimited() && filter.GetLimit() > 0 && len(out) > filter.GetLimit() {
		out = out[:filter.GetLimit()]
	}
	return out, nil
}

func (s *InMemoryPromiseStore) Count(ctx context.Context, filter *types.PromiseFilter) (int, error) {
	if filter != nil && filter.QueryFilter != nil {
		unlimited, q := *filter, *filter.QueryFilter
		q.Limit = nil
		unlimited.QueryFilter = &q
		filter = &unlimited
	}
	list, err := s.List(ctx, filter)
	return len(list), err
}

func (s *InMemoryPromiseStore) matches(ctx context.Context, f *types.PromiseFilter, p *promise.Promise) bool {
	status := lo.Ternary(f.GetStatus() == "", string(types.StatusPublished), f.GetStatus())
	switch {
	case !f.AcrossTenants && !s.inScope(ctx, p), string(p.Status) != status:
		return false
	case len(f.InvoiceIDs) > 0 && !lo.Contains(f.InvoiceIDs, p.InvoiceID):
		return false
	case len(f.States) > 0 && !lo.Contains(f.States, p.State):
		return false
	case f.GraceEndedBefore != nil && (p.GraceUntil == nil || !p.GraceUntil.Before(*f.GraceEndedBefore)):
		return false
	}
	return true
}
