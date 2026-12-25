package testutil

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryEmailLogStore implements emaillog.Repository for tests.
type InMemoryEmailLogStore struct {
	*InMemoryStore[*emaillog.EmailLog]
	mu sync.Mutex
	// order records the sequence in which emails were stored, standing in for created_at ties.
	order map[string]int
}

func NewInMemoryEmailLogStore() *InMemoryEmailLogStore {
	return &InMemoryEmailLogStore{
		InMemoryStore: NewInMemoryStore[*emaillog.EmailLog](),
		order:         map[string]int{},
	}
}

// Clear removes every email log.
func (s *InMemoryEmailLogStore) Clear() {
	s.InMemoryStore.Clear()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = map[string]int{}
}

// isOutbound treats a log stored without a direction as outbound, as the column default does.
func isOutbound(e *emaillog.EmailLog) bool {
	return e.Direction == "" || e.Direction == types.EmailDirectionOutbound
}

// emailLogInScope reports a log of the tenant and environment in ctx.
func emailLogInScope(ctx context.Context, e *emaillog.EmailLog) bool {
	return e.TenantID == types.GetTenantID(ctx) && e.EnvironmentID == types.GetEnvironmentID(ctx)
}

// storedBefore reports whether a was stored before b.
func (s *InMemoryEmailLogStore) storedBefore(a, b *emaillog.EmailLog) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order[a.ID] < s.order[b.ID]
}

func (s *InMemoryEmailLogStore) all(ctx context.Context) []*emaillog.EmailLog {
	all, _ := s.InMemoryStore.List(ctx, nil, nil, nil)
	return all
}

