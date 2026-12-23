package testutil

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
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
	return p.Status == types.StatusPublished && p.TenantID == types.GetTenantID(ctx) && p.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryPromiseStore) CreateMany(ctx context.Context, promises []*promise.Promise) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range promises {
		if _, ok := s.promises[p.ID]; ok {
			return ierr.NewError("promise already recorded").Mark(ierr.ErrAlreadyExists)
		}
	}
	for _, p := range promises {
		next := *p
		next.TenantID, next.EnvironmentID, next.Status = types.GetTenantID(ctx), types.GetEnvironmentID(ctx), types.StatusPublished
		s.promises[p.ID] = &next
	}
	return nil
}

func (s *InMemoryPromiseStore) Get(ctx context.Context, id string) (*promise.Promise, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.promises[id]
	if !ok || !s.inScope(ctx, p) {
		return nil, ierr.NewError("promise not found").WithHint("Promise not found").Mark(ierr.ErrNotFound)
	}
	copied := *p
	return &copied, nil
}

func (s *InMemoryPromiseStore) GetForUpdate(ctx context.Context, id string) (*promise.Promise, error) {
	return s.Get(ctx, id)
}

// matching returns copies of the promises in scope that keep, newest first.
func (s *InMemoryPromiseStore) matching(ctx context.Context, keep func(*promise.Promise) bool) []*promise.Promise {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*promise.Promise
	for _, p := range s.promises {
		if s.inScope(ctx, p) && keep(p) {
			copied := *p
			out = append(out, &copied)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].TrancheIndex < out[j].TrancheIndex
	})
	return out
}

func (s *InMemoryPromiseStore) ListByInvoice(ctx context.Context, invoiceID string) ([]*promise.Promise, error) {
	return s.matching(ctx, func(p *promise.Promise) bool { return p.InvoiceID == invoiceID }), nil
}

func (s *InMemoryPromiseStore) ListOpenByInvoices(ctx context.Context, invoiceIDs []string) ([]*promise.Promise, error) {
	return s.matching(ctx, func(p *promise.Promise) bool { return lo.Contains(invoiceIDs, p.InvoiceID) && p.State.IsOpen() }), nil
}

func (s *InMemoryPromiseStore) ResolveForInvoice(ctx context.Context, invoiceID string, from []types.PromiseState, state types.PromiseState, reason types.PromiseResolvedReason) ([]*promise.Promise, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := clock.Now()
	var out []*promise.Promise
	for id, p := range s.promises {
		if !s.inScope(ctx, p) || p.InvoiceID != invoiceID || !lo.Contains(from, p.State) {
			continue
		}
		next := p.Resolved(state, reason, now)
		next.UpdatedAt = now
		s.promises[id] = next
		copied := *next
		out = append(out, &copied)
	}
	return out, nil
}

func (s *InMemoryPromiseStore) Update(ctx context.Context, p *promise.Promise, previous types.PromiseState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.promises[p.ID]
	if !ok || !s.inScope(ctx, cur) || cur.State != previous {
		return ierr.NewError("promise changed").Mark(ierr.ErrVersionConflict)
	}
	next := *p
	next.UpdatedAt = clock.Now()
	s.promises[p.ID] = &next
	return nil
}

func (s *InMemoryPromiseStore) HoldsReminders(ctx context.Context, invoiceID string, now time.Time) (bool, error) {
	held := s.matching(ctx, func(p *promise.Promise) bool { return p.InvoiceID == invoiceID && p.HoldsReminders(now) })
	return len(held) > 0, nil
}

func (s *InMemoryPromiseStore) ListExpiredActive(_ context.Context, now time.Time, limit int) ([]*promise.Promise, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*promise.Promise
	for _, p := range s.promises {
		if p.Status == types.StatusPublished && p.State == types.PromiseStateActive && p.GraceUntil != nil && p.GraceUntil.Before(now) {
			out = append(out, &promise.Promise{ID: p.ID, EnvironmentID: p.EnvironmentID, InvoiceID: p.InvoiceID, BaseModel: types.BaseModel{TenantID: p.TenantID}})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
