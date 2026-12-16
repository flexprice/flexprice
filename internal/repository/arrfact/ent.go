package arrfact

import (
	"context"

	"github.com/flexprice/flexprice/ent"
	entArrFact "github.com/flexprice/flexprice/ent/arrfact"
	domainARRFact "github.com/flexprice/flexprice/internal/domain/arrfact"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entRepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	arrFactColumnCount    = 14
	maxUpsertRowsPerChunk = 65535 / arrFactColumnCount
	maxDeleteIDsPerChunk  = 10000
)

type repository struct {
	client postgres.IClient
	log    *logger.Logger
}

func NewRepository(client postgres.IClient, log *logger.Logger) Repository {
	return &repository{
		client: client,
		log:    log,
	}
}

func (r *repository) ListBySubscription(ctx context.Context, subscriptionID string) ([]*domainARRFact.ARRFact, error) {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	span := entRepo.StartRepositorySpan(ctx, "arr_fact", "list_by_subscription", map[string]interface{}{
		"tenant_id":       tenantID,
		"environment_id":  environmentID,
		"subscription_id": subscriptionID,
	})
	defer entRepo.FinishSpan(span)

	rows, err := r.client.Reader(ctx).ArrFact.Query().
		Where(
			entArrFact.TenantID(tenantID),
			entArrFact.EnvironmentID(environmentID),
			entArrFact.SubscriptionID(subscriptionID),
		).
		Order(ent.Asc(entArrFact.FieldLineID), ent.Asc(entArrFact.FieldSegStart)).
		All(ctx)
	if err != nil {
		entRepo.SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list ARR facts").
			WithReportableDetails(map[string]any{"subscription_id": subscriptionID}).
			Mark(ierr.ErrDatabase)
	}

	entRepo.SetSpanSuccess(span)
	return FromEntList(rows), nil
}

func (r *repository) ApplyDiff(ctx context.Context, upserts []*domainARRFact.ARRFact, deleteIDs []string) error {
	if len(upserts) == 0 && len(deleteIDs) == 0 {
		return nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	span := entRepo.StartRepositorySpan(ctx, "arr_fact", "apply_diff", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": environmentID,
		"upsert_count":   len(upserts),
		"delete_count":   len(deleteIDs),
	})
	defer entRepo.FinishSpan(span)

	writer := r.client.Writer(ctx)

	for start := 0; start < len(upserts); start += maxUpsertRowsPerChunk {
		chunk := upserts[start:min(start+maxUpsertRowsPerChunk, len(upserts))]
		bulk := make([]*ent.ArrFactCreate, 0, len(chunk))
		for _, f := range chunk {
			id := f.ID()
			if id == "" {
				id = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ARR_FACT)
			}
			bulk = append(bulk, writer.ArrFact.Create().
				SetID(id).
				SetTenantID(tenantID).
				SetEnvironmentID(environmentID).
				SetCustomerID(f.CustomerID()).
				SetSubscriptionID(f.SubscriptionID()).
				SetNillablePlanID(f.PlanID()).
				SetNillableProductID(f.ProductID()).
				SetLineType(f.LineType()).
				SetLineID(f.LineID()).
				SetSegStart(f.SegStart()).
				SetNillableSegEnd(f.SegEnd()).
				SetCurrency(f.Currency()).
				SetGrossArr(f.GrossARR()).
				SetDiscountArr(f.DiscountARR()))
		}

		// Explicit Update* so nullable columns (seg_end, plan_id, product_id) reset to NULL via EXCLUDED when omitted.
		err := writer.ArrFact.CreateBulk(bulk...).
			OnConflictColumns(
				entArrFact.FieldTenantID,
				entArrFact.FieldEnvironmentID,
				entArrFact.FieldLineID,
				entArrFact.FieldSegStart,
			).
			Update(func(u *ent.ArrFactUpsert) {
				u.UpdatePlanID().
					UpdateProductID().
					UpdateLineType().
					UpdateSegEnd().
					UpdateCurrency().
					UpdateGrossArr().
					UpdateDiscountArr()
			}).
			Exec(ctx)
		if err != nil {
			entRepo.SetSpanError(span, err)
			return ierr.WithError(err).
				WithHint("Failed to upsert ARR facts").
				Mark(ierr.ErrDatabase)
		}
	}

	for start := 0; start < len(deleteIDs); start += maxDeleteIDsPerChunk {
		chunk := deleteIDs[start:min(start+maxDeleteIDsPerChunk, len(deleteIDs))]
		_, err := writer.ArrFact.Delete().
			Where(
				entArrFact.TenantID(tenantID),
				entArrFact.EnvironmentID(environmentID),
				entArrFact.IDIn(chunk...),
			).
			Exec(ctx)
		if err != nil {
			entRepo.SetSpanError(span, err)
			return ierr.WithError(err).
				WithHint("Failed to delete ARR facts").
				Mark(ierr.ErrDatabase)
		}
	}

	entRepo.SetSpanSuccess(span)
	return nil
}
