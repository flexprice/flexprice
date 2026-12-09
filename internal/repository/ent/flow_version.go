package ent

import (
	"context"
	"errors"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/flowversion"
	"github.com/flexprice/flexprice/ent/schema"
	domainFlow "github.com/flexprice/flexprice/internal/domain/flow"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
)

type flowVersionRepository struct {
	client postgres.IClient
}

func NewFlowVersionRepository(client postgres.IClient) domainFlow.VersionRepository {
	return &flowVersionRepository{client: client}
}

func (r *flowVersionRepository) Create(ctx context.Context, v *domainFlow.Version) error {
	client := r.client.Writer(ctx)

	span := StartRepositorySpan(ctx, "flow_version", "create", map[string]interface{}{
		"flow_id": v.FlowID,
		"version": v.Version,
	})
	defer FinishSpan(span)

	if v.EnvironmentID == "" {
		v.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.FlowVersion.Create().
		SetID(v.ID).
		SetTenantID(v.TenantID).
		SetEnvironmentID(v.EnvironmentID).
		SetStatus(string(v.Status)).
		SetFlowID(v.FlowID).
		SetVersion(v.Version).
		SetSchemaVersion(v.SchemaVersion).
		SetDefinition(v.Definition).
		SetCreatedAt(v.CreatedAt).
		SetUpdatedAt(v.UpdatedAt).
		SetCreatedBy(v.CreatedBy).
		SetUpdatedBy(v.UpdatedBy).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		var pqErr *pq.Error
		if ent.IsConstraintError(err) && errors.As(err, &pqErr) && pqErr.Constraint == schema.FlowVersionFlowIDVersionConstraint {
			return ierr.WithError(err).
				WithHint("This flow was saved by another request at the same time. Save it again.").
				WithReportableDetails(map[string]any{
					"flow_id": v.FlowID,
					"version": v.Version,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create flow version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *flowVersionRepository) Get(ctx context.Context, id string) (*domainFlow.Version, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_version", "get", map[string]interface{}{
		"flow_version_id": id,
	})
	defer FinishSpan(span)

	v, err := client.FlowVersion.Query().
		Where(
			flowversion.ID(id),
			flowversion.TenantID(types.GetTenantID(ctx)),
			flowversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Flow version %s was not found.", id).
				WithReportableDetails(map[string]any{
					"flow_version_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get flow version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.VersionFromEnt(v), nil
}

func (r *flowVersionRepository) GetByNumber(ctx context.Context, flowID string, version int) (*domainFlow.Version, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_version", "get_by_number", map[string]interface{}{
		"flow_id": flowID,
		"version": version,
	})
	defer FinishSpan(span)

	v, err := client.FlowVersion.Query().
		Where(
			flowversion.FlowID(flowID),
			flowversion.Version(version),
			flowversion.TenantID(types.GetTenantID(ctx)),
			flowversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Version %d of flow %s was not found.", version, flowID).
				WithReportableDetails(map[string]any{
					"flow_id": flowID,
					"version": version,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get flow version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.VersionFromEnt(v), nil
}

func (r *flowVersionRepository) GetLatestNumber(ctx context.Context, flowID string) (int, error) {
	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_version", "get_latest_number", map[string]interface{}{
		"flow_id": flowID,
	})
	defer FinishSpan(span)

	v, err := client.FlowVersion.Query().
		Where(
			flowversion.FlowID(flowID),
			flowversion.TenantID(types.GetTenantID(ctx)),
			flowversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Order(ent.Desc(flowversion.FieldVersion)).
		Select(flowversion.FieldVersion).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			SetSpanSuccess(span)
			return 0, nil
		}
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to get latest flow version").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return v.Version, nil
}

func (r *flowVersionRepository) ListByIDs(ctx context.Context, ids []string) ([]*domainFlow.Version, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_version", "list_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	versions, err := client.FlowVersion.Query().
		Where(
			flowversion.IDIn(ids...),
			flowversion.TenantID(types.GetTenantID(ctx)),
			flowversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list flow versions").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domainFlow.VersionFromEntList(versions), nil
}

func (r *flowVersionRepository) ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error) {
	if len(ids) == 0 {
		return map[string]int{}, nil
	}

	client := r.client.Reader(ctx)

	span := StartRepositorySpan(ctx, "flow_version", "list_numbers_by_ids", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	versions, err := client.FlowVersion.Query().
		Where(
			flowversion.IDIn(ids...),
			flowversion.TenantID(types.GetTenantID(ctx)),
			flowversion.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Select(flowversion.FieldID, flowversion.FieldVersion).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list flow versions").
			Mark(ierr.ErrDatabase)
	}

	numbers := make(map[string]int, len(versions))
	for _, v := range versions {
		numbers[v.ID] = v.Version
	}

	SetSpanSuccess(span)
	return numbers, nil
}
