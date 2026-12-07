package testutil

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryAutomationStore implements automation.Repository with the same scoping, versioning and uniqueness
// rules as the Postgres repository.
type InMemoryAutomationStore struct {
	mu          sync.Mutex
	automations map[string]automation.Automation
	revisions   map[string]automation.Revision
	runs        map[string]automation.Run
	results     map[string]automation.StepResult
}

func NewInMemoryAutomationStore() *InMemoryAutomationStore {
	s := &InMemoryAutomationStore{}
	s.Clear()
	return s
}

func (s *InMemoryAutomationStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.automations = map[string]automation.Automation{}
	s.revisions = map[string]automation.Revision{}
	s.runs = map[string]automation.Run{}
	s.results = map[string]automation.StepResult{}
}

func automationInScope(ctx context.Context, tenant, env string) bool {
	return tenant == types.GetTenantID(ctx) && env == types.GetEnvironmentID(ctx)
}

func automationNotFound(what string) error {
	return ierr.NewErrorf("%s not found", what).WithHintf("%s not found", what).Mark(ierr.ErrNotFound)
}

func automationConflict(hint string) error {
	return ierr.NewError("conflict").WithHint(hint).Mark(ierr.ErrVersionConflict)
}

func (s *InMemoryAutomationStore) Create(ctx context.Context, a *automation.Automation, r *automation.Revision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.automations[a.ID] = *a
	s.revisions[r.ID] = *r
	return nil
}

func (s *InMemoryAutomationStore) Get(ctx context.Context, id string) (*automation.Automation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.automations[id]
	if !ok || !automationInScope(ctx, a.TenantID, a.EnvironmentID) {
		return nil, automationNotFound("Playbook")
	}
	return &a, nil
}

