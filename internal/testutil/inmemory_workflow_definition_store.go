package testutil

import (
	"context"
	"sort"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// InMemoryWorkflowDefinitionStore implements workflow.Repository.
type InMemoryWorkflowDefinitionStore struct {
	*InMemoryStore[*workflow.WorkflowDefinition]
}

func NewInMemoryWorkflowDefinitionStore() *InMemoryWorkflowDefinitionStore {
	return &InMemoryWorkflowDefinitionStore{
		InMemoryStore: NewInMemoryStore[*workflow.WorkflowDefinition](),
	}
}

func copyWorkflowDefinition(f *workflow.WorkflowDefinition) *workflow.WorkflowDefinition {
	if f == nil {
		return nil
	}
	copied := *f
	return &copied
}

func workflowDefinitionScopeMatches(ctx context.Context, f *workflow.WorkflowDefinition) bool {
	return f.TenantID == types.GetTenantID(ctx) && f.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryWorkflowDefinitionStore) Create(ctx context.Context, f *workflow.WorkflowDefinition) error {
	if f == nil {
		return ierr.NewError("workflow definition cannot be nil").
			WithHint("Workflow definition cannot be nil").
			Mark(ierr.ErrValidation)
	}
	if f.EnvironmentID == "" {
		f.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	if f.WorkflowUseCase == "" {
		f.WorkflowUseCase = types.WorkflowUseCaseAutomation
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.items[f.ID]; exists {
		return ierr.NewError("workflow definition already exists").
			WithHintf("Workflow definition %s already exists.", f.ID).
			WithReportableDetails(map[string]any{"workflow_definition_id": f.ID}).
			Mark(ierr.ErrAlreadyExists)
	}
	for _, existing := range s.items {
		if existing.TenantID == f.TenantID && existing.EnvironmentID == f.EnvironmentID &&
			existing.LookupKey == f.LookupKey && existing.Status == types.StatusPublished {
			return ierr.NewError("workflow definition lookup key already exists").
				WithHintf("A workflow with lookup key %s already exists.", f.LookupKey).
				WithReportableDetails(map[string]any{"lookup_key": f.LookupKey}).
				Mark(ierr.ErrAlreadyExists)
		}
		if f.IsDefault && existing.IsDefault && existing.TenantID == f.TenantID && existing.EnvironmentID == f.EnvironmentID &&
			existing.WorkflowUseCase == f.WorkflowUseCase {
			return ierr.NewError("default workflow definition already exists").
				WithHint("A default workflow already exists for this use case.").
				Mark(ierr.ErrAlreadyExists)
		}
	}

	s.items[f.ID] = copyWorkflowDefinition(f)
	return nil
}

func (s *InMemoryWorkflowDefinitionStore) Get(ctx context.Context, id string) (*workflow.WorkflowDefinition, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	f, exists := s.items[id]
	if !exists || !workflowDefinitionScopeMatches(ctx, f) {
		return nil, ierr.NewError("workflow definition not found").
			WithHintf("Workflow definition %s was not found.", id).
			WithReportableDetails(map[string]any{"workflow_definition_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return copyWorkflowDefinition(f), nil
}

func (s *InMemoryWorkflowDefinitionStore) GetByLookupKey(ctx context.Context, lookupKey string) (*workflow.WorkflowDefinition, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, f := range s.items {
		if workflowDefinitionScopeMatches(ctx, f) && f.LookupKey == lookupKey && f.Status == types.StatusPublished {
			return copyWorkflowDefinition(f), nil
		}
	}
	return nil, ierr.NewError("workflow definition not found").
		WithHintf("Workflow definition %s was not found.", lookupKey).
		WithReportableDetails(map[string]any{"lookup_key": lookupKey}).
		Mark(ierr.ErrNotFound)
}

func workflowDefinitionFilterFn(ctx context.Context, f *workflow.WorkflowDefinition, filter interface{}) bool {
	if !workflowDefinitionScopeMatches(ctx, f) {
		return false
	}

	filtered, ok := filter.(*types.WorkflowDefinitionFilter)
	if !ok || filtered == nil {
		return f.Status == types.StatusPublished
	}

	status := types.StatusPublished
	if filtered.QueryFilter != nil && filtered.QueryFilter.Status != nil {
		status = *filtered.QueryFilter.Status
	}
	if f.Status != status {
		return false
	}
	if filtered.WorkflowUseCase != "" && f.WorkflowUseCase != filtered.WorkflowUseCase {
		return false
	}
	if len(filtered.LookupKeys) > 0 {
		matched := false
		for _, lookupKey := range filtered.LookupKeys {
			if f.LookupKey == lookupKey {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if filtered.TimeRangeFilter != nil {
		if filtered.StartTime != nil && f.CreatedAt.Before(*filtered.StartTime) {
			return false
		}
		if filtered.EndTime != nil && f.CreatedAt.After(*filtered.EndTime) {
			return false
		}
	}
	return true
}

func workflowDefinitionSortFn(i, j *workflow.WorkflowDefinition) bool {
	if i.CreatedAt.Equal(j.CreatedAt) {
		return i.ID < j.ID
	}
	return i.CreatedAt.After(j.CreatedAt)
}

func (s *InMemoryWorkflowDefinitionStore) ListByIDs(ctx context.Context, ids []string) ([]*workflow.WorkflowDefinition, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}

	out := make([]*workflow.WorkflowDefinition, 0, len(ids))
	for _, f := range s.items {
		if wanted[f.ID] && workflowDefinitionScopeMatches(ctx, f) {
			out = append(out, copyWorkflowDefinition(f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *InMemoryWorkflowDefinitionStore) List(ctx context.Context, filter *types.WorkflowDefinitionFilter) ([]*workflow.WorkflowDefinition, error) {
	definitions, err := s.InMemoryStore.List(ctx, filter, workflowDefinitionFilterFn, workflowDefinitionSortFn)
	if err != nil {
		return nil, err
	}

	out := make([]*workflow.WorkflowDefinition, len(definitions))
	for i, f := range definitions {
		out[i] = copyWorkflowDefinition(f)
	}
	return out, nil
}

func (s *InMemoryWorkflowDefinitionStore) Count(ctx context.Context, filter *types.WorkflowDefinitionFilter) (int, error) {
	return s.InMemoryStore.Count(ctx, filter, workflowDefinitionFilterFn)
}

func (s *InMemoryWorkflowDefinitionStore) SetCurrentVersion(ctx context.Context, id, name, versionID string) (*workflow.WorkflowDefinition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, exists := s.items[id]
	if !exists || !workflowDefinitionScopeMatches(ctx, f) || f.Status != types.StatusPublished {
		return nil, ierr.NewError("workflow definition not found").
			WithHintf("Workflow definition %s was not found.", id).
			Mark(ierr.ErrNotFound)
	}

	updated := copyWorkflowDefinition(f)
	updated.Name = name
	updated.CurrentVersionID = versionID
	updated.UpdatedAt = clock.Now()
	updated.UpdatedBy = types.GetUserID(ctx)
	s.items[id] = updated
	return copyWorkflowDefinition(updated), nil
}

func (s *InMemoryWorkflowDefinitionStore) Update(ctx context.Context, f *workflow.WorkflowDefinition) (*workflow.WorkflowDefinition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, exists := s.items[f.ID]
	if !exists || !workflowDefinitionScopeMatches(ctx, existing) || existing.Status != types.StatusPublished {
		return nil, ierr.NewError("workflow definition not found").
			WithHintf("Workflow definition %s was not found.", f.ID).
			Mark(ierr.ErrNotFound)
	}

	updated := copyWorkflowDefinition(existing)
	updated.Name = f.Name
	updated.CurrentVersionID = f.CurrentVersionID
	updated.Enabled = f.Enabled
	updated.Position = f.Position
	updated.UpdatedAt = clock.Now()
	updated.UpdatedBy = types.GetUserID(ctx)
	s.items[f.ID] = updated
	return copyWorkflowDefinition(updated), nil
}

func (s *InMemoryWorkflowDefinitionStore) Archive(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, exists := s.items[id]
	if !exists || !workflowDefinitionScopeMatches(ctx, f) || f.Status != types.StatusPublished {
		return ierr.NewError("workflow definition not found").
			WithHintf("Workflow definition %s was not found.", id).
			Mark(ierr.ErrNotFound)
	}

	updated := copyWorkflowDefinition(f)
	updated.Status = types.StatusArchived
	updated.UpdatedAt = clock.Now()
	updated.UpdatedBy = types.GetUserID(ctx)
	s.items[id] = updated
	return nil
}
