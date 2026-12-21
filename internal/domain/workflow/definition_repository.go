package workflow

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores workflows.
type Repository interface {
	Create(ctx context.Context, f *WorkflowDefinition) error
	Get(ctx context.Context, id string) (*WorkflowDefinition, error)
	GetByLookupKey(ctx context.Context, lookupKey string) (*WorkflowDefinition, error)
	ListByIDs(ctx context.Context, ids []string) ([]*WorkflowDefinition, error)
	List(ctx context.Context, filter *types.WorkflowDefinitionFilter) ([]*WorkflowDefinition, error)
	Count(ctx context.Context, filter *types.WorkflowDefinitionFilter) (int, error)
	SetCurrentVersion(ctx context.Context, id, name, versionID string) (*WorkflowDefinition, error)
	// Update writes the definition's name, current version, enabled flag and position.
	Update(ctx context.Context, f *WorkflowDefinition) (*WorkflowDefinition, error)
	Archive(ctx context.Context, id string) error
}
