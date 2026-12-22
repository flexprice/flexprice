package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/domain/arrfact"
	ierr "github.com/flexprice/flexprice/internal/errors"
	arrfactRepo "github.com/flexprice/flexprice/internal/repository/arrfact"
	"github.com/flexprice/flexprice/internal/types"
)

type arrFactSegmentKey struct {
	tenantID       string
	environmentID  string
	subscriptionID string
	productID      string
	segmentStart   string
}

// InMemoryARRFactStore implements arrfactRepo.Repository.
type InMemoryARRFactStore struct {
	mu    sync.RWMutex
	byID  map[string]*arrfact.ARRFact
	byKey map[arrFactSegmentKey]string

	WaterfallResult    *analytics.ARRWaterfallResult
	LastWaterfallQuery *analytics.ARRWaterfallQuery
}

func (s *InMemoryARRFactStore) QueryWaterfall(_ context.Context, q *analytics.ARRWaterfallQuery) (*analytics.ARRWaterfallResult, error) {
	s.LastWaterfallQuery = q
	if s.WaterfallResult != nil {
		return s.WaterfallResult, nil
	}
	return &analytics.ARRWaterfallResult{
		Currencies: []string{},
		Totals:     []analytics.ARRWaterfallPeriodTotal{},
		Items:      []analytics.ARRWaterfallItem{},
	}, nil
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
			WithSegmentEnd(clonePtr(f.SegmentEnd())).
			Build())
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].ProductID() != results[j].ProductID() {
			return results[i].ProductID() < results[j].ProductID()
		}
		return results[i].SegmentStart().Before(results[j].SegmentStart())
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
			tenantID:       tenantID,
			environmentID:  environmentID,
			subscriptionID: f.SubscriptionID(),
			productID:      f.ProductID(),
			segmentStart:   f.SegmentStart().Format("2006-01-02"),
		}
		if existingID, ok := s.byKey[key]; ok {
			existing := s.byID[existingID]
			updated := arrfact.NewBuilder(existing).
				WithPlanID(clonePtr(f.PlanID())).
				WithSegmentEnd(clonePtr(f.SegmentEnd())).
				WithCurrency(f.Currency()).
				WithGrossAmount(f.GrossAmount()).
				WithDiscount(f.Discount()).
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
			WithSegmentEnd(clonePtr(f.SegmentEnd())).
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
			tenantID:       existing.TenantID(),
			environmentID:  existing.EnvironmentID(),
			subscriptionID: existing.SubscriptionID(),
			productID:      existing.ProductID(),
			segmentStart:   existing.SegmentStart().Format("2006-01-02"),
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
	s.WaterfallResult, s.LastWaterfallQuery = nil, nil
}
