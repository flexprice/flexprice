package workflowdefinition

import (
	"context"
)

// VersionRepository stores workflow definition versions.
type VersionRepository interface {
	Create(ctx context.Context, v *Version) error
	Get(ctx context.Context, id string) (*Version, error)
	GetByNumber(ctx context.Context, workflowDefinitionID string, version int) (*Version, error)
	GetLatestNumber(ctx context.Context, workflowDefinitionID string) (int, error)
	ListByIDs(ctx context.Context, ids []string) ([]*Version, error)
	ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error)
}
