package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemorySuggestionStore implements suggestion.Repository for tests.
type InMemorySuggestionStore struct {
	mu          sync.Mutex
	suggestions map[string]*suggestion.StoredSuggestion
}

func NewInMemorySuggestionStore() *InMemorySuggestionStore {
	return &InMemorySuggestionStore{suggestions: map[string]*suggestion.StoredSuggestion{}}
}

func (s *InMemorySuggestionStore) inScope(ctx context.Context, x *suggestion.StoredSuggestion) bool {
	return x.TenantID == types.GetTenantID(ctx) && x.EnvironmentID == types.GetEnvironmentID(ctx)
}

// Create mirrors the unique (source message, type) index over published rows.
func (s *InMemorySuggestionStore) Create(ctx context.Context, x *suggestion.StoredSuggestion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.suggestions {
		if s.inScope(ctx, existing) && existing.Status == types.StatusPublished && x.SourceEmailLogID != nil &&
			lo.FromPtr(existing.SourceEmailLogID) == *x.SourceEmailLogID && existing.SuggestionType == x.SuggestionType {
			return ierr.NewError("suggestion already recorded").
				WithHint("This message already has a suggestion of this type").Mark(ierr.ErrAlreadyExists)
		}
	}
	if _, ok := s.suggestions[x.ID]; ok {
		return ierr.NewError("suggestion already recorded").WithHint("This suggestion was already recorded").Mark(ierr.ErrAlreadyExists)
	}
	next := *x
	next.TenantID, next.Status = types.GetTenantID(ctx), types.StatusPublished
	if next.EnvironmentID == "" {
		next.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	s.suggestions[next.ID] = &next
	return nil
}

func (s *InMemorySuggestionStore) Get(ctx context.Context, id string) (*suggestion.StoredSuggestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, ok := s.suggestions[id]
	if !ok || !s.inScope(ctx, x) || x.Status != types.StatusPublished {
		return nil, ierr.NewError("suggestion not found").WithHint("Suggestion not found").Mark(ierr.ErrNotFound)
	}
	copied := *x
	return &copied, nil
}

func (s *InMemorySuggestionStore) GetForUpdate(ctx context.Context, id string) (*suggestion.StoredSuggestion, error) {
	return s.Get(ctx, id)
}

func (s *InMemorySuggestionStore) Update(ctx context.Context, x *suggestion.StoredSuggestion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.suggestions[x.ID]
	if !ok || !s.inScope(ctx, cur) {
		return ierr.NewError("suggestion not found").WithHint("Suggestion not found").Mark(ierr.ErrNotFound)
	}
	next := *cur
	next.ReviewStatus, next.OverridePayload, next.ReviewedBy, next.ReviewedAt = x.ReviewStatus, x.OverridePayload, x.ReviewedBy, x.ReviewedAt
	if x.Status != "" {
		next.Status = x.Status
	}
	s.suggestions[x.ID] = &next
	return nil
}

func (s *InMemorySuggestionStore) List(ctx context.Context, filter *types.SuggestionFilter) ([]*suggestion.StoredSuggestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if filter == nil {
		filter = types.NewSuggestionFilter()
	}
	out := []*suggestion.StoredSuggestion{}
	for _, x := range s.suggestions {
		if s.matches(ctx, filter, x) {
			copied := *x
			out = append(out, &copied)
		}
	}
	// Newest first, as the repository sorts by default.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if !filter.IsUnlimited() && filter.GetLimit() > 0 && len(out) > filter.GetLimit() {
		out = out[:filter.GetLimit()]
	}
	return out, nil
}

func (s *InMemorySuggestionStore) Count(ctx context.Context, filter *types.SuggestionFilter) (int, error) {
	if filter != nil && filter.QueryFilter != nil {
		unlimited, q := *filter, *filter.QueryFilter
		q.Limit = nil
		unlimited.QueryFilter = &q
		filter = &unlimited
	}
	list, err := s.List(ctx, filter)
	return len(list), err
}

func (s *InMemorySuggestionStore) matches(ctx context.Context, f *types.SuggestionFilter, x *suggestion.StoredSuggestion) bool {
	status := lo.Ternary(f.GetStatus() == "", string(types.StatusPublished), f.GetStatus())
	switch {
	case !s.inScope(ctx, x), string(x.Status) != status:
		return false
	case f.EntityType != "" && x.EntityType != f.EntityType:
		return false
	case len(f.EntityIDs) > 0 && !lo.Contains(f.EntityIDs, x.EntityID):
		return false
	case len(f.SourceEmailLogIDs) > 0 && !lo.Contains(f.SourceEmailLogIDs, lo.FromPtr(x.SourceEmailLogID)):
		return false
	case len(f.SuggestionTypes) > 0 && !lo.Contains(f.SuggestionTypes, x.SuggestionType):
		return false
	case len(f.ReviewStatuses) > 0 && !lo.Contains(f.ReviewStatuses, x.ReviewStatus):
		return false
	}
	return true
}
