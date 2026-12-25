package ent

import (
	"context"
	"time"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/clock"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// subscriptionLineItemBatchSize is the maximum number of line items to insert in a single
// bulk operation. PostgreSQL limits the total number of parameters to 65535; batching
// prevents hitting that ceiling when a subscription has many line items.
const subscriptionLineItemBatchSize = 1000

// lineItemLineageMaxDepth bounds each direction of the lineage walk so a corrupt pointer cycle cannot loop forever.
const lineItemLineageMaxDepth = 100

// lineItemLineageQuery walks predecessor pointers up and successor pointers down from the anchor,
// within its subscription. Rows versioned before the lineage columns existed hold the pointers in metadata.
const lineItemLineageQuery = `
	WITH RECURSIVE
	anchor AS (
		SELECT id, subscription_id
		FROM subscription_line_items
		WHERE id = $1 AND tenant_id = $2 AND environment_id = $3
	),
	up AS (
		SELECT li.id, COALESCE(li.predecessor_line_item_id, li.metadata->>$4) AS next_id, 0 AS depth
		FROM subscription_line_items li JOIN anchor a ON li.id = a.id
		UNION
		SELECT li.id, COALESCE(li.predecessor_line_item_id, li.metadata->>$4), up.depth + 1
		FROM subscription_line_items li
		JOIN up ON li.id = up.next_id
		JOIN anchor a ON li.subscription_id = a.subscription_id
		WHERE li.tenant_id = $2 AND li.environment_id = $3 AND up.depth < $6
	),
	down AS (
		SELECT li.id, COALESCE(li.successor_line_item_id, li.metadata->>$5) AS next_id, 0 AS depth
		FROM subscription_line_items li JOIN anchor a ON li.id = a.id
		UNION
		SELECT li.id, COALESCE(li.successor_line_item_id, li.metadata->>$5), down.depth + 1
		FROM subscription_line_items li
		JOIN down ON li.id = down.next_id
		JOIN anchor a ON li.subscription_id = a.subscription_id
		WHERE li.tenant_id = $2 AND li.environment_id = $3 AND down.depth < $6
	)
	SELECT id FROM up
	UNION
	SELECT id FROM down
`

type subscriptionLineItemRepository struct {
	client    postgres.IClient
	log       *logger.Logger
	queryOpts SubscriptionLineItemQueryOptions
}

// NewSubscriptionLineItemRepository creates a new subscription line item repository
func NewSubscriptionLineItemRepository(client postgres.IClient, log *logger.Logger) subscription.LineItemRepository {
	return &subscriptionLineItemRepository{
		client:    client,
		log:       log,
		queryOpts: SubscriptionLineItemQueryOptions{},
	}
}

// applyActiveLineItemFilter applies the filter to ensure only active subscription line items are returned
// Active line items are those where EndDate is nil or EndDate >= reference (e.g. billing/usage window start).
func (o *SubscriptionLineItemQueryOptions) applyActiveLineItemFilter(query *ent.SubscriptionLineItemQuery, currentPeriodStart *time.Time) *ent.SubscriptionLineItemQuery {
	if currentPeriodStart == nil {
		return query
	}

	return query.Where(
		subscriptionlineitem.Status(string(types.StatusPublished)),
		subscriptionlineitem.Or(
			subscriptionlineitem.EndDateGTE(*currentPeriodStart),
			subscriptionlineitem.EndDateIsNil(),
		),
	)
}

// Create creates a new subscription line item
func (r *subscriptionLineItemRepository) Create(ctx context.Context, item *subscription.SubscriptionLineItem) error {
	span := StartRepositorySpan(ctx, "subscription_line_item", "create", map[string]interface{}{
		"subscription_id": item.SubscriptionID,
		"price_id":        item.PriceID,
		"tenant_id":       item.TenantID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	r.log.Debug(ctx, "creating subscription line item",
		"line_item_id", item.ID,
		"subscription_id", item.SubscriptionID,
		"price_id", item.PriceID,
		"tenant_id", item.TenantID,
	)

	// Set environment ID from context if not already set
	if item.EnvironmentID == "" {
		item.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	_, err := client.SubscriptionLineItem.Create().
		SetID(item.ID).
		SetSubscriptionID(item.SubscriptionID).
		SetCustomerID(item.CustomerID).
		SetNillableEntityID(types.ToNillableString(item.EntityID)).
		SetNillableEntityType(func() *types.InvoiceLineItemEntityType {
			if item.EntityType == "" {
				return nil
			}
			t := types.InvoiceLineItemEntityType(item.EntityType)
			return &t
		}()).
		SetNillablePlanDisplayName(types.ToNillableString(item.PlanDisplayName)).
		SetPriceID(item.PriceID).
		SetNillablePriceType(func() *types.PriceType {
			if item.PriceType == "" {
				return nil
			}
			t := types.PriceType(item.PriceType)
			return &t
		}()).
		SetNillableMeterID(types.ToNillableString(item.MeterID)).
		SetNillableMeterDisplayName(types.ToNillableString(item.MeterDisplayName)).
		SetNillablePriceUnitID(item.PriceUnitID).
		SetNillablePriceUnit(item.PriceUnit).
		SetNillableDisplayName(types.ToNillableString(item.DisplayName)).
		SetQuantity(item.Quantity).
		SetCurrency(item.Currency).
		SetBillingPeriod(item.BillingPeriod).
		SetBillingPeriodCount(max(item.BillingPeriodCount, 1)).
		SetNillableStartDate(types.ToNillableTime(item.StartDate)).
		SetNillableEndDate(types.ToNillableTime(item.EndDate)).
		SetNillableSubscriptionPhaseID(item.SubscriptionPhaseID).
		SetNillableAddonAssociationID(item.AddonAssociationID).
		SetNillablePredecessorLineItemID(item.PredecessorLineItemID).
		SetNillableSuccessorLineItemID(item.SuccessorLineItemID).
		SetInvoiceCadence(item.InvoiceCadence).
		SetMetadata(item.Metadata).
		// Commitment fields
		SetNillableCommitmentAmount(item.CommitmentAmount).
		SetNillableCommitmentQuantity(item.CommitmentQuantity).
		SetNillableCommitmentType(types.ToNillableString(string(item.CommitmentType))).
		SetNillableCommitmentOverageFactor(item.CommitmentOverageFactor).
		SetCommitmentTrueUpEnabled(item.CommitmentTrueUpEnabled).
		SetCommitmentWindowed(item.CommitmentWindowed).
		SetNillableCommitmentDuration(item.CommitmentDuration).
		SetCommitmentTimeBuckets(item.CommitmentTimeBuckets).
		SetTenantID(item.TenantID).
		SetEnvironmentID(item.EnvironmentID).
		SetStatus(string(item.Status)).
		SetCreatedBy(item.CreatedBy).
		SetUpdatedBy(item.UpdatedBy).
		SetCreatedAt(item.CreatedAt).
		SetUpdatedAt(item.UpdatedAt).
		Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsConstraintError(err) {
			return ierr.WithError(err).
				WithHintf("A subscription line item with ID %s already exists", item.ID).
				WithReportableDetails(map[string]interface{}{
					"line_item_id":    item.ID,
					"subscription_id": item.SubscriptionID,
					"price_id":        item.PriceID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create subscription line item").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": item.SubscriptionID,
				"price_id":        item.PriceID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

// Get retrieves a subscription line item by ID
func (r *subscriptionLineItemRepository) Get(ctx context.Context, id string) (*subscription.SubscriptionLineItem, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "get", map[string]interface{}{
		"line_item_id": id,
		"tenant_id":    types.GetTenantID(ctx),
	})
	defer FinishSpan(span)

	if owner := subscription.ProjectedLineItemOwnerID(id); owner != "" {
		item, _, err := r.lookupProjectedLineItem(ctx, owner, id)
		if err == nil {
			SetSpanSuccess(span)
			return item, nil
		}

		// A subscription moved to Manual keeps the charges its plan changes closed as ordinary rows.
		if !ierr.IsNotFound(err) {
			SetSpanError(span, err)
			return nil, err
		}
	}

	client := r.client.Reader(ctx)
	if client == nil {
		err := ierr.NewError("failed to get database client").
			WithHint("Database client is not available").
			Mark(ierr.ErrDatabase)
		SetSpanError(span, err)
		return nil, err
	}

	r.log.Debug(ctx, "getting subscription line item",
		"line_item_id", id,
		"tenant_id", types.GetTenantID(ctx),
	)

	item, err := client.SubscriptionLineItem.Query().
		Where(
			visibleStoredLineItem(ctx),
			subscriptionlineitem.ID(id),
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Subscription line item with ID %s not found", id).
				WithReportableDetails(map[string]interface{}{
					"line_item_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	lineItemData := subscription.SubscriptionLineItemFromEnt(item)
	SetSpanSuccess(span)
	return lineItemData, nil
}

// GetForUpdate row-locks the line item so a read-decide-write sequence in the caller's
// transaction is serialized against concurrent transactions doing the same.
func (r *subscriptionLineItemRepository) GetForUpdate(ctx context.Context, id string) (*subscription.SubscriptionLineItem, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "get_for_update", map[string]interface{}{
		"line_item_id": id,
		"tenant_id":    types.GetTenantID(ctx),
	})
	defer FinishSpan(span)

	if subscription.ProjectedLineItemOwnerID(id) != "" {
		err := types.SubscriptionPricingLatest.RequireManual(types.ManualLineChanges)
		SetSpanError(span, err)
		return nil, err
	}

	client := r.client.Writer(ctx)
	if client == nil {
		err := ierr.NewError("failed to get database client").
			WithHint("Database client is not available").
			Mark(ierr.ErrDatabase)
		SetSpanError(span, err)
		return nil, err
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	lockQuery := `SELECT id FROM subscription_line_items WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR UPDATE`
	rows, err := client.QueryContext(ctx, lockQuery, id, tenantID, environmentID)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to lock subscription line item").
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrDatabase)
	}
	// Check and close before running another query on the same connection.
	hasRow := rows.Next()
	rowErr := rows.Err()
	rows.Close() // #nosec G104 -- best-effort, error non-fatal
	if rowErr != nil {
		SetSpanError(span, rowErr)
		return nil, ierr.WithError(rowErr).
			WithHint("Failed to lock subscription line item").
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrDatabase)
	}
	if !hasRow {
		return nil, ierr.NewError("subscription line item not found").
			WithHintf("Subscription line item with ID %s not found", id).
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrNotFound)
	}

	// Read on the same connection, so this sees the locked row.
	item, err := client.SubscriptionLineItem.Query().
		Where(
			visibleStoredLineItem(ctx),
			subscriptionlineitem.ID(id),
			subscriptionlineitem.TenantID(tenantID),
			subscriptionlineitem.EnvironmentID(environmentID),
		).
		Only(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHintf("Subscription line item with ID %s not found", id).
				WithReportableDetails(map[string]interface{}{"line_item_id": id}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve subscription line item").
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return subscription.SubscriptionLineItemFromEnt(item), nil
}

// Update updates a subscription line item
func (r *subscriptionLineItemRepository) Update(ctx context.Context, item *subscription.SubscriptionLineItem) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "subscription_line_item", "update", map[string]interface{}{
		"line_item_id": item.ID,
		"tenant_id":    item.TenantID,
	})
	defer FinishSpan(span)

	r.log.Debug(ctx, "updating subscription line item",
		"line_item_id", item.ID,
		"tenant_id", item.TenantID,
	)

	client := r.client.Writer(ctx)
	builder := client.SubscriptionLineItem.UpdateOneID(item.ID).
		SetNillableEntityID(types.ToNillableString(item.EntityID)).
		SetNillablePlanDisplayName(types.ToNillableString(item.PlanDisplayName)).
		SetPriceID(item.PriceID).
		SetNillablePriceType(func() *types.PriceType {
			if item.PriceType == "" {
				return nil
			}
			t := types.PriceType(item.PriceType)
			return &t
		}()).
		SetNillablePriceUnitID(item.PriceUnitID).
		SetNillablePriceUnit(item.PriceUnit).
		SetNillableDisplayName(types.ToNillableString(item.DisplayName)).
		SetQuantity(item.Quantity).
		SetCurrency(item.Currency).
		SetBillingPeriod(item.BillingPeriod).
		SetBillingPeriodCount(max(item.BillingPeriodCount, 1)).
		SetNillableStartDate(types.ToNillableTime(item.StartDate)).
		SetMetadata(item.Metadata).
		// Commitment fields
		SetNillableCommitmentAmount(item.CommitmentAmount).
		SetNillableCommitmentQuantity(item.CommitmentQuantity).
		SetNillableCommitmentType(types.ToNillableString(string(item.CommitmentType))).
		SetNillableCommitmentOverageFactor(item.CommitmentOverageFactor).
		SetCommitmentTrueUpEnabled(item.CommitmentTrueUpEnabled).
		SetCommitmentWindowed(item.CommitmentWindowed).
		SetNillableCommitmentDuration(item.CommitmentDuration).
		SetCommitmentTimeBuckets(item.CommitmentTimeBuckets).
		SetStatus(string(item.Status)).
		SetUpdatedBy(item.UpdatedBy).
		SetUpdatedAt(clock.Now())
	if item.EndDate.IsZero() {
		builder.ClearEndDate()
	} else {
		builder.SetEndDate(item.EndDate)
	}
	if item.SuccessorLineItemID == nil {
		builder.ClearSuccessorLineItemID()
	} else {
		builder.SetSuccessorLineItemID(*item.SuccessorLineItemID)
	}
	_, err := builder.Save(ctx)

	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("Subscription line item not found").
				WithReportableDetails(map[string]interface{}{
					"line_item_id": item.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to update subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": item.ID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

// BulkTerminate terminates all subscription line items for a subscription up to a given date
func (r *subscriptionLineItemRepository) BulkTerminate(ctx context.Context, subscriptionID string, effectiveDate time.Time) (int, error) {
	span := StartRepositorySpan(ctx, "subscription_line_item", "bulk_terminate", map[string]interface{}{
		"subscription_id": subscriptionID,
		"effective_date":  effectiveDate,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	affected, err := client.SubscriptionLineItem.Update().
		SetNillableEndDate(types.ToNillableTime(effectiveDate)).
		SetStatus(string(types.StatusPublished)).
		Where(
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
			subscriptionlineitem.SubscriptionID(subscriptionID),
			subscriptionlineitem.Status(string(types.StatusPublished)),
			subscriptionlineitem.StartDateLTE(effectiveDate),
			subscriptionlineitem.Or(
				subscriptionlineitem.EndDateIsNil(),
				subscriptionlineitem.EndDateGT(effectiveDate),
			),
		).
		Save(ctx)
	if err != nil {
		SetSpanError(span, err)
		if ent.IsNotFound(err) {
			return 0, ierr.NewError("no subscription line items terminated").
				WithHint("No subscription line items were terminated").
				Mark(ierr.ErrNotFound)
		}
		return 0, ierr.WithError(err).
			WithHint("Failed to terminate subscription line items").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return affected, nil
}

func (r *subscriptionLineItemRepository) ArchivePlanCopies(ctx context.Context, subscriptionID string) error {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "archive_plan_copies", map[string]any{
		"subscription_id": subscriptionID,
	})
	defer FinishSpan(span)

	_, err := r.client.Writer(ctx).SubscriptionLineItem.Update().
		Where(
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
			subscriptionlineitem.SubscriptionID(subscriptionID),
			subscriptionlineitem.Status(string(types.StatusPublished)),
			subscriptionlineitem.EntityTypeEQ(types.InvoiceLineItemEntityTypePlan),
			subscriptionlineitem.Not(closedByPlanChange()),
		).
		SetStatus(string(types.StatusArchived)).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to archive stored plan charges").
			WithReportableDetails(map[string]any{"subscription_id": subscriptionID}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

// Delete deletes a subscription line item
func (r *subscriptionLineItemRepository) Delete(ctx context.Context, id string) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "subscription_line_item", "delete", map[string]interface{}{
		"line_item_id": id,
		"tenant_id":    types.GetTenantID(ctx),
	})
	defer FinishSpan(span)

	r.log.Debug(ctx, "deleting subscription line item",
		"line_item_id", id,
		"tenant_id", types.GetTenantID(ctx),
	)

	client := r.client.Writer(ctx)
	_, err := client.SubscriptionLineItem.Delete().
		Where(
			subscriptionlineitem.ID(id),
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
		).
		Exec(ctx)

	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to delete subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

// CreateBulk creates multiple subscription line items in bulk
func (r *subscriptionLineItemRepository) CreateBulk(ctx context.Context, items []*subscription.SubscriptionLineItem) error {
	span := StartRepositorySpan(ctx, "subscription_line_item", "create_bulk", map[string]interface{}{
		"item_count": len(items),
	})
	defer FinishSpan(span)

	if len(items) == 0 {
		SetSpanSuccess(span)
		return nil
	}

	r.log.Debug(ctx, "creating subscription line items in bulk",
		"item_count", len(items),
		"tenant_id", types.GetTenantID(ctx),
	)

	client := r.client.Writer(ctx)

	// Create bulk operation
	bulk := make([]*ent.SubscriptionLineItemCreate, len(items))
	for i, item := range items {
		if item.EnvironmentID == "" {
			item.EnvironmentID = types.GetEnvironmentID(ctx)
		}

		bulk[i] = client.SubscriptionLineItem.Create().
			SetID(item.ID).
			SetSubscriptionID(item.SubscriptionID).
			SetCustomerID(item.CustomerID).
			SetEntityID(item.EntityID).
			SetEntityType(types.InvoiceLineItemEntityType(item.EntityType)).
			SetNillablePlanDisplayName(types.ToNillableString(item.PlanDisplayName)).
			SetPriceID(item.PriceID).
			SetNillablePriceType(func() *types.PriceType {
				if item.PriceType == "" {
					return nil
				}
				t := types.PriceType(item.PriceType)
				return &t
			}()).
			SetNillableMeterID(types.ToNillableString(item.MeterID)).
			SetNillableMeterDisplayName(types.ToNillableString(item.MeterDisplayName)).
			SetNillablePriceUnitID(item.PriceUnitID).
			SetNillablePriceUnit(item.PriceUnit).
			SetNillableDisplayName(types.ToNillableString(item.DisplayName)).
			SetQuantity(item.Quantity).
			SetCurrency(item.Currency).
			SetBillingPeriod(item.BillingPeriod).
			SetBillingPeriodCount(max(item.BillingPeriodCount, 1)).
			SetInvoiceCadence(item.InvoiceCadence).
			SetNillableStartDate(types.ToNillableTime(item.StartDate)).
			SetNillableEndDate(types.ToNillableTime(item.EndDate)).
			SetNillableSubscriptionPhaseID(item.SubscriptionPhaseID).
			SetNillableAddonAssociationID(item.AddonAssociationID).
			SetNillablePredecessorLineItemID(item.PredecessorLineItemID).
			SetNillableSuccessorLineItemID(item.SuccessorLineItemID).
			SetMetadata(item.Metadata).
			SetNillableCommitmentAmount(item.CommitmentAmount).
			SetNillableCommitmentQuantity(item.CommitmentQuantity).
			SetNillableCommitmentType(types.ToNillableString(string(item.CommitmentType))).
			SetNillableCommitmentOverageFactor(item.CommitmentOverageFactor).
			SetCommitmentTrueUpEnabled(item.CommitmentTrueUpEnabled).
			SetCommitmentWindowed(item.CommitmentWindowed).
			SetNillableCommitmentDuration(item.CommitmentDuration).
			SetCommitmentTimeBuckets(item.CommitmentTimeBuckets).
			SetTenantID(item.TenantID).
			SetEnvironmentID(item.EnvironmentID).
			SetStatus(string(item.Status)).
			SetCreatedBy(item.CreatedBy).
			SetUpdatedBy(item.UpdatedBy).
			SetCreatedAt(item.CreatedAt).
			SetUpdatedAt(item.UpdatedAt)
	}

	// Execute bulk create in batches to avoid PostgreSQL's 65535 parameter limit.
	for i := 0; i < len(bulk); i += subscriptionLineItemBatchSize {
		end := i + subscriptionLineItemBatchSize
		if end > len(bulk) {
			end = len(bulk)
		}
		_, err := client.SubscriptionLineItem.CreateBulk(bulk[i:end]...).Save(ctx)
		if err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).
				WithHint("Failed to create subscription line items in bulk").
				WithReportableDetails(map[string]interface{}{
					"count":       len(items),
					"batch_start": i,
					"batch_end":   end,
				}).
				Mark(ierr.ErrDatabase)
		}
	}

	SetSpanSuccess(span)
	return nil
}

// ListBySubscription reads current and scheduled charges from the subscription's pricing source.
func (r *subscriptionLineItemRepository) ListBySubscription(ctx context.Context, sub *subscription.Subscription) ([]*subscription.SubscriptionLineItem, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "list_by_subscription", map[string]interface{}{
		"subscription_id": sub.ID,
		"tenant_id":       types.GetTenantID(ctx),
	})
	defer FinishSpan(span)

	if sub.PricingMode == types.SubscriptionPricingLatest {
		owners := []*subscription.Subscription{sub}
		if err := loadLineItemsFromPlanPrices(ctx, r.client.Reader(ctx), owners, &sub.CurrentPeriodStart); err != nil {
			SetSpanError(span, err)
			return nil, err
		}

		SetSpanSuccess(span)
		return sub.LineItemsSincePeriodStart(owners[0].LineItems), nil
	}

	r.log.Debug(ctx, "listing subscription line items by subscription",
		"subscription_id", sub.ID,
		"tenant_id", types.GetTenantID(ctx),
	)

	client := r.client.Reader(ctx)

	query := client.SubscriptionLineItem.Query().
		Where(
			subscriptionlineitem.SubscriptionID(sub.ID),
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
		)

	query = r.queryOpts.applyActiveLineItemFilter(query, &sub.CurrentPeriodStart)

	items, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list subscription line items").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
			}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return subscription.GetLineItemFromEntList(items), nil
}

func (r *subscriptionLineItemRepository) ListLineage(ctx context.Context, id string) ([]*subscription.SubscriptionLineItem, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "list_lineage", map[string]interface{}{
		"line_item_id": id,
		"tenant_id":    types.GetTenantID(ctx),
	})
	defer FinishSpan(span)

	if owner := subscription.ProjectedLineItemOwnerID(id); owner != "" {
		item, lines, err := r.lookupProjectedLineItem(ctx, owner, id)
		if err == nil {
			SetSpanSuccess(span)
			return linkedVersions(item, lines), nil
		}
		if !ierr.IsNotFound(err) {
			SetSpanError(span, err)
			return nil, err
		}
	}

	client := r.client.Reader(ctx)
	rows, err := client.QueryContext(ctx, lineItemLineageQuery,
		id,
		types.GetTenantID(ctx),
		types.GetEnvironmentID(ctx),
		types.SubscriptionLineItemMetadataKeyPredecessorID,
		types.SubscriptionLineItemMetadataKeySuccessorID,
		lineItemLineageMaxDepth,
	)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to read subscription line item lineage").
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var lineageID string
		if err := rows.Scan(&lineageID); err != nil {
			SetSpanError(span, err)
			return nil, ierr.WithError(err).
				WithHint("Failed to scan subscription line item lineage").
				Mark(ierr.ErrDatabase)
		}
		ids = append(ids, lineageID)
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to read subscription line item lineage").
			Mark(ierr.ErrDatabase)
	}

	if len(ids) == 0 {
		err := ierr.NewErrorf("subscription line item %s not found", id).
			WithHintf("Subscription line item with ID %s not found", id).
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrNotFound)
		SetSpanError(span, err)
		return nil, err
	}

	items, err := client.SubscriptionLineItem.Query().
		Where(
			visibleStoredLineItem(ctx),
			subscriptionlineitem.IDIn(ids...),
			subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
			subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
			subscriptionlineitem.Or(
				subscriptionlineitem.StatusNEQ(string(types.StatusDeleted)),
				subscriptionlineitem.ID(id),
			),
		).
		Order(ent.Asc(subscriptionlineitem.FieldStartDate), ent.Asc(subscriptionlineitem.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list subscription line item lineage").
			WithReportableDetails(map[string]interface{}{"line_item_id": id}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return subscription.GetLineItemFromEntList(items), nil
}

// linkedVersions returns the lines item reaches through its predecessor and successor links, itself
// included, in the order given. A return to an earlier plan bills the same prices again without a link.
func linkedVersions(item *subscription.SubscriptionLineItem, lines []*subscription.SubscriptionLineItem) []*subscription.SubscriptionLineItem {
	linesByID := lo.KeyBy(lines, func(line *subscription.SubscriptionLineItem) string { return line.ID })
	linked := map[string]bool{item.ID: true}
	for previous := linesByID[lo.FromPtr(item.PredecessorLineItemID)]; previous != nil && !linked[previous.ID]; previous = linesByID[lo.FromPtr(previous.PredecessorLineItemID)] {
		linked[previous.ID] = true
	}
	for next := linesByID[lo.FromPtr(item.SuccessorLineItemID)]; next != nil && !linked[next.ID]; next = linesByID[lo.FromPtr(next.SuccessorLineItemID)] {
		linked[next.ID] = true
	}

	return lo.Filter(lines, func(line *subscription.SubscriptionLineItem, _ int) bool { return linked[line.ID] })
}

func (r *subscriptionLineItemRepository) List(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "list", map[string]any{
		"tenant_id":          types.GetTenantID(ctx),
		"subscription_count": len(filter.SubscriptionIDs),
		"price_count":        len(filter.PriceIDs),
	})
	defer FinishSpan(span)

	search, err := r.lineQuery(ctx, filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	items, err := search.page(ctx, filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	SetSpanSuccess(span)
	return items, nil
}

// ListWithCount resolves the plan schedule once for the page and its exact total.
func (r *subscriptionLineItemRepository) ListWithCount(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, int, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "list_with_count", map[string]any{
		"tenant_id":          types.GetTenantID(ctx),
		"subscription_count": len(filter.SubscriptionIDs),
		"price_count":        len(filter.PriceIDs),
	})
	defer FinishSpan(span)

	search, err := r.lineQuery(ctx, filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, err
	}

	total, err := search.count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, err
	}

	if total == 0 {
		SetSpanSuccess(span)
		return nil, 0, nil
	}

	items, err := search.page(ctx, filter)
	if err != nil {
		SetSpanError(span, err)
		return nil, 0, err
	}
	SetSpanSuccess(span)
	return items, total, nil
}

func (r *subscriptionLineItemRepository) Count(ctx context.Context, filter *types.SubscriptionLineItemFilter) (int, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "count", map[string]any{
		"tenant_id":          types.GetTenantID(ctx),
		"subscription_count": len(filter.SubscriptionIDs),
	})
	defer FinishSpan(span)

	search, err := r.lineQuery(ctx, filter)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	total, err := search.count(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	SetSpanSuccess(span)
	return total, nil
}

// A search either has the complete filtered schedule in memory or a PostgreSQL
// query that applies the same filters and ordering to stored and projected lines.
type lineItemSearch struct {
	query     SubscriptionLineItemQuery
	projected []*subscription.SubscriptionLineItem
}

func (r *subscriptionLineItemRepository) lineQuery(ctx context.Context, filter *types.SubscriptionLineItemFilter) (*lineItemSearch, error) {
	owners, err := r.listLatestSubscriptionsWithLineItems(ctx, filter)
	if err != nil {
		return nil, err
	}

	var lines []*subscription.SubscriptionLineItem
	for _, owner := range owners {
		for _, item := range owner.LineItems {
			if item.MatchesProjectionFilter(filter) {
				lines = append(lines, item)
			}
		}
	}

	allLatest := len(owners) > 0 && len(owners) == len(filter.SubscriptionIDs)
	sortField := filter.GetSort()
	simpleSort := sortField == "" || sortField == "created_at" || sortField == "id"
	if allLatest && simpleSort && len(filter.Filters) == 0 && len(filter.Sort) == 0 {
		return &lineItemSearch{projected: lines}, nil
	}

	query := r.client.Reader(ctx).SubscriptionLineItem.Query()
	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)
	query = ApplySorting(query, filter, r.queryOpts)
	query, err = r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		return nil, err
	}

	query = r.queryOpts.ApplySortFilter(query, subscriptionlineitem.FieldID, filter.GetOrder())
	query, err = withProjectedLineItems(ctx, query, lines)
	if err != nil {
		return nil, err
	}

	return &lineItemSearch{query: query}, nil
}

func (s *lineItemSearch) count(ctx context.Context) (int, error) {
	if s.query == nil {
		return len(s.projected), nil
	}

	total, err := s.query.Clone().Count(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to count subscription line items").Mark(ierr.ErrDatabase)
	}

	return total, nil
}

func (s *lineItemSearch) page(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, error) {
	if s.query == nil {
		return subscription.PaginateLineItems(s.projected, filter), nil
	}

	rows, err := ApplyPagination(s.query, filter, SubscriptionLineItemQueryOptions{}).All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to list subscription line items").Mark(ierr.ErrDatabase)
	}

	return subscription.GetLineItemFromEntList(rows), nil
}

// GetDistinctCustomerIDsWithCommitmentTrueUp returns distinct customer IDs from published
// subscription line items with commitment true-up enabled.
func (r *subscriptionLineItemRepository) SubscriptionIDsWithWindowedCommitment(ctx context.Context) ([]string, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	span := StartRepositorySpan(ctx, "subscription_line_item", "subscription_ids_windowed_commitment", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": envID,
	})
	defer FinishSpan(span)

	ids, err := r.client.Reader(ctx).SubscriptionLineItem.Query().
		Where(
			subscriptionlineitem.TenantID(tenantID),
			subscriptionlineitem.EnvironmentID(envID),
			subscriptionlineitem.Status(string(types.StatusPublished)),
			subscriptionlineitem.CommitmentWindowed(true),
		).
		GroupBy(subscriptionlineitem.FieldSubscriptionID).
		Strings(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list subscriptions with windowed commitments").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return ids, nil
}

func (r *subscriptionLineItemRepository) GetDistinctCustomerIDsWithCommitmentTrueUp(ctx context.Context) ([]string, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	span := StartRepositorySpan(ctx, "subscription_line_item", "get_distinct_customer_ids_commitment_true_up", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": envID,
	})
	defer FinishSpan(span)

	// True-up can be enabled either at the line-item level (commitment_true_up_enabled)
	// or on any individual commitment time bucket (the true_up_enabled flag inside the
	// commitment_time_buckets jsonb array). Both must surface the customer so their
	// committed minimum is billed even with no usage in the window.
	//
	// jsonb_typeof guard: ent marshals a nil TimeOfDayBuckets slice as the JSON literal
	// 'null' (a JSONB scalar, not SQL NULL), so COALESCE alone won't shield
	// jsonb_array_elements from "cannot extract elements from a scalar".
	const query = `
		SELECT DISTINCT customer_id
		FROM subscription_line_items
		WHERE tenant_id = $1
			AND environment_id = $2
			AND status = $3
			AND (
				commitment_true_up_enabled = true
				OR (
					jsonb_typeof(commitment_time_buckets) = 'array'
					AND EXISTS (
						SELECT 1
						FROM jsonb_array_elements(commitment_time_buckets) AS bucket
						WHERE (bucket->>'true_up_enabled')::boolean = true
					)
				)
			)
	`

	rows, err := r.client.Reader(ctx).QueryContext(ctx, query, tenantID, envID, string(types.StatusPublished))
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to get distinct customer ids with commitment true-up").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var customerIDs []string
	for rows.Next() {
		var customerID string
		if err := rows.Scan(&customerID); err != nil {
			SetSpanError(span, err)
			return nil, ierr.WithError(err).
				WithHint("Failed to scan customer id").
				Mark(ierr.ErrDatabase)
		}
		customerIDs = append(customerIDs, customerID)
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to iterate customer ids").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return customerIDs, nil
}

// SubscriptionLineItemQuery type alias for better readability
type SubscriptionLineItemQuery = *ent.SubscriptionLineItemQuery

// SubscriptionLineItemQueryOptions implements BaseQueryOptions for subscription line item queries
type SubscriptionLineItemQueryOptions struct{}

func (o SubscriptionLineItemQueryOptions) ApplyTenantFilter(ctx context.Context, query SubscriptionLineItemQuery) SubscriptionLineItemQuery {
	return query.Where(subscriptionlineitem.TenantID(types.GetTenantID(ctx)))
}

func (o SubscriptionLineItemQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query SubscriptionLineItemQuery) SubscriptionLineItemQuery {
	return query.Where(subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)))
}

func (o SubscriptionLineItemQueryOptions) ApplyStatusFilter(query SubscriptionLineItemQuery, status string) SubscriptionLineItemQuery {
	if status == "" {
		return query.Where(subscriptionlineitem.Status(string(types.StatusPublished)))
	}
	return query.Where(subscriptionlineitem.Status(status))
}

func (o SubscriptionLineItemQueryOptions) ApplySortFilter(query SubscriptionLineItemQuery, field string, order string) SubscriptionLineItemQuery {
	if field != "" {
		if order == "desc" {
			query = query.Order(ent.Desc(o.GetFieldName(field)))
		} else {
			query = query.Order(ent.Asc(o.GetFieldName(field)))
		}
	}
	return query
}

func (o SubscriptionLineItemQueryOptions) ApplyPaginationFilter(query SubscriptionLineItemQuery, limit int, offset int) SubscriptionLineItemQuery {
	return query.Limit(limit).Offset(offset)
}

// GetFieldName returns the ent field name for subscription_line_item; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o SubscriptionLineItemQueryOptions) GetFieldName(field string) string {
	if subscriptionlineitem.ValidColumn(field) {
		return field
	}
	return ""
}

func (o SubscriptionLineItemQueryOptions) GetFieldResolver(field string) (string, error) {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field '%s' in subscription line item query", field).
			WithHintf("Unknown field '%s' in subscription line item query", field).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

// applyEntityQueryOptions applies subscription line item-specific filters to the query
func (o *SubscriptionLineItemQueryOptions) applyEntityQueryOptions(_ context.Context, f *types.SubscriptionLineItemFilter, query SubscriptionLineItemQuery) (SubscriptionLineItemQuery, error) {
	// Apply subscription line item IDs filter if specified
	if len(f.SubscriptionLineItemIDs) > 0 {
		query = query.Where(subscriptionlineitem.IDIn(f.SubscriptionLineItemIDs...))
	}

	// Apply subscription IDs filter if specified
	if len(f.SubscriptionIDs) > 0 {
		query = query.Where(subscriptionlineitem.SubscriptionIDIn(f.SubscriptionIDs...))
	}

	// Apply customer IDs filter if specified
	if len(f.CustomerIDs) > 0 {
		query = query.Where(subscriptionlineitem.CustomerIDIn(f.CustomerIDs...))
	}

	// Apply entity IDs filter if specified
	if len(f.EntityIDs) > 0 {
		query = query.Where(subscriptionlineitem.EntityIDIn(f.EntityIDs...))
	}

	if f.IDAfter != "" {
		query = query.Where(subscriptionlineitem.IDGT(f.IDAfter))
	}
	if f.EntityType != nil {
		query = query.Where(subscriptionlineitem.EntityType(types.InvoiceLineItemEntityType(*f.EntityType)))
	}

	// Apply addon association IDs filter if specified
	if len(f.AddonAssociationIDs) > 0 {
		query = query.Where(subscriptionlineitem.AddonAssociationIDIn(f.AddonAssociationIDs...))
	}

	// Apply price IDs filter if specified
	if len(f.PriceIDs) > 0 {
		query = query.Where(subscriptionlineitem.PriceIDIn(f.PriceIDs...))
	}
	if len(f.MeterIDs) > 0 {
		query = query.Where(subscriptionlineitem.MeterIDIn(f.MeterIDs...))
	}
	if len(f.Currencies) > 0 {
		query = query.Where(subscriptionlineitem.CurrencyIn(f.Currencies...))
	}
	if len(f.BillingPeriods) > 0 {
		periods := make([]types.BillingPeriod, len(f.BillingPeriods))
		for i, p := range f.BillingPeriods {
			periods[i] = types.BillingPeriod(p)
		}
		query = query.Where(subscriptionlineitem.BillingPeriodIn(periods...))
	}

	if len(f.PriceTypes) > 0 && f.IncludeCommitted {
		query = query.Where(subscriptionlineitem.Or(
			subscriptionlineitem.PriceTypeIn(f.PriceTypes...),
			subscriptionlineitem.PriceTypeIsNil(),
			subscriptionlineitem.PriceTypeEQ(""),
			subscriptionlineitem.CommitmentAmountNotNil(),
			subscriptionlineitem.CommitmentQuantityNotNil(),
			func(s *sql.Selector) {
				// Most rows hold the JSON literal null rather than SQL NULL, so NotNil alone would keep them.
				s.Where(sqljson.ValueIsNotNull(subscriptionlineitem.FieldCommitmentTimeBuckets))
			},
		))
	} else if len(f.PriceTypes) > 0 {
		query = query.Where(subscriptionlineitem.PriceTypeIn(f.PriceTypes...))
	}

	if f.ActiveFilter {
		query = o.applyActiveLineItemFilter(query, f.CurrentPeriodStart)
	}

	if len(f.Filters) > 0 {
		var err error
		query, err = dsl.ApplyFilters[SubscriptionLineItemQuery, predicate.SubscriptionLineItem](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.SubscriptionLineItem { return predicate.SubscriptionLineItem(p) },
		)
		if err != nil {
			return nil, err
		}
	}

	if len(f.Sort) > 0 {
		var err error
		query, err = dsl.ApplySorts[SubscriptionLineItemQuery, subscriptionlineitem.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) subscriptionlineitem.OrderOption { return subscriptionlineitem.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}
