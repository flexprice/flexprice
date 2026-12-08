package ent

import (
	"context"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/customerdeletioncategory"
	"github.com/flexprice/flexprice/ent/customerdeletionrequest"
	"github.com/flexprice/flexprice/ent/predicate"
	domaincd "github.com/flexprice/flexprice/internal/domain/customerdeletion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

var customerDeletionSortFields = map[string]string{
	"created_at":   customerdeletionrequest.FieldCreatedAt,
	"updated_at":   customerdeletionrequest.FieldUpdatedAt,
	"requested_at": customerdeletionrequest.FieldRequestedAt,
	"state":        customerdeletionrequest.FieldState,
}

type customerDeletionRepository struct {
	client postgres.IClient
	logger *logger.Logger
}

func NewCustomerDeletionRepository(client postgres.IClient, logger *logger.Logger) domaincd.Repository {
	return &customerDeletionRepository{
		client: client,
		logger: logger,
	}
}

func (r *customerDeletionRepository) Create(ctx context.Context, request *domaincd.CustomerDeletionRequest, categories []*domaincd.CustomerDeletionCategory) error {
	if request == nil {
		return ierr.NewError("deletion request is required").
			WithHint("A deletion request must be provided").
			Mark(ierr.ErrValidation)
	}

	// SLA clock cannot start at zero
	if request.RequestedAt.IsZero() {
		return ierr.NewError("requested_at is required").
			WithHint("A deletion request must carry its request time").
			Mark(ierr.ErrValidation)
	}

	span := StartRepositorySpan(ctx, "customer_deletion_request", "create", map[string]interface{}{
		"request_id":  request.ID,
		"customer_id": request.CustomerID,
	})
	defer FinishSpan(span)

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	err := r.client.WithTx(ctx, func(txCtx context.Context) error {
		client := r.client.Writer(txCtx)

		create := client.CustomerDeletionRequest.
			Create().
			SetID(request.ID).
			SetTenantID(tenantID).
			SetEnvironmentID(environmentID).
			SetCustomerID(request.CustomerID).
			SetExternalID(request.ExternalID).
			SetSubjectRef(request.SubjectRef).
			SetState(request.State).
			SetRequestedAt(request.RequestedAt).
			SetRequestedVia(request.RequestedVia).
			SetStatus(string(request.Status)).
			SetCreatedBy(request.CreatedBy).
			SetUpdatedBy(request.UpdatedBy)

		if request.SuppressedAt != nil {
			create = create.SetSuppressedAt(*request.SuppressedAt)
		}
		if request.RedactedAt != nil {
			create = create.SetRedactedAt(*request.RedactedAt)
		}
		if request.CooldownUntil != nil {
			create = create.SetCooldownUntil(*request.CooldownUntil)
		}
		if request.IrreversibleStartedAt != nil {
			create = create.SetIrreversibleStartedAt(*request.IrreversibleStartedAt)
		}
		if request.RetentionPolicy != nil {
			create = create.SetRetentionPolicy(request.RetentionPolicy)
		}
		if request.FailureReason != "" {
			create = create.SetFailureReason(request.FailureReason)
		}

		if _, err := create.Save(txCtx); err != nil {
			if ent.IsConstraintError(err) {
				return ierr.WithError(err).
					WithHint("An open deletion request already exists for this customer").
					WithReportableDetails(map[string]any{
						"customer_id": request.CustomerID,
					}).
					Mark(ierr.ErrAlreadyExists)
			}
			return ierr.WithError(err).
				WithHint("Failed to create customer deletion request").
				Mark(ierr.ErrDatabase)
		}

		for _, category := range categories {
			if category == nil {
				continue
			}

			categoryCreate := client.CustomerDeletionCategory.
				Create().
				SetID(category.ID).
				SetTenantID(tenantID).
				SetEnvironmentID(environmentID).
				SetRequestID(request.ID).
				SetCategory(category.Category).
				SetDisposition(category.Disposition).
				SetStatus(string(category.Status)).
				SetCreatedBy(category.CreatedBy).
				SetUpdatedBy(category.UpdatedBy)

			if category.LegalBasis != "" {
				categoryCreate = categoryCreate.SetLegalBasis(category.LegalBasis)
			}
			if category.VerifiedAt != nil {
				categoryCreate = categoryCreate.SetVerifiedAt(*category.VerifiedAt)
			}
			if category.VerificationResult != nil {
				categoryCreate = categoryCreate.SetVerificationResult(category.VerificationResult)
			}

			if _, err := categoryCreate.Save(txCtx); err != nil {
				if ent.IsConstraintError(err) {
					return ierr.WithError(err).
						WithHint("A category row already exists for this request and category").
						WithReportableDetails(map[string]any{
							"request_id": request.ID,
							"category":   category.Category.String(),
						}).
						Mark(ierr.ErrAlreadyExists)
				}
				return ierr.WithError(err).
					WithHint("Failed to create customer deletion category").
					Mark(ierr.ErrDatabase)
			}
		}

		return nil
	})

	if err != nil {
		SetSpanError(span, err)
		return err
	}

	SetSpanSuccess(span)
	return nil
}

// Closed rows accumulate per customer
func (r *customerDeletionRepository) GetByCustomerID(ctx context.Context, customerID string) (*domaincd.CustomerDeletionRequest, error) {
	span := StartRepositorySpan(ctx, "customer_deletion_request", "get_by_customer_id", map[string]interface{}{
		"customer_id": customerID,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	request, err := client.CustomerDeletionRequest.
		Query().
		Where(
			customerdeletionrequest.CustomerID(customerID),
			customerdeletionrequest.TenantID(types.GetTenantID(ctx)),
			customerdeletionrequest.EnvironmentID(types.GetEnvironmentID(ctx)),
			customerdeletionrequest.StateIn(domaincd.OpenStates()...),
			customerdeletionrequest.StatusEQ(string(types.StatusPublished)),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.NewError("customer deletion request not found").
				WithHintf("No deletion request exists for customer %s", customerID).
				WithReportableDetails(map[string]any{
					"customer_id": customerID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get customer deletion request").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domaincd.FromEnt(request), nil
}

// Cleared snapshots are invisible
func (r *customerDeletionRepository) GetByExternalID(ctx context.Context, externalID string) (*domaincd.CustomerDeletionRequest, error) {
	span := StartRepositorySpan(ctx, "customer_deletion_request", "get_by_external_id", map[string]interface{}{
		"external_id": externalID,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	request, err := client.CustomerDeletionRequest.
		Query().
		Where(
			customerdeletionrequest.ExternalID(externalID),
			customerdeletionrequest.TenantID(types.GetTenantID(ctx)),
			customerdeletionrequest.EnvironmentID(types.GetEnvironmentID(ctx)),
			customerdeletionrequest.StatusEQ(string(types.StatusPublished)),
		).
		Order(ent.Desc(customerdeletionrequest.FieldRequestedAt)).
		First(ctx)

	if err != nil {
		SetSpanError(span, err)

		if ent.IsNotFound(err) {
			return nil, ierr.NewError("customer deletion request not found").
				WithHintf("No deletion request exists for external ID %s", externalID).
				WithReportableDetails(map[string]any{
					"external_id": externalID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to get customer deletion request by external ID").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domaincd.FromEnt(request), nil
}

func (r *customerDeletionRepository) ListCategories(ctx context.Context, requestID string) ([]*domaincd.CustomerDeletionCategory, error) {
	span := StartRepositorySpan(ctx, "customer_deletion_category", "list_categories", map[string]interface{}{
		"request_id": requestID,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	categories, err := client.CustomerDeletionCategory.
		Query().
		Where(
			customerdeletioncategory.RequestID(requestID),
			customerdeletioncategory.TenantID(types.GetTenantID(ctx)),
			customerdeletioncategory.EnvironmentID(types.GetEnvironmentID(ctx)),
			customerdeletioncategory.StatusEQ(string(types.StatusPublished)),
		).
		Order(ent.Asc(customerdeletioncategory.FieldCategory)).
		All(ctx)

	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list customer deletion categories").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return domaincd.CategoryListFromEnt(categories), nil
}

func (r *customerDeletionRepository) listPredicates(ctx context.Context, filter *types.CustomerDeletionFilter) []predicate.CustomerDeletionRequest {
	preds := []predicate.CustomerDeletionRequest{
		customerdeletionrequest.TenantID(types.GetTenantID(ctx)),
		customerdeletionrequest.EnvironmentID(types.GetEnvironmentID(ctx)),
		customerdeletionrequest.StatusEQ(filter.GetStatus()),
	}
	if len(filter.States) > 0 {
		preds = append(preds, customerdeletionrequest.StateIn(filter.States...))
	}
	if len(filter.CustomerIDs) > 0 {
		preds = append(preds, customerdeletionrequest.CustomerIDIn(filter.CustomerIDs...))
	}
	if filter.SubjectRef != "" {
		preds = append(preds, customerdeletionrequest.SubjectRef(filter.SubjectRef))
	}
	if filter.TimeRangeFilter != nil {
		if filter.StartTime != nil {
			preds = append(preds, customerdeletionrequest.RequestedAtGTE(*filter.StartTime))
		}
		if filter.EndTime != nil {
			preds = append(preds, customerdeletionrequest.RequestedAtLTE(*filter.EndTime))
		}
	}
	return preds
}

func (r *customerDeletionRepository) List(ctx context.Context, filter *types.CustomerDeletionFilter) ([]*domaincd.CustomerDeletionRequest, error) {
	if filter == nil {
		filter = types.NewCustomerDeletionFilter()
	}

	span := StartRepositorySpan(ctx, "customer_deletion_request", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	sortField, ok := customerDeletionSortFields[filter.GetSort()]
	if !ok {
		err := ierr.NewError("invalid sort field").
			WithHintf("Cannot sort deletion requests by %s", filter.GetSort()).
			Mark(ierr.ErrValidation)
		SetSpanError(span, err)
		return nil, err
	}

	query := r.client.Reader(ctx).CustomerDeletionRequest.
		Query().
		Where(r.listPredicates(ctx, filter)...)

	if filter.GetOrder() == types.OrderDesc {
		query = query.Order(ent.Desc(sortField), ent.Desc(customerdeletionrequest.FieldID))
	} else {
		query = query.Order(ent.Asc(sortField), ent.Asc(customerdeletionrequest.FieldID))
	}
	if filter.GetLimit() > 0 {
		query = query.Limit(filter.GetLimit())
	}
	if filter.GetOffset() > 0 {
		query = query.Offset(filter.GetOffset())
	}

	requests, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list customer deletion requests").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return lo.Map(requests, func(e *ent.CustomerDeletionRequest, _ int) *domaincd.CustomerDeletionRequest {
		return domaincd.FromEnt(e)
	}), nil
}

func (r *customerDeletionRepository) Count(ctx context.Context, filter *types.CustomerDeletionFilter) (int, error) {
	if filter == nil {
		filter = types.NewCustomerDeletionFilter()
	}

	span := StartRepositorySpan(ctx, "customer_deletion_request", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	count, err := r.client.Reader(ctx).CustomerDeletionRequest.
		Query().
		Where(r.listPredicates(ctx, filter)...).
		Count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to count customer deletion requests").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

func (r *customerDeletionRepository) ListCategoriesByRequestIDs(ctx context.Context, requestIDs []string) (map[string][]*domaincd.CustomerDeletionCategory, error) {
	span := StartRepositorySpan(ctx, "customer_deletion_category", "list_categories_by_request_ids", map[string]interface{}{
		"request_count": len(requestIDs),
	})
	defer FinishSpan(span)

	grouped := make(map[string][]*domaincd.CustomerDeletionCategory, len(requestIDs))
	if len(requestIDs) == 0 {
		SetSpanSuccess(span)
		return grouped, nil
	}

	categories, err := r.client.Reader(ctx).CustomerDeletionCategory.
		Query().
		Where(
			customerdeletioncategory.RequestIDIn(requestIDs...),
			customerdeletioncategory.TenantID(types.GetTenantID(ctx)),
			customerdeletioncategory.EnvironmentID(types.GetEnvironmentID(ctx)),
			customerdeletioncategory.StatusEQ(string(types.StatusPublished)),
		).
		Order(ent.Asc(customerdeletioncategory.FieldCategory)).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list customer deletion categories").
			Mark(ierr.ErrDatabase)
	}

	for _, c := range domaincd.CategoryListFromEnt(categories) {
		grouped[c.RequestID] = append(grouped[c.RequestID], c)
	}

	SetSpanSuccess(span)
	return grouped, nil
}

func (r *customerDeletionRepository) UpdateState(ctx context.Context, requestID string, from, to types.CustomerDeletionState) error {
	span := StartRepositorySpan(ctx, "customer_deletion_request", "update_state", map[string]interface{}{
		"request_id": requestID,
		"from":       from.String(),
		"to":         to.String(),
	})
	defer FinishSpan(span)

	if !domaincd.CanTransition(from, to) {
		err := ierr.NewError("illegal customer deletion state transition").
			WithHintf("Cannot transition a deletion request from %s to %s", from, to).
			WithReportableDetails(map[string]any{
				"request_id": requestID,
				"from":       from.String(),
				"to":         to.String(),
			}).
			Mark(ierr.ErrValidation)
		SetSpanError(span, err)
		return err
	}

	client := r.client.Writer(ctx)
	update := client.CustomerDeletionRequest.
		Update().
		Where(
			customerdeletionrequest.ID(requestID),
			customerdeletionrequest.State(from),
			customerdeletionrequest.TenantID(types.GetTenantID(ctx)),
			customerdeletionrequest.EnvironmentID(types.GetEnvironmentID(ctx)),
			customerdeletionrequest.StatusEQ(string(types.StatusPublished)),
		).
		SetState(to)

	// Purge key must not outlive request
	if domaincd.IsTerminalState(to) {
		update = update.ClearExternalID()
	}

	affected, err := update.Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to update customer deletion request state").
			Mark(ierr.ErrDatabase)
	}

	if affected == 0 {
		err := ierr.NewError("customer deletion request state transition rejected").
			WithHintf("No request %s in state %s for this tenant and environment", requestID, from).
			WithReportableDetails(map[string]any{
				"request_id": requestID,
				"from":       from.String(),
				"to":         to.String(),
			}).
			Mark(ierr.ErrNotFound)
		SetSpanError(span, err)
		return err
	}

	SetSpanSuccess(span)
	return nil
}
