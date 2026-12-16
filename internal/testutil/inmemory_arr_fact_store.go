package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/arrfact"
	ierr "github.com/flexprice/flexprice/internal/errors"
	arrfactRepo "github.com/flexprice/flexprice/internal/repository/arrfact"
	"github.com/flexprice/flexprice/internal/types"
)

type arrFactSegmentKey struct {
	tenantID      string
	environmentID string
	lineID        string
	segStart      string
}

// InMemoryARRFactStore implements arrfactRepo.Repository.
type InMemoryARRFactStore struct {
	mu    sync.RWMutex
	byID  map[string]*arrfact.ARRFact
	byKey map[arrFactSegmentKey]string
}

var _ arrfactRepo.Repository = (*InMemoryARRFactStore)(nil)

func NewInMemoryARRFactStore() *InMemoryARRFactStore {
	return &InMemoryARRFactStore{
		byID:  make(map[string]*arrfact.ARRFact),
		byKey: make(map[arrFactSegmentKey]string),
	}
}

func (s *InMemoryARRFactStore) ListBySubscription(ctx context.Context, subscriptionID string) ([]*arrfact.ARRFact, error) {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	s.mu.RLock()
	defer s.mu.RUnlock()

	var results []*arrfact.ARRFact
	for _, f := range s.byID {
		if f.TenantID() != tenantID || f.EnvironmentID() != environmentID {
			continue
		}
		if f.SubscriptionID() != subscriptionID {
			continue
		}
		results = append(results, arrfact.NewBuilder(f).
			WithPlanID(clonePtr(f.PlanID())).
			WithProductID(clonePtr(f.ProductID())).
			WithSegEnd(clonePtr(f.SegEnd())).
			Build())
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].LineID() != results[j].LineID() {
			return results[i].LineID() < results[j].LineID()
		}
		return results[i].SegStart().Before(results[j].SegStart())
	})
	return results, nil
}

func (s *InMemoryARRFactStore) ApplyDiff(ctx context.Context, upserts []*arrfact.ARRFact, deleteIDs []string) error {
	if len(upserts) == 0 && len(deleteIDs) == 0 {
		return nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, f := range upserts {
		key := arrFactSegmentKey{
			tenantID:      tenantID,
			environmentID: environmentID,
			lineID:        f.LineID(),
			segStart:      f.SegStart().Format("2006-01-02"),
		}
		if existingID, ok := s.byKey[key]; ok {
			existing := s.byID[existingID]
			updated := arrfact.NewBuilder(existing).
				WithPlanID(clonePtr(f.PlanID())).
				WithProductID(clonePtr(f.ProductID())).
				WithLineType(f.LineType()).
				WithSegEnd(clonePtr(f.SegEnd())).
				WithCurrency(f.Currency()).
				WithGrossARR(f.GrossARR()).
				WithDiscountARR(f.DiscountARR()).
				Build()
			s.byID[existingID] = updated
			continue
		}

		id := f.ID()
		if id == "" {
			id = types.GenerateUUIDWithPrefix(types.UUIDPrefixARRFact)
		}
		if _, exists := s.byID[id]; exists {
			return ierr.NewErrorf("duplicate arr_fact id %s", id).
				WithHint("Failed to upsert ARR facts").
				Mark(ierr.ErrDatabase)
		}
		stored := arrfact.NewBuilder(f).
			WithID(id).
			WithTenantID(tenantID).
			WithEnvironmentID(environmentID).
			WithPlanID(clonePtr(f.PlanID())).
			WithProductID(clonePtr(f.ProductID())).
			WithSegEnd(clonePtr(f.SegEnd())).
			Build()
		s.byID[id] = stored
		s.byKey[key] = id
	}

	for _, id := range deleteIDs {
		existing, ok := s.byID[id]
		if !ok {
			continue
		}
		if existing.TenantID() != tenantID || existing.EnvironmentID() != environmentID {
			continue
		}
		key := arrFactSegmentKey{
			tenantID:      existing.TenantID(),
			environmentID: existing.EnvironmentID(),
			lineID:        existing.LineID(),
			segStart:      existing.SegStart().Format("2006-01-02"),
		}
		delete(s.byKey, key)
		delete(s.byID, id)
	}

	return nil
}

func (s *InMemoryARRFactStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID = make(map[string]*arrfact.ARRFact)
	s.byKey = make(map[arrFactSegmentKey]string)
}
