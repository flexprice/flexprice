package testutil

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	flexent "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/clock"
	domainsystemevent "github.com/flexprice/flexprice/internal/domain/systemevent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemorySystemEventStore implements domainsystemevent.Repository for unit tests.
type InMemorySystemEventStore struct {
	mu   sync.RWMutex
	byID map[string]*flexent.SystemEvent
}

var _ domainsystemevent.Repository = (*InMemorySystemEventStore)(nil)

// NewInMemorySystemEventStore constructs an empty InMemorySystemEventStore.
func NewInMemorySystemEventStore() *InMemorySystemEventStore {
	return &InMemorySystemEventStore{
		byID: make(map[string]*flexent.SystemEvent),
	}
}

// Seed inserts copies of the given rows directly into the store so tests can set explicit timestamps.
func (s *InMemorySystemEventStore) Seed(rows ...*flexent.SystemEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range rows {
		if row == nil || row.ID == "" {
			continue
		}
		cp := *row
		s.byID[row.ID] = &cp
	}
}

func (s *InMemorySystemEventStore) GetByID(_ context.Context, tenantID, environmentID, id string) (*flexent.SystemEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.byID[id]
	if !ok || row.TenantID != tenantID || row.EnvironmentID != environmentID {
		return nil, ierr.NewError("system event not found").Mark(ierr.ErrNotFound)
	}
	cp := *row
	return &cp, nil
}

func (s *InMemorySystemEventStore) ListStaleUndeliveredWebhooks(_ context.Context, params domainsystemevent.ListStaleUndeliveredWebhooksParams) ([]*flexent.SystemEvent, error) {
	if params.Limit <= 0 {
		return nil, nil
	}
	maxAttempts := params.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows []*flexent.SystemEvent
	for _, row := range s.byID {
		if row.WebhookMessageID != nil || row.PublishedAt != nil {
			continue
		}
		if !row.CreatedAt.Before(params.OlderThan) || row.EventName == "" || row.FailureCount >= maxAttempts {
			continue
		}
		if len(params.ExcludedTenants) > 0 && lo.Contains(params.ExcludedTenants, row.TenantID) {
			continue
		}
		if len(params.AllowedEventTypes) > 0 && !lo.Contains(params.AllowedEventTypes, row.EventName) {
			continue
		}
		cp := *row
		rows = append(rows, &cp)
	}

	sort.Slice(rows, func(i, j int) bool {
		return rows[i].CreatedAt.After(rows[j].CreatedAt)
	})
	if len(rows) > params.Limit {
		rows = rows[:params.Limit]
	}
	return rows, nil
}

func (s *InMemorySystemEventStore) ListByWindow(ctx context.Context, from, to time.Time, eventNames []types.WebhookEventName, afterID string, limit int) ([]*flexent.SystemEvent, error) {
	if limit <= 0 || len(eventNames) == 0 || !to.After(from) {
		return nil, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows []*flexent.SystemEvent
	for _, row := range s.byID {
		if row.TenantID != tenantID || row.EnvironmentID != environmentID {
			continue
		}
		if row.CreatedAt.Before(from) || !row.CreatedAt.Before(to) {
			continue
		}
		if !lo.Contains(eventNames, row.EventName) {
			continue
		}
		if afterID != "" && row.ID <= afterID {
			continue
		}
		cp := *row
		rows = append(rows, &cp)
	}

	sort.Slice(rows, func(i, j int) bool {
		return rows[i].ID < rows[j].ID
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (s *InMemorySystemEventStore) OnConsumed(_ context.Context, event *types.WebhookEvent) error {
	if event == nil || event.ID == "" {
		return nil
	}
	var payload map[string]interface{}
	if len(event.Payload) > 0 {
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return err
		}
	}

	now := clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.byID[event.ID]; ok {
		existing.UpdatedAt = now
		if event.EventName != "" {
			existing.EventName = string(event.EventName)
		}
		if event.EntityType != "" {
			existing.EntityType = string(event.EntityType)
		}
		if event.EntityID != "" {
			existing.EntityID = event.EntityID
		}
		if payload != nil {
			existing.Payload = payload
		}
		return nil
	}

	s.byID[event.ID] = &flexent.SystemEvent{
		ID:            event.ID,
		TenantID:      event.TenantID,
		EnvironmentID: event.EnvironmentID,
		EventName:     string(event.EventName),
		EntityType:    string(event.EntityType),
		EntityID:      event.EntityID,
		Payload:       payload,
		CreatedAt:     now,
		UpdatedAt:     now,
		CreatedBy:     event.UserID,
		UpdatedBy:     event.UserID,
	}
	return nil
}

func (s *InMemorySystemEventStore) OnDelivered(_ context.Context, eventID string, webhookMessageID *string) error {
	if eventID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.byID[eventID]
	if !ok {
		return ierr.NewError("system event not found").Mark(ierr.ErrNotFound)
	}
	now := clock.Now()
	row.UpdatedAt = now
	if webhookMessageID != nil {
		row.WebhookMessageID = webhookMessageID
	}
	row.PublishedAt = &now
	return nil
}

func (s *InMemorySystemEventStore) OnFailed(_ context.Context, eventID, reason string) error {
	if eventID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.byID[eventID]
	if !ok {
		return ierr.NewError("system event not found").Mark(ierr.ErrNotFound)
	}
	row.UpdatedAt = clock.Now()
	row.FailureReason = &reason
	row.FailureCount++
	return nil
}
