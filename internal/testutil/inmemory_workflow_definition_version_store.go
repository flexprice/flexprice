package testutil

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// InMemoryWorkflowDefinitionVersionStore implements workflow.VersionRepository.
type InMemoryWorkflowDefinitionVersionStore struct {
	*InMemoryStore[*workflow.WorkflowDefinitionVersion]
}

func NewInMemoryWorkflowDefinitionVersionStore() *InMemoryWorkflowDefinitionVersionStore {
	return &InMemoryWorkflowDefinitionVersionStore{
		InMemoryStore: NewInMemoryStore[*workflow.WorkflowDefinitionVersion](),
	}
}

func copyWorkflowVersion(v *workflow.WorkflowDefinitionVersion) *workflow.WorkflowDefinitionVersion {
	if v == nil {
		return nil
	}
	copied := *v
	if v.Definition != nil {
		copied.Definition = append(json.RawMessage(nil), v.Definition...)
	}
	return &copied
}

func workflowVersionScopeMatches(ctx context.Context, v *workflow.WorkflowDefinitionVersion) bool {
	return v.TenantID == types.GetTenantID(ctx) && v.EnvironmentID == types.GetEnvironmentID(ctx)
}

func (s *InMemoryWorkflowDefinitionVersionStore) Create(ctx context.Context, v *workflow.WorkflowDefinitionVersion) error {
	if v == nil {
		return ierr.NewError("workflow definition version cannot be nil").
			WithHint("Workflow definition version cannot be nil").
			Mark(ierr.ErrValidation)
	}
	if v.EnvironmentID == "" {
		v.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.items[v.ID]; exists {
		return ierr.NewError("workflow definition version already exists").
			WithHintf("Workflow definition version %s already exists.", v.ID).
			WithReportableDetails(map[string]any{"workflow_definition_version_id": v.ID}).
			Mark(ierr.ErrAlreadyExists)
	}
	for _, existing := range s.items {
		if existing.TenantID == v.TenantID && existing.EnvironmentID == v.EnvironmentID &&
			existing.WorkflowDefinitionID == v.WorkflowDefinitionID && existing.Version == v.Version {
			return ierr.NewError("workflow definition version already exists").
				WithHint("This workflow was saved by another request at the same time. Save it again.").
				WithReportableDetails(map[string]any{
					"workflow_definition_id": v.WorkflowDefinitionID,
					"version":                v.Version,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
	}

	s.items[v.ID] = copyWorkflowVersion(v)
	return nil
}

func (s *InMemoryWorkflowDefinitionVersionStore) Get(ctx context.Context, id string) (*workflow.WorkflowDefinitionVersion, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	v, exists := s.items[id]
	if !exists || !workflowVersionScopeMatches(ctx, v) {
		return nil, ierr.NewError("workflow definition version not found").
			WithHintf("Workflow version %s was not found.", id).
			WithReportableDetails(map[string]any{"workflow_definition_version_id": id}).
			Mark(ierr.ErrNotFound)
	}
	return copyWorkflowVersion(v), nil
}

func (s *InMemoryWorkflowDefinitionVersionStore) GetByNumber(ctx context.Context, workflowDefinitionID string, version int) (*workflow.WorkflowDefinitionVersion, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, v := range s.items {
		if workflowVersionScopeMatches(ctx, v) && v.WorkflowDefinitionID == workflowDefinitionID && v.Version == version {
			return copyWorkflowVersion(v), nil
		}
	}
	return nil, ierr.NewError("workflow definition version not found").
		WithHintf("Version %d of workflow definition %s was not found.", version, workflowDefinitionID).
		WithReportableDetails(map[string]any{
			"workflow_definition_id": workflowDefinitionID,
			"version":                version,
		}).
		Mark(ierr.ErrNotFound)
}

func (s *InMemoryWorkflowDefinitionVersionStore) GetLatestNumber(ctx context.Context, workflowDefinitionID string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	latest := 0
	for _, v := range s.items {
		if workflowVersionScopeMatches(ctx, v) && v.WorkflowDefinitionID == workflowDefinitionID && v.Version > latest {
			latest = v.Version
		}
	}
	return latest, nil
}

func (s *InMemoryWorkflowDefinitionVersionStore) ListByIDs(ctx context.Context, ids []string) ([]*workflow.WorkflowDefinitionVersion, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}

	out := make([]*workflow.WorkflowDefinitionVersion, 0, len(ids))
	for _, v := range s.items {
		if wanted[v.ID] && workflowVersionScopeMatches(ctx, v) {
			out = append(out, copyWorkflowVersion(v))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *InMemoryWorkflowDefinitionVersionStore) ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error) {
	numbers := make(map[string]int, len(ids))
	if len(ids) == 0 {
		return numbers, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, id := range ids {
		if v, exists := s.items[id]; exists && workflowVersionScopeMatches(ctx, v) {
			numbers[id] = v.Version
		}
	}
	return numbers, nil
}
