package testutil

import (
	"context"
	"slices"
	"sync"
	"time"

	domainsb "github.com/flexprice/flexprice/internal/domain/selfbilling"
	"github.com/flexprice/flexprice/internal/types"
)

// InMemorySelfBillingStore fakes both self-billing repositories with pre-aggregated hourly rows.
type InMemorySelfBillingStore struct {
	mu       sync.Mutex
	events   []*domainsb.TenantHourEvents
	invoices []*domainsb.TenantHourInvoices
	envTypes map[string]types.EnvironmentType
	tenants  *InMemoryTenantStore
}

func NewInMemorySelfBillingStore(tenants *InMemoryTenantStore) *InMemorySelfBillingStore {
	return &InMemorySelfBillingStore{tenants: tenants}
}

func (s *InMemorySelfBillingStore) AddEvents(row *domainsb.TenantHourEvents) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.events = append(s.events, row)
}

func (s *InMemorySelfBillingStore) AddInvoices(row *domainsb.TenantHourInvoices) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.invoices = append(s.invoices, row)
}

func (s *InMemorySelfBillingStore) AddEnvironment(id string, envType types.EnvironmentType) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.envTypes == nil {
		s.envTypes = make(map[string]types.EnvironmentType)
	}
	s.envTypes[id] = envType
}

func (s *InMemorySelfBillingStore) CountEventsByTenantHour(_ context.Context, from, to time.Time) ([]*domainsb.TenantHourEvents, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []*domainsb.TenantHourEvents
	for _, row := range s.events {
		if !row.Hour.Before(from) && row.Hour.Before(to) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *InMemorySelfBillingStore) SumInvoicesByTenantHour(_ context.Context, from, to time.Time) ([]*domainsb.TenantHourInvoices, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []*domainsb.TenantHourInvoices
	for _, row := range s.invoices {
		if !row.Hour.Before(from) && row.Hour.Before(to) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *InMemorySelfBillingStore) ListEnvironmentTypes(_ context.Context, environmentIDs []string) (map[string]types.EnvironmentType, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]types.EnvironmentType, len(environmentIDs))
	for _, id := range environmentIDs {
		if envType, ok := s.envTypes[id]; ok {
			out[id] = envType
		}
	}
	return out, nil
}

func (s *InMemorySelfBillingStore) ListPublishedBillingTenantIDs(ctx context.Context, scope, billingTenantID string) ([]string, error) {
	tenants, err := s.tenants.List(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, t := range tenants {
		if t.ID == billingTenantID || t.BillingScope != scope {
			continue
		}
		if t.Status == types.StatusPublished {
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

func (s *InMemorySelfBillingStore) ListTenantBillingScopes(ctx context.Context, tenantIDs []string) (map[string]string, error) {
	tenants, err := s.tenants.List(ctx)
	if err != nil {
		return nil, err
	}
	scopes := make(map[string]string, len(tenantIDs))
	for _, t := range tenants {
		if slices.Contains(tenantIDs, t.ID) {
			scopes[t.ID] = t.BillingScope
		}
	}
	return scopes, nil
}

func (s *InMemorySelfBillingStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.events = nil
	s.invoices = nil
	s.envTypes = nil
}
