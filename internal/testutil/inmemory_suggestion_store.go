package testutil

import (
	"context"
	"sort"
	"sync"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemorySuggestionStore implements suggestion.Repository for tests, ordering messages by the email log store and
// reading reply state from the thread store, as the Postgres repository joins them.
type InMemorySuggestionStore struct {
	mu          sync.Mutex
	suggestions map[string]*suggestion.StoredSuggestion
	logs        *InMemoryEmailLogStore
	threads     *InMemoryEmailThreadStore
}

func NewInMemorySuggestionStore(logs *InMemoryEmailLogStore, threads *InMemoryEmailThreadStore) *InMemorySuggestionStore {
	return &InMemorySuggestionStore{suggestions: map[string]*suggestion.StoredSuggestion{}, logs: logs, threads: threads}
}

func (s *InMemorySuggestionStore) inScope(ctx context.Context, x *suggestion.StoredSuggestion) bool {
	return x.Status == types.StatusPublished && x.TenantID == types.GetTenantID(ctx) && x.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemorySuggestionStore) Create(ctx context.Context, x *suggestion.StoredSuggestion) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.suggestions {
		if s.inScope(ctx, existing) && x.SourceEmailLogID != nil && lo.FromPtr(existing.SourceEmailLogID) == *x.SourceEmailLogID &&
			existing.SuggestionType == x.SuggestionType {
			return false, nil
		}
	}
	next := *x
	next.EnvironmentID = types.GetEnvironmentID(ctx)
	next.BaseModel = types.GetDefaultBaseModel(ctx)
	s.suggestions[next.ID] = &next
	return true, nil
}

func (s *InMemorySuggestionStore) Get(ctx context.Context, id string) (*suggestion.StoredSuggestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, ok := s.suggestions[id]
	if !ok || !s.inScope(ctx, x) {
		return nil, ierr.NewError("suggestion not found").WithHint("Suggestion not found").Mark(ierr.ErrNotFound)
	}
	copied := *x
	return &copied, nil
}

func (s *InMemorySuggestionStore) GetForUpdate(ctx context.Context, id string) (*suggestion.StoredSuggestion, error) {
	return s.Get(ctx, id)
}

func (s *InMemorySuggestionStore) Review(ctx context.Context, x *suggestion.StoredSuggestion) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.suggestions[x.ID]
	if !ok || !s.inScope(ctx, cur) || cur.ReviewStatus != types.SuggestionStatusPending {
		return ierr.NewError("suggestion already reviewed").Mark(ierr.ErrVersionConflict)
	}
	next := *cur
	next.ReviewStatus, next.OverridePayload, next.ReviewedBy, next.ReviewedAt = x.ReviewStatus, x.OverridePayload, x.ReviewedBy, x.ReviewedAt
	next.UpdatedAt = clock.Now()
	s.suggestions[x.ID] = &next
	return nil
}

// source returns the message a suggestion read, or nil.
func (s *InMemorySuggestionStore) source(ctx context.Context, x *suggestion.StoredSuggestion) *emaillog.EmailLog {
	if x.SourceEmailLogID == nil {
		return nil
	}
	m, err := s.logs.Get(ctx, *x.SourceEmailLogID)
	if err != nil || m.SentAt == nil {
		return nil
	}
	return m
}

func (s *InMemorySuggestionStore) replyTriages(ctx context.Context, invoiceID string) []*suggestion.StoredSuggestion {
	var out []*suggestion.StoredSuggestion
	for _, x := range s.suggestions {
		if s.inScope(ctx, x) && x.EntityType == types.SystemEntityTypeInvoice && x.EntityID == invoiceID &&
			x.SuggestionType == types.SuggestionTypeReplyTriage {
			out = append(out, x)
		}
	}
	return out
}

func (s *InMemorySuggestionStore) SupersedeOlderPending(ctx context.Context, invoiceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.replyTriages(ctx, invoiceID)
	for _, x := range all {
		mine := s.source(ctx, x)
		if x.ReviewStatus != types.SuggestionStatusPending || mine == nil {
			continue
		}
		newer := lo.ContainsBy(all, func(o *suggestion.StoredSuggestion) bool {
			theirs := s.source(ctx, o)
			return o.ID != x.ID && o.ReviewStatus != types.SuggestionStatusAutoApplied && theirs != nil && messageWrittenBefore(mine, theirs)
		})
		if newer {
			x.ReviewStatus, x.UpdatedAt = types.SuggestionStatusSuperseded, clock.Now()
		}
	}
	return nil
}

func (s *InMemorySuggestionStore) ListBySourceMessages(ctx context.Context, emailLogIDs []string) ([]*suggestion.StoredSuggestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*suggestion.StoredSuggestion
	for _, x := range s.suggestions {
		if s.inScope(ctx, x) && x.SourceEmailLogID != nil && lo.Contains(emailLogIDs, *x.SourceEmailLogID) {
			copied := *x
			out = append(out, &copied)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *InMemorySuggestionStore) ReplyTriageStates(ctx context.Context, invoiceIDs []string) (map[string]*suggestion.ReplyTriageState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := map[string]*suggestion.ReplyTriageState{}
	for _, invoiceID := range invoiceIDs {
		var newest *emaillog.EmailLog
		state := &suggestion.ReplyTriageState{}
		found := false
		for _, x := range s.replyTriages(ctx, invoiceID) {
			m := s.source(ctx, x)
			if m == nil || x.ReviewStatus == types.SuggestionStatusAutoApplied || x.ReviewStatus == types.SuggestionStatusSuperseded {
				continue
			}
			found = true
			state.Pending = state.Pending || x.ReviewStatus == types.SuggestionStatusPending
			if s.awaiting(lo.FromPtr(m.EmailThreadID)) && (newest == nil || messageWrittenBefore(newest, m)) {
				newest, state.Intent = m, x.EffectivePayload().Intent
			}
		}
		if found {
			states[invoiceID] = state
		}
	}
	return states, nil
}

func (s *InMemorySuggestionStore) awaiting(threadID string) bool {
	if s.threads == nil {
		return false
	}
	s.threads.mu.Lock()
	defer s.threads.mu.Unlock()
	t, ok := s.threads.threads[threadID]
	return ok && t.AwaitingReply
}

// messageWrittenBefore orders messages by when they were written, then recorded.
func messageWrittenBefore(a, b *emaillog.EmailLog) bool {
	if !a.SentAt.Equal(*b.SentAt) {
		return a.SentAt.Before(*b.SentAt)
	}
	return a.CreatedAt.Before(b.CreatedAt)
}