func (s *InMemoryAutomationStore) List(ctx context.Context, f automation.ListFilter) ([]*automation.Automation, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*automation.Automation
	for _, a := range s.automations {
		if !automationInScope(ctx, a.TenantID, a.EnvironmentID) ||
			(len(f.States) > 0 && !lo.Contains(f.States, a.State)) ||
			(f.ResourceType != "" && a.ResourceType != f.ResourceType) ||
			(f.TriggerEvent != "" && lo.FromPtr(a.TriggerEvent) != f.TriggerEvent) ||
			(f.Search != "" && !strings.Contains(strings.ToLower(a.Name), strings.ToLower(f.Search))) {
			continue
		}
		cp := a
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return automationPage(out, f.Limit, f.Offset), len(out), nil
}

func automationPage[T any](list []T, limit, offset int) []T {
	if offset >= len(list) {
		return []T{}
	}
	list = list[offset:]
	if limit > 0 && limit < len(list) {
		list = list[:limit]
	}
	return list
}

func (s *InMemoryAutomationStore) Update(ctx context.Context, a *automation.Automation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.automations[a.ID]
	if !ok || !automationInScope(ctx, cur.TenantID, cur.EnvironmentID) {
		return automationNotFound("Playbook")
	}
	if cur.Version != a.Version {
		return automationConflict("This Playbook was changed by someone else.")
	}
	a.Version++
	s.automations[a.ID] = *a
	return nil
}

func (s *InMemoryAutomationStore) GetRevision(ctx context.Context, id string) (*automation.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.revisions[id]
	if !ok || !automationInScope(ctx, r.TenantID, r.EnvironmentID) {
		return nil, automationNotFound("Playbook revision")
	}
	return &r, nil
}

func (s *InMemoryAutomationStore) ListRevisions(ctx context.Context, automationID string) ([]*automation.Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*automation.Revision
	for _, r := range s.revisions {
		if automationInScope(ctx, r.TenantID, r.EnvironmentID) && r.AutomationID == automationID {
			cp := r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RevisionNumber > out[j].RevisionNumber })
	return out, nil
}

func (s *InMemoryAutomationStore) CreateRevision(ctx context.Context, r *automation.Revision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revisions[r.ID] = *r
	return nil
}

func (s *InMemoryAutomationStore) UpdateRevision(ctx context.Context, r *automation.Revision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.revisions[r.ID]
	if !ok || !automationInScope(ctx, cur.TenantID, cur.EnvironmentID) || cur.State != automation.RevisionDraft {
		return automationConflict("Published revisions cannot change.")
	}
	cur.Name, cur.Description, cur.Definition = r.Name, r.Description, r.Definition
	s.revisions[r.ID] = cur
	return nil
}

func (s *InMemoryAutomationStore) SetRevisionState(ctx context.Context, id, from, to string, at *time.Time, by *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.revisions[id]
	if !ok || !automationInScope(ctx, cur.TenantID, cur.EnvironmentID) || cur.State != from {
		return automationConflict("This revision changed meanwhile.")
	}
	cur.State = to
	if at != nil {
		cur.PublishedAt = at
	}
	if by != nil {
		cur.PublishedBy = by
	}
	s.revisions[id] = cur
	return nil
}

func (s *InMemoryAutomationStore) NextRevisionNumber(ctx context.Context, automationID string) (int, error) {
	list, _ := s.ListRevisions(ctx, automationID)
	if len(list) == 0 {
		return 1, nil
	}
	return list[0].RevisionNumber + 1, nil
}

func (s *InMemoryAutomationStore) CreateRun(ctx context.Context, r *automation.Run) (*automation.Run, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.runs {
		if automationInScope(ctx, cur.TenantID, cur.EnvironmentID) && cur.AutomationID == r.AutomationID && cur.OccurrenceKey == r.OccurrenceKey {
			cp := cur
			return &cp, false, nil
		}
	}
	s.runs[r.ID] = *r
	return r, true, nil
}

func (s *InMemoryAutomationStore) GetRun(ctx context.Context, id string) (*automation.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok || !automationInScope(ctx, r.TenantID, r.EnvironmentID) {
		return nil, automationNotFound("Playbook run")
	}
	return &r, nil
}

func (s *InMemoryAutomationStore) ListRuns(ctx context.Context, f automation.RunFilter) ([]*automation.Run, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*automation.Run
	for _, r := range s.runs {
		if automationInScope(ctx, r.TenantID, r.EnvironmentID) && (f.AutomationID == "" || r.AutomationID == f.AutomationID) &&
			(len(f.Outcomes) == 0 || lo.Contains(f.Outcomes, r.BusinessOutcome)) {
			cp := r
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return automationPage(out, f.Limit, f.Offset), len(out), nil
}

func (s *InMemoryAutomationStore) UpdateRun(ctx context.Context, r *automation.Run) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[r.ID]; !ok {
		return automationNotFound("Playbook run")
	}
	s.runs[r.ID] = *r
	return nil
}

func (s *InMemoryAutomationStore) UpsertResult(ctx context.Context, r *automation.StepResult) (*automation.StepResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cur := range s.results {
		if automationInScope(ctx, cur.TenantID, cur.EnvironmentID) && cur.RunID == r.RunID && cur.StepID == r.StepID && cur.TargetID == r.TargetID {
			cp := cur
			return &cp, false, nil
		}
	}
	s.results[r.ID] = *r
	cp := *r
	return &cp, true, nil
}

func (s *InMemoryAutomationStore) GetResult(ctx context.Context, id string) (*automation.StepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.results[id]
	if !ok || !automationInScope(ctx, r.TenantID, r.EnvironmentID) {
		return nil, automationNotFound("Step result")
	}
	return &r, nil
}

func (s *InMemoryAutomationStore) FindEffect(ctx context.Context, key string) (*automation.StepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.results {
		if automationInScope(ctx, r.TenantID, r.EnvironmentID) && lo.FromPtr(r.EffectKey) == key {
			cp := r
			return &cp, nil
		}
	}
	return nil, automationNotFound("Effect")
}

func (s *InMemoryAutomationStore) ClaimEffect(ctx context.Context, resultID, key string) error {
	if holder, err := s.FindEffect(ctx, key); err == nil && holder.ID != resultID {
		return ierr.NewError("effect claimed").WithHint("This effect already happened").Mark(ierr.ErrAlreadyExists)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.results[resultID]
	r.EffectKey = lo.ToPtr(key)
	s.results[resultID] = r
	return nil
}

func (s *InMemoryAutomationStore) UpdateResult(ctx context.Context, r *automation.StepResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.results[r.ID]
	if !ok {
		return automationNotFound("Step result")
	}
	// Columns the repository never overwrites on update.
	r.EffectKey, r.Decision, r.DecidedAt, r.DecidedBy, r.DecisionNote = cur.EffectKey, cur.Decision, cur.DecidedAt, cur.DecidedBy, cur.DecisionNote
	s.results[r.ID] = *r
	return nil
}

func (s *InMemoryAutomationStore) DecideApproval(ctx context.Context, id, decision string, by, note *string, at time.Time) (*automation.StepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.results[id]
	if !ok || !automationInScope(ctx, r.TenantID, r.EnvironmentID) {
		return nil, automationNotFound("Step result")
	}
	late := (decision == automation.DecisionApproved || decision == automation.DecisionRejected) && r.Deadline != nil && !at.Before(*r.Deadline)
	if r.State != automation.ResultWaiting || r.Deadline == nil || r.Decision != nil || late {
		cp := r
		return &cp, automationConflict("This approval was already decided.")
	}
	r.Decision, r.DecidedBy, r.DecisionNote, r.DecidedAt = lo.ToPtr(decision), by, note, &at
	s.results[id] = r
	cp := r
	return &cp, nil
}

func (s *InMemoryAutomationStore) ListResults(ctx context.Context, f automation.ResultFilter) ([]*automation.StepResult, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*automation.StepResult
	for _, r := range s.results {
		if !automationInScope(ctx, r.TenantID, r.EnvironmentID) ||
			(f.AutomationID != "" && r.AutomationID != f.AutomationID) || (f.RunID != "" && r.RunID != f.RunID) ||
			(f.StepID != "" && r.StepID != f.StepID) || (f.TargetID != "" && r.TargetID != f.TargetID) ||
			(f.StepType != "" && r.StepType != f.StepType) || (len(f.States) > 0 && !lo.Contains(f.States, r.State)) ||
			(f.Undecided && r.Decision != nil) {
			continue
		}
		cp := r
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return automationPage(out, f.Limit, f.Offset), len(out), nil
}

func (s *InMemoryAutomationStore) count(ctx context.Context, keep func(automation.StepResult) bool) []automation.StepCount {
	s.mu.Lock()
	defer s.mu.Unlock()
	agg := map[automation.StepCount]int{}
	for _, r := range s.results {
		if automationInScope(ctx, r.TenantID, r.EnvironmentID) && keep(r) {
			agg[automation.StepCount{StepID: r.StepID, State: r.State, Outcome: lo.FromPtr(r.Outcome), Reason: lo.FromPtr(r.Reason)}]++
		}
	}
	out := make([]automation.StepCount, 0, len(agg))
	for k, n := range agg {
		k.Count = n
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StepID+out[i].State < out[j].StepID+out[j].State })
	return out
}

func (s *InMemoryAutomationStore) CountResults(ctx context.Context, runID string) ([]automation.StepCount, error) {
	return s.count(ctx, func(r automation.StepResult) bool { return r.RunID == runID }), nil
}

func (s *InMemoryAutomationStore) CountResultsByAutomation(ctx context.Context, automationID string, since time.Time) ([]automation.StepCount, error) {
	return s.count(ctx, func(r automation.StepResult) bool {
		return r.AutomationID == automationID && !r.CreatedAt.Before(since)
	}), nil
}