// Create refuses what the unique indexes on email_logs refuse: a second automatic email per entity and template,
// a repeated idempotency key in either direction, and a provider message stored twice.
func (s *InMemoryEmailLogStore) Create(ctx context.Context, e *emaillog.EmailLog) error {
	if e.EnvironmentID == "" {
		e.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	if e.Direction == "" {
		e.Direction = types.EmailDirectionOutbound
	}
	if lo.ContainsBy(s.all(ctx), func(x *emaillog.EmailLog) bool { return emailLogConflicts(x, e) }) {
		return ierr.NewError("email log already exists").Mark(ierr.ErrAlreadyExists)
	}
	stored := *e
	if err := s.InMemoryStore.Create(ctx, e.ID, &stored); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order[e.ID] = len(s.order)
	return nil
}

func emailLogConflicts(x, e *emaillog.EmailLog) bool {
	sameScope := x.TenantID == e.TenantID && x.EnvironmentID == e.EnvironmentID
	switch {
	case e.Trigger == types.EmailTriggerAuto && x.Trigger == types.EmailTriggerAuto && sameScope &&
		x.EntityID == e.EntityID && x.TemplateKey == e.TemplateKey:
		return true
	case e.IdempotencyKey != nil && x.IdempotencyKey != nil && *x.IdempotencyKey == *e.IdempotencyKey && sameScope:
		return true
	}
	return e.ProviderMessageID != nil && x.ProviderMessageID != nil && x.Provider == e.Provider &&
		*x.ProviderMessageID == *e.ProviderMessageID
}

// Get returns a copy of the log of the tenant and environment in ctx, archived or not.
func (s *InMemoryEmailLogStore) Get(ctx context.Context, id string) (*emaillog.EmailLog, error) {
	e, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !CheckTenantFilter(ctx, e.TenantID) || !CheckEnvironmentFilter(ctx, e.EnvironmentID) {
		return nil, ierr.NewError("email log not found").Mark(ierr.ErrNotFound)
	}
	cp := *e
	return &cp, nil
}

func (s *InMemoryEmailLogStore) GetByIdempotencyKey(ctx context.Context, key string) (*emaillog.EmailLog, error) {
	e, ok := lo.Find(s.all(ctx), func(x *emaillog.EmailLog) bool {
		return x.IdempotencyKey != nil && *x.IdempotencyKey == key && isOutbound(x) &&
			CheckTenantFilter(ctx, x.TenantID) && CheckEnvironmentFilter(ctx, x.EnvironmentID)
	})
	if !ok {
		return nil, ierr.NewError("email log not found").Mark(ierr.ErrNotFound)
	}
	cp := *e
	return &cp, nil
}

func (s *InMemoryEmailLogStore) GetForUpdate(ctx context.Context, id string) (*emaillog.EmailLog, error) {
	return s.Get(ctx, id)
}

// Update saves the mutable fields as given, nil clearing, scoped to the tenant and environment as in Postgres.
func (s *InMemoryEmailLogStore) Update(ctx context.Context, e *emaillog.EmailLog) error {
	cur, err := s.InMemoryStore.Get(ctx, e.ID)
	if err != nil {
		return err
	}
	if !emailLogInScope(ctx, cur) {
		return ierr.NewError("email log not found").Mark(ierr.ErrNotFound)
	}
	next := *cur
	next.Provider, next.FromAddress, next.ReplyTo = e.Provider, e.FromAddress, e.ReplyTo
	next.TemplateKey, next.Trigger = e.TemplateKey, e.Trigger
	next.Direction = lo.CoalesceOrEmpty(e.Direction, types.EmailDirectionOutbound)
	next.ProviderMessageID, next.DeliveryStatus, next.StatusReason = e.ProviderMessageID, e.DeliveryStatus, e.StatusReason
	next.SentAt, next.DeliveredAt, next.Metadata = e.SentAt, e.DeliveredAt, e.Metadata
	next.EmailThreadID, next.ConnectionID = e.EmailThreadID, e.ConnectionID
	next.FromName, next.BodyText, next.Attachments = e.FromName, e.BodyText, e.Attachments
	next.NextAttemptAt = e.NextAttemptAt
	next.PendingProviderThreadID, next.PendingProviderThreadCursor = e.PendingProviderThreadID, e.PendingProviderThreadCursor
	if e.Status != "" {
		next.Status = e.Status
	}
	next.UpdatedAt, next.UpdatedBy = clock.Now(), types.GetUserID(ctx)
	return s.InMemoryStore.Update(ctx, e.ID, &next)
}

func (s *InMemoryEmailLogStore) List(ctx context.Context, filter *types.EmailLogFilter) ([]*emaillog.EmailLog, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	matched := lo.Filter(s.all(ctx), func(e *emaillog.EmailLog, _ int) bool { return emailLogMatches(ctx, e, filter) })
	field, desc := filter.GetSort(), filter.GetOrder() != types.OrderAsc
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := emailLogSortKey(matched[i], field), emailLogSortKey(matched[j], field)
		if !a.Equal(b) {
			return a.After(b) == desc
		}
		return s.storedBefore(matched[i], matched[j]) != desc
	})
	if !filter.IsUnlimited() {
		matched = lo.Slice(matched, filter.GetOffset(), filter.GetOffset()+filter.GetLimit())
	}
	out := make([]*emaillog.EmailLog, 0, len(matched))
	for _, e := range matched {
		cp := *e
		out = append(out, &cp)
	}
	return out, nil
}

func emailLogSortKey(e *emaillog.EmailLog, field string) time.Time {
	if field == "updated_at" {
		return e.UpdatedAt
	}
	return e.CreatedAt
}

func (s *InMemoryEmailLogStore) Count(ctx context.Context, filter *types.EmailLogFilter) (int, error) {
	if filter == nil {
		filter = types.NewEmailLogFilter()
	}
	return lo.CountBy(s.all(ctx), func(e *emaillog.EmailLog) bool { return emailLogMatches(ctx, e, filter) }), nil
}

func (s *InMemoryEmailLogStore) ListEnvironmentsWithQueuedEmails(ctx context.Context) ([]types.TenantEnvironment, error) {
	queued := lo.Filter(s.all(ctx), func(e *emaillog.EmailLog, _ int) bool {
		return e.DeliveryStatus == types.EmailDeliveryStatusQueued && isOutbound(e)
	})
	return lo.Uniq(lo.Map(queued, func(e *emaillog.EmailLog, _ int) types.TenantEnvironment {
		return types.TenantEnvironment{TenantID: e.TenantID, EnvironmentID: e.EnvironmentID}
	})), nil
}

