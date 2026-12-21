package workflow

import (
	"context"
)

// VersionRepository stores workflow definition versions.
type VersionRepository interface {
	Create(ctx context.Context, v *WorkflowDefinitionVersion) error
	Get(ctx context.Context, id string) (*WorkflowDefinitionVersion, error)
	GetByNumber(ctx context.Context, workflowDefinitionID string, version int) (*WorkflowDefinitionVersion, error)
	GetLatestNumber(ctx context.Context, workflowDefinitionID string) (int, error)
	ListByIDs(ctx context.Context, ids []string) ([]*WorkflowDefinitionVersion, error)
	ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error)
}
