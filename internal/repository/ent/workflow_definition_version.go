package ent

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/ent/workflowdefinitionversion"
	domainWorkflow "github.com/flexprice/flexprice/internal/domain/workflow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

type workflowDefinitionVersionRepository struct {
	client postgres.IClient
}

func NewWorkflowDefinitionVersionRepository(client postgres.IClient) domainWorkflow.VersionRepository {
	return &workflowDefinitionVersionRepository{client: client}
}

func (r *workflowDefinitionVersionRepository) Create(ctx context.Context, v *domainWorkflow.WorkflowDefinitionVersion) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition_version", "create", map[string]interface{}{
		"workflow_definition_id": v.WorkflowDefinitionID,
		"version":                v.Version,
	})
	defer FinishSpan(span)

	if v.EnvironmentID == "" {
		v.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.WorkflowDefinitionVersion.Create().
		SetID(v.ID).
		SetTenantID(v.TenantID).
		SetEnvironmentID(v.EnvironmentID).
		SetStatus(string(v.Status)).
		SetWorkflowDefinitionID(v.WorkflowDefinitionID).
		SetVersion(v.Version).
		SetSchemaVersion(v.SchemaVersion).
		SetTriggerType(v.TriggerType).
		SetDefinition(v.Definition).
		SetCreatedAt(v.CreatedAt).
		SetUpdatedAt(v.UpdatedAt).
		SetCreatedBy(v.CreatedBy).
		SetUpdatedBy(v.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == schema.WorkflowDefinitionVersionWorkflowDefinitionIDVersionConstraint {
			return ierr.WithError(err).
				WithHint("This workflow was saved by another request at the same time. Save it again.").
				WithReportableDetails(map[string]any{
					"workflow_definition_id": v.WorkflowDefinitionID,
					"version":                v.Version,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create workflow definition version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *workflowDefinitionVersionRepository) Get(ctx context.Context, id string) (*domainWorkflow.WorkflowDefinitionVersion, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition_version", "get", map[string]interface{}{
		"workflow_definition_version_id": id,
	})
	defer FinishSpan(span)

	v, err := client.WorkflowDefinitionVersion.Query().
		Where(
			workflowdefinitionversion.ID(id),
			workflowdefinitionversion.TenantID(types.GetTenantID(ctx)),
			workflowdefinitionversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Workflow version %s was not found.", id).
				WithReportableDetails(map[string]any{
					"workflow_definition_version_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get workflow definition version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflow.WorkflowDefinitionVersionFromEnt(v), nil
}

func (r *workflowDefinitionVersionRepository) GetByNumber(ctx context.Context, workflowDefinitionID string, version int) (*domainWorkflow.WorkflowDefinitionVersion, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition_version", "get_by_number", map[string]interface{}{
		"workflow_definition_id": workflowDefinitionID,
		"version":                version,
	})
	defer FinishSpan(span)

	v, err := client.WorkflowDefinitionVersion.Query().
		Where(
			workflowdefinitionversion.WorkflowDefinitionID(workflowDefinitionID),
			workflowdefinitionversion.Version(version),
			workflowdefinitionversion.TenantID(types.GetTenantID(ctx)),
			workflowdefinitionversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Version %d of workflow definition %s was not found.", version, workflowDefinitionID).
				WithReportableDetails(map[string]any{
					"workflow_definition_id": workflowDefinitionID,
					"version":                version,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get workflow definition version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflow.WorkflowDefinitionVersionFromEnt(v), nil
}

func (r *workflowDefinitionVersionRepository) GetLatestNumber(ctx context.Context, workflowDefinitionID string) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition_version", "get_latest_number", map[string]interface{}{
		"workflow_definition_id": workflowDefinitionID,
	})
	defer FinishSpan(span)

	v, err := client.WorkflowDefinitionVersion.Query().
		Where(
			workflowdefinitionversion.WorkflowDefinitionID(workflowDefinitionID),
			workflowdefinitionversion.TenantID(types.GetTenantID(ctx)),
			workflowdefinitionversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Order(ent.Desc(workflowdefinitionversion.FieldVersion)).
		Select(workflowdefinitionversion.FieldVersion).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			SetSpanSuccess(span)
			return 0, nil
		}
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to get latest workflow definition version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return v.Version, nil
}

func (r *workflowDefinitionVersionRepository) ListByIDs(ctx context.Context, ids []string) ([]*domainWorkflow.WorkflowDefinitionVersion, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition_version", "list_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	versions, err := client.WorkflowDefinitionVersion.Query().
		Where(
			workflowdefinitionversion.IDIn(ids...),
			workflowdefinitionversion.TenantID(types.GetTenantID(ctx)),
			workflowdefinitionversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list workflow definition versions").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainWorkflow.WorkflowDefinitionVersionFromEntList(versions), nil
}

func (r *workflowDefinitionVersionRepository) ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error) {
	if len(ids) == 0 {
		return map[string]int{}, nil
	}

	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "workflow_definition_version", "list_numbers_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	versions, err := client.WorkflowDefinitionVersion.Query().
		Where(
			workflowdefinitionversion.IDIn(ids...),
			workflowdefinitionversion.TenantID(types.GetTenantID(ctx)),
			workflowdefinitionversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Select(workflowdefinitionversion.FieldID, workflowdefinitionversion.FieldVersion).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list workflow definition versions").
			Mark(ierr.ErrDatabase)
	}

	numbers := make(map[string]int, len(versions))
	for _, v := range versions {
		numbers[v.ID] = v.Version
	}

	SetSpanSuccess(span)
	return numbers, nil
}