func (s *InMemoryEmailLogStore) ListQueued(ctx context.Context, limit int) ([]*emaillog.EmailLog, error) {
	now := clock.Now()
	queued := lo.Filter(s.all(ctx), func(e *emaillog.EmailLog, _ int) bool { return queuedAndReady(ctx, e, now) })
	sort.SliceStable(queued, func(i, j int) bool {
		mi, mj := queued[i].Trigger == types.EmailTriggerManual, queued[j].Trigger == types.EmailTriggerManual
		if mi != mj {
			return mi
		}
		return queued[i].CreatedAt.Before(queued[j].CreatedAt)
	})
	return lo.Slice(queued, 0, limit), nil
}

// queuedAndReady reports a queued outbound email of ctx's environment the dispatcher may send now.
func queuedAndReady(ctx context.Context, e *emaillog.EmailLog, now time.Time) bool {
	waiting := e.NextAttemptAt != nil && e.NextAttemptAt.After(now) && e.CreatedAt.After(now.Add(-24*time.Hour))
	return emailLogInScope(ctx, e) && e.Status == types.StatusPublished && e.DeliveryStatus == types.EmailDeliveryStatusQueued &&
		isOutbound(e) && e.TemplateKey != types.EmailTemplateDunningReply && !waiting
}

// emailLogMatches applies the filter as the Postgres repository does.
func emailLogMatches(ctx context.Context, e *emaillog.EmailLog, f *types.EmailLogFilter) bool {
	if !f.AcrossTenants && !emailLogInScope(ctx, e) {
		return false
	}
	if !f.AnyStatus && string(e.Status) != lo.CoalesceOrEmpty(f.GetStatus(), string(types.StatusPublished)) {
		return false
	}
	if !f.AllDirections && isOutbound(e) != (f.GetDirection() == types.EmailDirectionOutbound) {
		return false
	}
	if f.TimeRangeFilter != nil {
		if f.StartTime != nil && e.CreatedAt.Before(*f.StartTime) {
			return false
		}
		if f.EndTime != nil && e.CreatedAt.After(*f.EndTime) {
			return false
		}
	}
	return matchesAny(f.EntityIDs, e.EntityID) && matchesAny(f.CustomerIDs, e.CustomerID) &&
		matchesAny(f.DeliveryStatuses, e.DeliveryStatus) && matchesAny(f.Triggers, e.Trigger) &&
		(f.EntityType == "" || e.EntityType == f.EntityType) && emailLogMatchesConversation(e, f)
}

func emailLogMatchesConversation(e *emaillog.EmailLog, f *types.EmailLogFilter) bool {
	if f.Provider != "" && e.Provider != f.Provider {
		return false
	}
	if f.SentOnly && e.SentAt == nil {
		return false
	}
	if (f.HasPendingProviderThread || len(f.PendingProviderThreadIDs) > 0) && e.PendingProviderThreadID == nil {
		return false
	}
	if f.RetryWaitingAt != nil && (e.NextAttemptAt == nil || !e.NextAttemptAt.After(*f.RetryWaitingAt)) {
		return false
	}
	if e.ConnectionID != nil && lo.Contains(f.ExcludeConnectionIDs, *e.ConnectionID) {
		return false
	}
	for _, key := range f.MetadataTrue {
		if e.Metadata[key] != "true" {
			return false
		}
	}
	for _, key := range f.MetadataNotTrue {
		if e.Metadata[key] == "true" {
			return false
		}
	}
	return matchesAnyPtr(f.EmailThreadIDs, e.EmailThreadID) && matchesAnyPtr(f.ConnectionIDs, e.ConnectionID) &&
		matchesAnyPtr(f.ProviderMessageIDs, e.ProviderMessageID) && matchesAny(f.TemplateKeys, e.TemplateKey) &&
		matchesAnyPtr(f.PendingProviderThreadIDs, e.PendingProviderThreadID)
}

// matchesAny reports whether v is in values, or values is empty.
func matchesAny[T comparable](values []T, v T) bool {
	return len(values) == 0 || lo.Contains(values, v)
}

// matchesAnyPtr is matchesAny for a nullable column: a NULL never matches a non-empty list.
func matchesAnyPtr(values []string, v *string) bool {
	return len(values) == 0 || (v != nil && lo.Contains(values, *v))
}
