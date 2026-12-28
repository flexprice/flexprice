package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryEmailThreadStore implements emailthread.Repository for tests.
type InMemoryEmailThreadStore struct {
	mu      sync.Mutex
	threads map[string]*emailthread.EmailThread
}

// NewInMemoryEmailThreadStore returns an empty store; the email log store is not needed and kept for callers.
func NewInMemoryEmailThreadStore(_ *InMemoryEmailLogStore) *InMemoryEmailThreadStore {
	s := &InMemoryEmailThreadStore{}
	s.Clear()
	return s
}

// Clear removes every thread; the email log store clears its own logs.
func (s *InMemoryEmailThreadStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.threads = map[string]*emailthread.EmailThread{}
}

func threadInScope(ctx context.Context, tenantID, environmentID string) bool {
	return tenantID == types.GetTenantID(ctx) && environmentID == types.GetEnvironmentID(ctx)
}

// Create refuses a second live thread for a connection's provider thread, as the partial unique index does.
func (s *InMemoryEmailThreadStore) Create(ctx context.Context, t *emailthread.EmailThread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.EnvironmentID == "" {
		t.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	if _, ok := s.threads[t.ID]; ok {
		return ierr.NewError("email thread already exists").Mark(ierr.ErrAlreadyExists)
	}
	if err := s.liveConflict(t); err != nil {
		return err
	}
	stored := *t
	s.threads[t.ID] = &stored
	return nil
}

// Get returns a copy of the thread of the tenant and environment in ctx, archived or not.
func (s *InMemoryEmailThreadStore) Get(ctx context.Context, id string) (*emailthread.EmailThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.threads[id]
	if !ok || !threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		return nil, ierr.NewError("email thread not found").Mark(ierr.ErrNotFound)
	}
	cp := *t
	return &cp, nil
}

// liveConflict refuses t when another live thread holds its connection's provider thread, as the partial unique
// index does. The caller holds s.mu.
func (s *InMemoryEmailThreadStore) liveConflict(t *emailthread.EmailThread) error {
	for _, cur := range s.threads {
		if cur.ID != t.ID && cur.TenantID == t.TenantID && cur.EnvironmentID == t.EnvironmentID && cur.Status == types.StatusPublished &&
			t.Status == types.StatusPublished && cur.ConnectionID != nil && t.ConnectionID != nil &&
			*cur.ConnectionID == *t.ConnectionID && cur.ProviderThreadID == t.ProviderThreadID {
			return ierr.NewError("provider thread already recorded").Mark(ierr.ErrAlreadyExists)
		}
	}
	return nil
}

func (s *InMemoryEmailThreadStore) GetForUpdate(ctx context.Context, id string) (*emailthread.EmailThread, error) {
	return s.Get(ctx, id)
}

// Update saves the fields the Postgres repository saves.
func (s *InMemoryEmailThreadStore) Update(ctx context.Context, t *emailthread.EmailThread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.threads[t.ID]
	if !ok || !threadInScope(ctx, cur.TenantID, cur.EnvironmentID) {
		return ierr.NewError("email thread not found").Mark(ierr.ErrNotFound)
	}
	next := *cur
	next.Subject, next.ThreadStatus, next.LastMessageAt = t.Subject, t.ThreadStatus, t.LastMessageAt
	next.AwaitingReply, next.LastExchangeAt = t.AwaitingReply, t.LastExchangeAt
	next.ReplyCount, next.LastReplyAt = t.ReplyCount, t.LastReplyAt
	if t.Status != "" {
		next.Status = t.Status
	}
	if err := s.liveConflict(&next); err != nil {
		return err // the stored thread is left as it was
	}
	next.UpdatedAt, next.UpdatedBy = clock.Now(), types.GetUserID(ctx)
	s.threads[t.ID] = &next
	return nil
}

func (s *InMemoryEmailThreadStore) List(ctx context.Context, filter *types.EmailThreadFilter) ([]*emailthread.EmailThread, error) {
	if filter == nil {
		filter = types.NewEmailThreadFilter()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*emailthread.EmailThread
	for _, t := range s.threads {
		if threadMatches(ctx, t, filter) {
			cp := *t
			out = append(out, &cp)
		}
	}
	desc := filter.GetOrder() != types.OrderAsc
	field := filter.GetSort()
	sort.SliceStable(out, func(i, j int) bool {
		if c := compareThreads(out[i], out[j], field); c != 0 {
			return (c > 0) == desc
		}
		return (out[i].ID > out[j].ID) == desc
	})
	if !filter.IsUnlimited() {
		out = lo.Slice(out, filter.GetOffset(), filter.GetOffset()+filter.GetLimit())
	}
	return out, nil
}

func (s *InMemoryEmailThreadStore) Count(ctx context.Context, filter *types.EmailThreadFilter) (int, error) {
	if filter == nil {
		filter = types.NewEmailThreadFilter()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return lo.CountBy(lo.Values(s.threads), func(t *emailthread.EmailThread) bool { return threadMatches(ctx, t, filter) }), nil
}

func threadMatches(ctx context.Context, t *emailthread.EmailThread, f *types.EmailThreadFilter) bool {
	if !f.AcrossTenants && !threadInScope(ctx, t.TenantID, t.EnvironmentID) {
		return false
	}
	if string(t.Status) != lo.CoalesceOrEmpty(f.GetStatus(), string(types.StatusPublished)) {
		return false
	}
	if (f.EntityType != "" && t.EntityType != f.EntityType) || (f.Provider != "" && t.Provider != f.Provider) {
		return false
	}
	return matchesAny(f.EntityIDs, t.EntityID) && matchesAny(f.ThreadIDs, t.ID) && matchesAnyPtr(f.ConnectionIDs, t.ConnectionID) &&
		matchesAny(f.ProviderThreadIDs, t.ProviderThreadID) && matchesAny(f.ThreadStatuses, t.ThreadStatus)
}

// compareThreads orders a and b by field as the repository does: any thread column it can sort by, created_at when
// field is empty or unknown. It returns <0, 0 or >0; ties fall to the caller's id order.
func compareThreads(a, b *emailthread.EmailThread, field string) int {
	switch field {
	case "updated_at":
		return a.UpdatedAt.Compare(b.UpdatedAt)
	case "last_message_at":
		return compareTimes(a.LastMessageAt, b.LastMessageAt)
	case "last_exchange_at":
		return compareTimes(a.LastExchangeAt, b.LastExchangeAt)
	case "subject":
		return strings.Compare(lo.FromPtr(a.Subject), lo.FromPtr(b.Subject))
	case "entity_id":
		return strings.Compare(a.EntityID, b.EntityID)
	case "provider_thread_id":
		return strings.Compare(a.ProviderThreadID, b.ProviderThreadID)
	case "thread_status":
		return strings.Compare(string(a.ThreadStatus), string(b.ThreadStatus))
	}
	return a.CreatedAt.Compare(b.CreatedAt)
}

// compareTimes orders nil after every time, as Postgres sorts NULLs last ascending.
func compareTimes(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return a.Compare(*b)
}
