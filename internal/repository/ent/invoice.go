package ent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"entgo.io/ent/dialect/sql"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/couponapplication"
	"github.com/flexprice/flexprice/ent/invoice"
	"github.com/flexprice/flexprice/ent/invoicelineitem"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/schema"
	"github.com/flexprice/flexprice/internal/activity"
	domainInvoice "github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/dsl"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

type invoiceRepository struct {
	client    postgres.IClient
	logger    *logger.Logger
	queryOpts InvoiceQueryOptions
}

func NewInvoiceRepository(client postgres.IClient, logger *logger.Logger) domainInvoice.Repository {
	return &invoiceRepository{
		client:    client,
		logger:    logger,
		queryOpts: InvoiceQueryOptions{},
	}
}

// Create creates a new invoice (non-transactional)
func (r *invoiceRepository) Create(ctx context.Context, inv *domainInvoice.Invoice) error {
	client := r.client.Writer(ctx)

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "create", map[string]interface{}{
		"invoice_id":  inv.ID,
		"customer_id": inv.CustomerID,
		"tenant_id":   inv.TenantID,
	})
	defer FinishSpan(span)

	// Set environment ID from context if not already set
	if inv.EnvironmentID == "" {
		inv.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	builder := client.Invoice.Create().
		SetID(inv.ID).
		SetTenantID(inv.TenantID).
		SetCustomerID(inv.CustomerID).
		SetNillableSubscriptionID(inv.SubscriptionID).
		SetNillableSubscriptionCustomerID(inv.SubscriptionCustomerID).
		SetInvoiceType(inv.InvoiceType).
		SetInvoiceStatus(inv.InvoiceStatus).
		SetPaymentStatus(inv.PaymentStatus).
		SetCurrency(inv.Currency).
		SetAmountDue(inv.AmountDue).
		SetAmountPaid(inv.AmountPaid).
		SetAmountRemaining(inv.AmountRemaining).
		SetSourceType(inv.SourceType).
		SetIdempotencyKey(lo.FromPtr(inv.IdempotencyKey)).
		SetInvoiceNumber(lo.FromPtr(inv.InvoiceNumber)).
		SetBillingSequence(lo.FromPtr(inv.BillingSequence)).
		SetDescription(inv.Description).
		SetNillableDueDate(inv.DueDate).
		SetNillablePaidAt(inv.PaidAt).
		SetNillableVoidedAt(inv.VoidedAt).
		SetNillableFinalizedAt(inv.FinalizedAt).
		SetNillableLastComputedAt(inv.LastComputedAt).
		SetBillingPeriod(types.BillingPeriod(lo.FromPtr(inv.BillingPeriod))).
		SetNillableInvoicePdfURL(inv.InvoicePDFURL).
		SetBillingReason(inv.BillingReason).
		SetMetadata(inv.Metadata).
		SetVersion(inv.Version).
		SetStatus(string(inv.Status)).
		SetCreatedAt(inv.CreatedAt).
		SetTotal(inv.Total).
		SetSubtotal(inv.Subtotal).
		SetUpdatedAt(inv.UpdatedAt).
		SetCreatedBy(inv.CreatedBy).
		SetTotalTax(inv.TotalTax).
		SetNillableTaxExemptionReasonCode(inv.TaxExemptionReasonCode).
		SetUpdatedBy(inv.UpdatedBy).
		SetNillablePeriodStart(inv.PeriodStart).
		SetNillablePeriodEnd(inv.PeriodEnd).
		SetEnvironmentID(inv.EnvironmentID).
		SetAdjustmentAmount(inv.AdjustmentAmount).
		SetRefundedAmount(inv.RefundedAmount).
		SetTotalPrepaidCreditsApplied(inv.TotalPrepaidCreditsApplied).
		SetNillableIssueDate(inv.IssueDate).
		SetCustomCurrency(inv.CustomCurrency).
		SetNillableBillingEntityID(inv.BillingEntityID)

	// Keep fx_conversion SQL NULL ("never converted"); never write a jsonb null.
	if inv.FxConversion != nil {
		builder = builder.SetFxConversion(inv.FxConversion)
	}

	invoice, err := builder.Save(ctx)

	if err != nil {
		SetSpanError(span, err)

		r.logger.Error(ctx, "failed to create invoice", "error", err)
		if ent.IsConstraintError(err) {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) {
				if pqErr.Constraint == schema.Idx_tenant_environment_invoice_number_unique {
					return ierr.WithError(err).
						WithHint("Invoice with same invoice number already exists").
						WithReportableDetails(map[string]any{
							"invoice_id":     inv.ID,
							"invoice_number": inv.InvoiceNumber,
						}).
						Mark(ierr.ErrAlreadyExists)
				}
				if pqErr.Constraint == schema.Idx_tenant_environment_idempotency_key_unique {
					return ierr.WithError(err).
						WithHint("Invoice with same idempotency key already exists").
						WithReportableDetails(map[string]any{
							"invoice_id":      inv.ID,
							"idempotency_key": inv.IdempotencyKey,
						}).
						Mark(ierr.ErrAlreadyExists)
				}
			}

			return ierr.WithError(err).
				WithHint("invoice creation failed").
				WithReportableDetails(map[string]any{
					"invoice_id": inv.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).WithHint("invoice creation failed").Mark(ierr.ErrDatabase)
	}

	*inv = *domainInvoice.FromEnt(invoice)
	return nil
}

// CreateWithLineItems creates an invoice with its line items in a single transaction
func (r *invoiceRepository) CreateWithLineItems(ctx context.Context, inv *domainInvoice.Invoice) error {
	r.logger.Debug(ctx, "creating invoice with line items",
		"id", inv.ID,
		"line_items_count", len(inv.LineItems))

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "create_with_line_items", map[string]interface{}{
		"invoice_id":       inv.ID,
		"customer_id":      inv.CustomerID,
		"line_items_count": len(inv.LineItems),
	})
	defer FinishSpan(span)

	// Set environment ID from context if not already set
	if inv.EnvironmentID == "" {
		inv.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	return r.client.WithTx(ctx, func(ctx context.Context) error {
		// 1. Create invoice
		invBuilder := r.client.Writer(ctx).Invoice.Create().
			SetID(inv.ID).
			SetTenantID(inv.TenantID).
			SetCustomerID(inv.CustomerID).
			SetNillableSubscriptionID(inv.SubscriptionID).
			SetNillableSubscriptionCustomerID(inv.SubscriptionCustomerID).
			SetInvoiceType(inv.InvoiceType).
			SetInvoiceStatus(inv.InvoiceStatus).
			SetPaymentStatus(inv.PaymentStatus).
			SetCurrency(inv.Currency).
			SetAmountDue(inv.AmountDue).
			SetAmountPaid(inv.AmountPaid).
			SetTotalTax(inv.TotalTax).
			SetNillableTaxExemptionReasonCode(inv.TaxExemptionReasonCode).
			SetAmountRemaining(inv.AmountRemaining).
			SetSourceType(inv.SourceType).
			SetIdempotencyKey(lo.FromPtr(inv.IdempotencyKey)).
			SetInvoiceNumber(lo.FromPtr(inv.InvoiceNumber)).
			SetBillingSequence(lo.FromPtr(inv.BillingSequence)).
			SetDescription(inv.Description).
			SetNillableDueDate(inv.DueDate).
			SetNillablePaidAt(inv.PaidAt).
			SetNillableVoidedAt(inv.VoidedAt).
			SetNillableFinalizedAt(inv.FinalizedAt).
			SetNillableLastComputedAt(inv.LastComputedAt).
			SetNillableInvoicePdfURL(inv.InvoicePDFURL).
			SetBillingPeriod(types.BillingPeriod(lo.FromPtr(inv.BillingPeriod))).
			SetBillingReason(inv.BillingReason).
			SetMetadata(inv.Metadata).
			SetVersion(inv.Version).
			SetStatus(string(inv.Status)).
			SetCreatedAt(inv.CreatedAt).
			SetUpdatedAt(inv.UpdatedAt).
			SetCreatedBy(inv.CreatedBy).
			SetTotal(inv.Total).
			SetSubtotal(inv.Subtotal).
			SetUpdatedBy(inv.UpdatedBy).
			SetAdjustmentAmount(inv.AdjustmentAmount).
			SetRefundedAmount(inv.RefundedAmount).
			SetNillablePeriodStart(inv.PeriodStart).
			SetNillablePeriodEnd(inv.PeriodEnd).
			SetEnvironmentID(inv.EnvironmentID).
			SetTotalPrepaidCreditsApplied(inv.TotalPrepaidCreditsApplied).
			SetNillableIssueDate(inv.IssueDate).
			SetCustomCurrency(inv.CustomCurrency).
			SetNillableBillingEntityID(inv.BillingEntityID)

		// fx_conversion stays SQL NULL until conversion.
		if inv.FxConversion != nil {
			invBuilder = invBuilder.SetFxConversion(inv.FxConversion)
		}

		invoice, err := invBuilder.Save(ctx)
		if err != nil {
			if ent.IsConstraintError(err) {
				var pqErr *pq.Error
				if errors.As(err, &pqErr) {
					r.logger.Debug(ctx, "constraint violation", "constraint", pqErr.Constraint)
					if pqErr.Constraint == schema.Idx_tenant_environment_invoice_number_unique {
						return ierr.WithError(err).
							WithHint("Invoice with same invoice number already exists").
							WithReportableDetails(map[string]any{
								"invoice_id":     inv.ID,
								"invoice_number": inv.InvoiceNumber,
							}).
							Mark(ierr.ErrAlreadyExists)
					}
					if pqErr.Constraint == schema.Idx_tenant_environment_idempotency_key_unique {
						return ierr.WithError(err).
							WithHint("Invoice with same idempotency key already exists").
							WithReportableDetails(map[string]any{
								"invoice_id":      inv.ID,
								"idempotency_key": inv.IdempotencyKey,
							}).
							Mark(ierr.ErrAlreadyExists)
					}
				}
				return ierr.WithError(err).
					WithHint("Invoice with same invoice number or idempotency key already exists").
					WithReportableDetails(map[string]any{
						"invoice_id": inv.ID,
					}).
					Mark(ierr.ErrAlreadyExists)
			}
			r.logger.Error(ctx, "failed to create invoice", "error", err)
			return ierr.WithError(err).WithHint("invoice creation failed").Mark(ierr.ErrDatabase)
		}

		// 2. Create line items in bulk if present
		if len(inv.LineItems) > 0 {
			builders := make([]*ent.InvoiceLineItemCreate, len(inv.LineItems))
			for i, item := range inv.LineItems {
				builders[i] = r.client.Writer(ctx).InvoiceLineItem.Create().
					SetID(item.ID).
					SetTenantID(item.TenantID).
					SetInvoiceID(invoice.ID).
					SetCustomerID(item.CustomerID).
					SetNillableSubscriptionID(item.SubscriptionID).
					SetNillableEntityID(item.EntityID).
					SetNillableEntityType(convertStringPtrToInvoiceLineItemEntityTypePtr(item.EntityType)).
					SetNillablePlanDisplayName(item.PlanDisplayName).
					SetNillablePriceType(convertStringPtrToPriceTypePtr(item.PriceType)).
					SetNillablePriceID(item.PriceID).
					SetNillableMeterID(item.MeterID).
					SetNillableMeterDisplayName(item.MeterDisplayName).
					SetNillablePriceUnitID(item.PriceUnitID).
					SetNillablePriceUnit(item.PriceUnit).
					SetNillablePriceUnitAmount(item.PriceUnitAmount).
					SetNillableDisplayName(item.DisplayName).
					SetAmount(item.Amount).
					SetQuantity(item.Quantity).
					SetNillableAdjustedEntitlementQuantity(item.AdjustedEntitlementQuantity).
					SetNillableSubscriptionLineItemID(item.SubscriptionLineItemID).
					SetNillableCommitmentID(item.CommitmentID).
					SetNillableBillingInstalmentID(item.BillingInstalmentID).
					SetNillableProductID(item.ProductID).
					SetNillableParentLineItemID(item.ParentLineItemID).
					SetCurrency(item.Currency).
					SetNillablePeriodStart(item.PeriodStart).
					SetNillablePeriodEnd(item.PeriodEnd).
					SetMetadata(item.Metadata).
					SetEnvironmentID(item.EnvironmentID).
					SetCommitmentInfo(item.CommitmentInfo).
					SetCustomCurrency(item.CustomCurrency).
					SetPrepaidCreditsApplied(item.PrepaidCreditsApplied).
					SetLineItemDiscount(item.LineItemDiscount).
					SetInvoiceLevelDiscount(item.InvoiceLevelDiscount).
					SetStatus(string(item.Status)).
					SetCreatedBy(item.CreatedBy).
					SetUpdatedBy(item.UpdatedBy).
					SetCreatedAt(item.CreatedAt).
					SetUpdatedAt(item.UpdatedAt)
				if item.FxConversion != nil {
					builders[i].SetFxConversion(item.FxConversion)
				}
			}

			// Insert in batches to stay within PostgreSQL's 65535 parameter limit.
			for i := 0; i < len(builders); i += invoiceLineItemBatchSize {
				end := i + invoiceLineItemBatchSize
				if end > len(builders) {
					end = len(builders)
				}
				if err := r.client.Writer(ctx).InvoiceLineItem.CreateBulk(builders[i:end]...).Exec(ctx); err != nil {
					r.logger.Error(ctx, "failed to create line items", "error", err)
					return ierr.WithError(err).WithHint("line item creation failed").Mark(ierr.ErrDatabase)
				}
			}
		}

		invoiceWithLineItems, err := r.Get(ctx, invoice.ID)
		if err != nil {
			r.logger.Error(ctx, "failed to get invoice with line items", "error", err)
			return err
		}
		*inv = *invoiceWithLineItems
		return nil
	})
}

// AddLineItems adds line items to an existing invoice
func (r *invoiceRepository) AddLineItems(ctx context.Context, invoiceID string, items []*domainInvoice.InvoiceLineItem) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "add_line_items", map[string]interface{}{
		"invoice_id":  invoiceID,
		"items_count": len(items),
	})
	defer FinishSpan(span)

	r.logger.Debug(ctx, "adding line items", "invoice_id", invoiceID, "count", len(items))

	return r.client.WithTx(ctx, func(ctx context.Context) error {
		// Verify invoice exists within the caller's tenant + environment. Without
		// this predicate the existence gate would accept a foreign-tenant invoice
		// ID, allowing a cross-tenant line-item write (SHN-9b / A01 invariant).
		exists, err := r.client.Writer(ctx).Invoice.Query().
			Where(
				invoice.ID(invoiceID),
				invoice.TenantID(types.GetTenantID(ctx)),
				invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
			).Exist(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("invoice existence check failed").Mark(ierr.ErrDatabase)
		}
		if !exists {
			return ierr.WithError(err).WithHintf("invoice %s not found", invoiceID).Mark(ierr.ErrNotFound)
		}

		builders := make([]*ent.InvoiceLineItemCreate, len(items))
		for i, item := range items {
			builders[i] = r.client.Writer(ctx).InvoiceLineItem.Create().
				SetID(item.ID).
				SetTenantID(item.TenantID).
				SetEnvironmentID(item.EnvironmentID).
				SetInvoiceID(invoiceID).
				SetCustomerID(item.CustomerID).
				SetNillableSubscriptionID(item.SubscriptionID).
				SetNillableEntityID(item.EntityID).
				SetNillableEntityType(convertStringPtrToInvoiceLineItemEntityTypePtr(item.EntityType)).
				SetNillablePlanDisplayName(item.PlanDisplayName).
				SetNillablePriceType(convertStringPtrToPriceTypePtr(item.PriceType)).
				SetNillablePriceID(item.PriceID).
				SetNillableMeterID(item.MeterID).
				SetNillableMeterDisplayName(item.MeterDisplayName).
				SetNillablePriceUnitID(item.PriceUnitID).
				SetNillablePriceUnit(item.PriceUnit).
				SetNillableDisplayName(item.DisplayName).
				SetAmount(item.Amount).
				SetQuantity(item.Quantity).
				SetCurrency(item.Currency).
				SetNillableAdjustedEntitlementQuantity(item.AdjustedEntitlementQuantity).
				SetNillableSubscriptionLineItemID(item.SubscriptionLineItemID).
				SetNillableCommitmentID(item.CommitmentID).
				SetNillableBillingInstalmentID(item.BillingInstalmentID).
				SetNillableProductID(item.ProductID).
				SetNillableParentLineItemID(item.ParentLineItemID).
				SetNillablePeriodStart(item.PeriodStart).
				SetNillablePeriodEnd(item.PeriodEnd).
				SetMetadata(item.Metadata).
				SetCommitmentInfo(item.CommitmentInfo).
				SetCustomCurrency(item.CustomCurrency).
				SetPrepaidCreditsApplied(item.PrepaidCreditsApplied).
				SetLineItemDiscount(item.LineItemDiscount).
				SetInvoiceLevelDiscount(item.InvoiceLevelDiscount).
				SetStatus(string(item.Status)).
				SetCreatedBy(item.CreatedBy).
				SetUpdatedBy(item.UpdatedBy).
				SetCreatedAt(item.CreatedAt).
				SetUpdatedAt(item.UpdatedAt)
			if item.FxConversion != nil {
				builders[i].SetFxConversion(item.FxConversion)
			}
		}

		// Insert in batches to stay within PostgreSQL's 65535 parameter limit.
		for i := 0; i < len(builders); i += invoiceLineItemBatchSize {
			end := i + invoiceLineItemBatchSize
			if end > len(builders) {
				end = len(builders)
			}
			if err := r.client.Writer(ctx).InvoiceLineItem.CreateBulk(builders[i:end]...).Exec(ctx); err != nil {
				r.logger.Error(ctx, "failed to add line items", "error", err)
				return ierr.WithError(err).WithHint("line item addition failed").Mark(ierr.ErrDatabase)
			}
		}

		return nil
	})
}

// RemoveLineItems removes line items from an invoice
func (r *invoiceRepository) RemoveLineItems(ctx context.Context, invoiceID string, itemIDs []string) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "remove_line_items", map[string]interface{}{
		"invoice_id":  invoiceID,
		"items_count": len(itemIDs),
	})
	defer FinishSpan(span)

	r.logger.Debug(ctx, "removing line items", "invoice_id", invoiceID, "count", len(itemIDs))

	return r.client.WithTx(ctx, func(ctx context.Context) error {
		// Verify invoice exists within the caller's tenant + environment. Without
		// this predicate the existence gate would accept a foreign-tenant invoice
		// ID, allowing a cross-tenant line-item write (SHN-9b / A01 invariant).
		exists, err := r.client.Writer(ctx).Invoice.Query().
			Where(
				invoice.ID(invoiceID),
				invoice.TenantID(types.GetTenantID(ctx)),
				invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
			).Exist(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("invoice existence check failed").Mark(ierr.ErrDatabase)
		}
		if !exists {
			return ierr.WithError(err).WithHintf("invoice %s not found", invoiceID).Mark(ierr.ErrNotFound)
		}

		_, err = r.client.Writer(ctx).InvoiceLineItem.Update().
			Where(
				invoicelineitem.TenantID(types.GetTenantID(ctx)),
				invoicelineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
				invoicelineitem.InvoiceID(invoiceID),
				invoicelineitem.IDIn(itemIDs...),
			).
			SetStatus(string(types.StatusDeleted)).
			SetUpdatedBy(types.GetUserID(ctx)).
			SetUpdatedAt(clock.Now()).
			Save(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("line item removal failed").Mark(ierr.ErrDatabase)
		}
		return nil
	})
}

func (r *invoiceRepository) Get(ctx context.Context, id string) (*domainInvoice.Invoice, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "get", map[string]interface{}{
		"invoice_id": id,
	})
	defer FinishSpan(span)

	invoiceData, err := r.GetWithoutLineItems(ctx, id)
	if err != nil {
		return nil, err
	}

	// TODO: This is done to ensure backwards compatibility with the old repository.
	// We should remove this once we migrate all callers to use the new repository.
	invLineitemRepo := NewInvoiceLineItemRepository(r.client, r.logger)
	items, err := invLineitemRepo.ListByInvoiceID(ctx, id)
	if err != nil {
		r.logger.Error(ctx, "failed to get invoice line items", "error", err)
		return nil, ierr.WithError(err).WithHint("failed to get invoice line items").Mark(ierr.ErrDatabase)
	}
	invoiceData.LineItems = items
	return invoiceData, nil
}

func (r *invoiceRepository) GetWithoutLineItems(ctx context.Context, id string) (*domainInvoice.Invoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "get_without_line_items", map[string]interface{}{
		"invoice_id": id,
	})
	defer FinishSpan(span)

	r.logger.Debug(ctx, "getting invoice", "id", id)

	invoice, err := r.client.Writer(ctx).Invoice.Query().
		Where(invoice.ID(id),
			invoice.TenantID(types.GetTenantID(ctx)),
			invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ierr.
				WithError(err).
				WithHintf("invoice %s not found", id).
				WithReportableDetails(map[string]any{
					"id": id,
				}).Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("getting invoice failed").Mark(ierr.ErrDatabase)
	}

	return domainInvoice.FromEnt(invoice), nil
}

// GetForUpdate retrieves an invoice with a row-level lock (SELECT FOR UPDATE).
// Must be called within a transaction so the lock is held until commit/rollback.
func (r *invoiceRepository) GetForUpdate(ctx context.Context, id string) (*domainInvoice.Invoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "get_for_update", map[string]interface{}{
		"invoice_id": id,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	// Acquire row-level lock so concurrent workers cannot update the same invoice
	lockQuery := `SELECT id FROM invoices WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR UPDATE`
	rows, err := client.QueryContext(ctx, lockQuery, id, tenantID, environmentID)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("invoice lock failed").Mark(ierr.ErrDatabase)
	}
	// Must check and close rows BEFORE running another query on the same connection
	hasRow := rows.Next()
	rowErr := rows.Err()
	rows.Close() // #nosec G104 -- best-effort close, error non-fatal
	if rowErr != nil {
		return nil, ierr.WithError(rowErr).WithHint("invoice lock failed").Mark(ierr.ErrDatabase)
	}
	if !hasRow {
		return nil, ierr.NewError("invoice not found").
			WithHint("invoice not found: " + id).
			WithReportableDetails(map[string]any{"id": id}).
			Mark(ierr.ErrNotFound)
	}

	// Load invoice (same connection holds the lock)
	inv, err := client.Invoice.Query().
		Where(
			invoice.ID(id),
			invoice.TenantID(tenantID),
			invoice.EnvironmentID(environmentID),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ierr.
				WithError(err).
				WithHintf("invoice %s not found", id).
				WithReportableDetails(map[string]any{"id": id}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("getting invoice failed").Mark(ierr.ErrDatabase)
	}

	result := domainInvoice.FromEnt(inv)

	// Fetch line items separately (consistent with Get pattern)
	invLineitemRepo := NewInvoiceLineItemRepository(r.client, r.logger)
	items, err := invLineitemRepo.ListByInvoiceID(ctx, id)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("failed to get invoice line items").Mark(ierr.ErrDatabase)
	}
	result.LineItems = items

	return result, nil
}

func (r *invoiceRepository) LockForUpdate(ctx context.Context, ids []string) error {
	span := StartRepositorySpan(ctx, "invoice", "lock_for_update", map[string]interface{}{
		"count": len(ids),
	})
	defer FinishSpan(span)

	_, err := r.client.Writer(ctx).ExecContext(ctx,
		`SELECT id FROM invoices WHERE id = ANY($1) AND tenant_id = $2 AND environment_id = $3 ORDER BY id FOR UPDATE`,
		pq.Array(ids), types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("invoice lock failed").Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

func (r *invoiceRepository) Update(ctx context.Context, inv *domainInvoice.Invoice) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "update", map[string]interface{}{
		"invoice_id": inv.ID,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)

	// Use predicate-based update for optimistic locking
	query := client.Invoice.Update().
		Where(
			invoice.ID(inv.ID),
			invoice.TenantID(types.GetTenantID(ctx)),
			invoice.Status(string(types.StatusPublished)),
			invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
			// invoice.Version(inv.Version), // Version check for optimistic locking
		)

	// Set all fields
	query.
		SetInvoiceStatus(inv.InvoiceStatus).
		SetPaymentStatus(inv.PaymentStatus).
		SetCurrency(inv.Currency).
		SetAmountDue(inv.AmountDue).
		SetAmountPaid(inv.AmountPaid).
		SetAmountRemaining(inv.AmountRemaining).
		SetSubtotal(inv.Subtotal).
		SetTotalTax(inv.TotalTax).
		SetTotal(inv.Total).
		SetDescription(inv.Description).
		SetNillableDueDate(inv.DueDate).
		SetNillableIssueDate(inv.IssueDate).
		SetNillablePaidAt(inv.PaidAt).
		SetNillableVoidedAt(inv.VoidedAt).
		SetNillableFinalizedAt(inv.FinalizedAt).
		SetNillableLastComputedAt(inv.LastComputedAt).
		SetNillableInvoicePdfURL(inv.InvoicePDFURL).
		SetBillingReason(string(inv.BillingReason)).
		SetMetadata(inv.Metadata).
		SetAdjustmentAmount(inv.AdjustmentAmount).
		SetRefundedAmount(inv.RefundedAmount).
		SetTotalPrepaidCreditsApplied(inv.TotalPrepaidCreditsApplied).
		SetNillableRecalculatedInvoiceID(inv.RecalculatedInvoiceID).
		SetNillableInvoiceNumber(inv.InvoiceNumber).
		SetNillableBillingSequence(inv.BillingSequence).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		SetTotal(inv.Total).
		SetSubtotal(inv.Subtotal).
		SetTotalDiscount(inv.TotalDiscount).
		AddVersion(1) // Increment version atomically

	// Never cleared: the denomination is written once at creation and is what every amount on
	// the row was derived from. An update from a struct that did not load it would
	// otherwise wipe it and leave the stored amounts unexplainable.
	if inv.CustomCurrency != nil {
		query.SetCustomCurrency(inv.CustomCurrency)
	}

	// Frozen at finalize and never cleared afterwards; an update from a struct that did not
	// load it must not wipe the conversion record.
	if inv.FxConversion != nil {
		query.SetFxConversion(inv.FxConversion)
	}

	// Frozen at finalize like fx_conversion; never cleared by an update.
	if inv.BillingEntity != nil {
		query.SetBillingEntity(inv.BillingEntity)
	}
	if inv.BillingEntityID != nil {
		query.SetBillingEntityID(*inv.BillingEntityID)
	}

	if inv.TaxExemptionReasonCode != nil {
		query.SetTaxExemptionReasonCode(*inv.TaxExemptionReasonCode)
	} else {
		query.ClearTaxExemptionReasonCode()
	}

	// Monotonic: only ever set the lock, never clear it here - a caller
	// passing the Go zero-value false must not silently unlock the invoice.
	if inv.IsManuallyEdited {
		query.SetIsManuallyEdited(true)
	}

	// Execute update
	rows, err := query.SaveReturning(ctx)
	if err != nil {
		return ierr.WithError(err).WithHint("invoice update failed").Mark(ierr.ErrDatabase)
	}
	if len(rows) == 0 {
		// No rows were updated - either record doesn't exist or version mismatch
		exists, err := client.Invoice.Query().
			Where(
				invoice.ID(inv.ID),
				invoice.TenantID(types.GetTenantID(ctx)),
			).
			Exist(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("invoice existence check failed").Mark(ierr.ErrDatabase)
		}
		if !exists {
			return ierr.NewError("invoice not found").WithHint("invoice not found").Mark(ierr.ErrNotFound)
		}
		// Record exists but version mismatch
		return ierr.NewError("invoice version mismatch").
			WithHintf("invoice version mismatch for id: %s", inv.ID).
			WithReportableDetails(map[string]any{
				"id":               inv.ID,
				"current_version":  inv.Version,
				"expected_version": inv.Version + 1,
			}).Mark(ierr.ErrVersionConflict)
	}
	return nil
}

func (r *invoiceRepository) UpdateDraftInvoicePeriod(ctx context.Context, id string, periodEnd, issueDate time.Time, billingReason string, idempotencyKey string) error {
	span := StartRepositorySpan(ctx, "invoice", "update_draft_invoice_period", map[string]interface{}{
		"invoice_id": id,
	})
	defer FinishSpan(span)

	rows, err := r.client.Writer(ctx).Invoice.Update().
		Where(
			invoice.ID(id),
			invoice.TenantID(types.GetTenantID(ctx)),
			invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
			invoice.Status(string(types.StatusPublished)),
			invoice.InvoiceStatusIn(types.InvoiceStatusDraft, types.InvoiceStatusSkipped),
		).
		SetPeriodEnd(periodEnd).
		SetIssueDate(issueDate).
		SetBillingReason(billingReason).
		SetIdempotencyKey(idempotencyKey).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(types.GetUserID(ctx)).
		AddVersion(1).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("failed to move draft invoice period").Mark(ierr.ErrDatabase)
	}
	if len(rows) == 0 {
		return ierr.NewError("draft invoice not found").
			WithHint("Only a draft invoice can have its period moved").
			WithReportableDetails(map[string]any{"invoice_id": id}).
			Mark(ierr.ErrNotFound)
	}
	SetSpanSuccess(span)
	return nil
}

func (r *invoiceRepository) Delete(ctx context.Context, id string) error {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "delete", map[string]interface{}{
		"invoice_id": id,
	})
	defer FinishSpan(span)

	r.logger.Info(ctx, "deleting invoice", "id", id)

	return r.client.WithTx(ctx, func(ctx context.Context) error {
		// Delete line items first
		_, err := r.client.Writer(ctx).InvoiceLineItem.Update().
			Where(
				invoicelineitem.InvoiceID(id),
				invoicelineitem.TenantID(types.GetTenantID(ctx)),
				invoicelineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
			).
			SetStatus(string(types.StatusDeleted)).
			SetUpdatedBy(types.GetUserID(ctx)).
			SetUpdatedAt(clock.Now()).
			Save(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("line item deletion failed").Mark(ierr.ErrDatabase)
		}

		// Then delete invoice
		ctx = activity.WithAction(ctx, id, activity.InvoiceDeleted)
		_, err = r.client.Writer(ctx).Invoice.Update().
			Where(
				invoice.ID(id),
				invoice.TenantID(types.GetTenantID(ctx)),
				invoice.Status(string(types.StatusPublished)),
			).
			SetStatus(string(types.StatusDeleted)).
			SetUpdatedBy(types.GetUserID(ctx)).
			SetUpdatedAt(clock.Now()).
			SaveReturning(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("invoice deletion failed").Mark(ierr.ErrDatabase)
		}

		return nil
	})
}

// List returns a paginated list of invoices based on the filter
func (r *invoiceRepository) List(ctx context.Context, filter *types.InvoiceFilter) ([]*domainInvoice.Invoice, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "list", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	query := client.Invoice.Query().
		WithCouponApplications(func(q *ent.CouponApplicationQuery) {
			q.Where(
				couponapplication.TenantID(types.GetTenantID(ctx)),
				couponapplication.EnvironmentID(types.GetEnvironmentID(ctx)),
				couponapplication.Status(string(types.StatusPublished)),
			)
		})

	if !filter.SkipLineItems {
		query = query.WithLineItems(func(q *ent.InvoiceLineItemQuery) {
			q.Where(
				invoicelineitem.TenantID(types.GetTenantID(ctx)),
				invoicelineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
				invoicelineitem.Status(string(types.StatusPublished)),
			)
		})
	}

	// Apply common query options.
	// Important: if callers use the DSL-style `filter.Sort`, we must not apply the legacy
	// QueryFilter sort first (it would become the primary ORDER BY and "override" the user sort).
	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)

	if filter == nil || len(filter.Sort) == 0 {
		query = ApplySorting(query, filter, r.queryOpts)
	}
	query = ApplyPagination(query, filter, r.queryOpts)

	// Apply entity-specific filters
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to apply query options").
			Mark(ierr.ErrDatabase)
	}

	invoices, err := query.All(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("invoice listing failed").WithReportableDetails(
			map[string]any{
				"cause": err.Error(),
			},
		).Mark(ierr.ErrDatabase)
	}

	// Convert to domain model
	result := make([]*domainInvoice.Invoice, len(invoices))
	for i, inv := range invoices {
		result[i] = domainInvoice.FromEnt(inv)
	}

	return result, nil
}

// newlyOverdue matches finalized, unpaid invoices that fell due in [dueAfter, now) and are not yet marked overdue;
// it reads idx_invoices_overdue_pending.
func newlyOverdue(dueAfter, now time.Time) predicate.Invoice {
	return invoice.And(
		invoice.Status(string(types.StatusPublished)),
		invoice.InvoiceStatus(types.InvoiceStatusFinalized),
		invoice.OverdueAtIsNil(),
		invoice.DueDateGTE(dueAfter),
		invoice.DueDateLT(now),
		invoice.PaymentStatusNotIn(types.PaymentStatusSucceeded, types.PaymentStatusOverpaid),
		invoice.AmountRemainingGT(decimal.Zero),
	)
}

func (r *invoiceRepository) ListEnvironmentsWithNewlyOverdueInvoices(ctx context.Context, dueAfter, now time.Time) ([]types.TenantEnvironment, error) {
	span := StartRepositorySpan(ctx, "invoice", "list_environments_with_newly_overdue", nil)
	defer FinishSpan(span)

	var envs []types.TenantEnvironment
	err := r.client.Reader(ctx).Invoice.Query().
		Where(newlyOverdue(dueAfter, now)).
		GroupBy(invoice.FieldTenantID, invoice.FieldEnvironmentID).
		Scan(ctx, &envs)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to list environments with overdue invoices").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return envs, nil
}

func (r *invoiceRepository) MarkOverdue(ctx context.Context, dueAfter, now time.Time, limit int) ([]*domainInvoice.Invoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "mark_overdue", map[string]interface{}{
		"limit": limit,
	})
	defer FinishSpan(span)

	client := r.client.Writer(ctx)
	scope := invoice.And(
		invoice.TenantID(types.GetTenantID(ctx)),
		invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
		newlyOverdue(dueAfter, now),
	)

	ids, err := client.Invoice.Query().
		Where(scope).
		Order(ent.Asc(invoice.FieldDueDate), ent.Asc(invoice.FieldID)).
		Limit(limit).
		IDs(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to find overdue invoices").
			Mark(ierr.ErrDatabase)
	}
	if len(ids) == 0 {
		SetSpanSuccess(span)
		return nil, nil
	}

	// The predicate is re-checked by the update, so a concurrent run gets each invoice back at most once.
	rows, err := client.Invoice.Update().
		Where(invoice.IDIn(ids...), scope).
		SetOverdueAt(now).
		SetUpdatedAt(now).
		SaveReturning(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to mark invoices overdue").
			Mark(ierr.ErrDatabase)
	}

	result := make([]*domainInvoice.Invoice, 0, len(rows))
	for _, row := range rows {
		result = append(result, domainInvoice.FromEnt(row))
	}

	SetSpanSuccess(span)
	return result, nil
}

// ListFinalizationCandidates returns computed drafts across all tenants with id > afterID.
// It pre-filters only; IsInvoiceFinalizationDue stays authoritative.
func (r *invoiceRepository) ListFinalizationCandidates(ctx context.Context, afterID string, limit int) ([]*domainInvoice.Invoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "list_finalization_candidates", map[string]interface{}{
		"after_id": afterID,
		"limit":    limit,
	})
	defer FinishSpan(span)

	invoices, err := r.client.Reader(ctx).Invoice.Query().
		Where(
			invoice.Status(string(types.StatusPublished)),
			invoice.InvoiceStatus(types.InvoiceStatusDraft),
			invoice.LastComputedAtNotNil(),
			invoice.IDGT(afterID),
			func(s *sql.Selector) {
				// Mirrors the cheap checks in IsInvoiceFinalizationDue.
				s.Where(sql.ExprP(fmt.Sprintf(
					"COALESCE(%[1]s, '') <> '%[2]s' AND NOT COALESCE(%[1]s = '%[3]s' AND %[4]s < %[5]s, false)",
					s.C(invoice.FieldBillingReason),
					types.InvoiceBillingReasonSubscriptionCreate,
					types.InvoiceBillingReasonSubscriptionCycle,
					s.C(invoice.FieldLastComputedAt),
					s.C(invoice.FieldPeriodEnd),
				)))
			},
		).
		Order(ent.Asc(invoice.FieldID)).
		Limit(limit).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("invoice listing failed").Mark(ierr.ErrDatabase)
	}

	result := make([]*domainInvoice.Invoice, len(invoices))
	for i, inv := range invoices {
		result[i] = domainInvoice.FromEnt(inv)
	}

	return result, nil
}

// Count returns the total number of invoices based on the filter
func (r *invoiceRepository) Count(ctx context.Context, filter *types.InvoiceFilter) (int, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "count", map[string]interface{}{
		"filter": filter,
	})
	defer FinishSpan(span)

	client := r.client.Reader(ctx)
	query := client.Invoice.Query()

	query = ApplyBaseFilters(ctx, query, filter, r.queryOpts)
	query, err := r.queryOpts.applyEntityQueryOptions(ctx, filter, query)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to apply query options").
			Mark(ierr.ErrDatabase)
	}

	count, err := query.Count(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("invoice counting failed").Mark(ierr.ErrDatabase)
	}
	return count, nil
}

func (r *invoiceRepository) AssignDefaultBillingEntities(ctx context.Context, limit int) (int, error) {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	span := StartRepositorySpan(ctx, "invoice", "assign_default_billing_entities", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": environmentID,
		"limit":          limit,
	})
	defer FinishSpan(span)

	var batchLimit any
	if limit > 0 {
		batchLimit = limit
	}

	query := `
		WITH batch AS (
			SELECT i.id, be.id AS billing_entity_id
			FROM invoices i
			JOIN billing_entities be
				ON be.tenant_id = i.tenant_id
				AND be.environment_id = i.environment_id
				AND be.is_default
				AND be.status = 'published'
			WHERE i.tenant_id = $1 AND i.environment_id = $2 AND i.billing_entity_id IS NULL
			LIMIT $3
		)
		UPDATE invoices i
		SET billing_entity_id = batch.billing_entity_id
		FROM batch
		WHERE i.id = batch.id AND i.billing_entity_id IS NULL`

	result, err := r.client.Writer(ctx).ExecContext(ctx, query, tenantID, environmentID, batchLimit)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to assign invoices to their default billing entity").
			Mark(ierr.ErrDatabase)
	}
	count, err := result.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to read assigned invoices").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return int(count), nil
}

func (r *invoiceRepository) GetByIdempotencyKey(ctx context.Context, key string) (*domainInvoice.Invoice, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "get_by_idempotency_key", map[string]interface{}{
		"idempotency_key": key,
	})
	defer FinishSpan(span)

	// Non-ID lookups are not cached (cache is keyed only by ID); go straight to DB.
	inv, err := r.client.Writer(ctx).Invoice.Query().
		Where(
			invoice.IdempotencyKeyEQ(key),
			invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
			invoice.TenantID(types.GetTenantID(ctx)),
			invoice.StatusEQ(string(types.StatusPublished)),
			invoice.InvoiceStatusNEQ(types.InvoiceStatusVoided),
		).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).WithHint("invoice not found").Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("failed to get invoice by idempotency key").Mark(ierr.ErrDatabase)
	}

	return domainInvoice.FromEnt(inv), nil
}

func (r *invoiceRepository) ExistsForPeriod(ctx context.Context, subscriptionID string, periodStart, periodEnd time.Time, billingReason string) (bool, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "exists_for_period", map[string]interface{}{
		"subscription_id": subscriptionID,
		"period_start":    periodStart,
		"period_end":      periodEnd,
		"billing_reason":  billingReason,
	})
	defer FinishSpan(span)

	predicates := []predicate.Invoice{
		invoice.TenantID(types.GetTenantID(ctx)),
		invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
		invoice.SubscriptionIDEQ(subscriptionID),
		invoice.PeriodStartEQ(periodStart),
		invoice.PeriodEndEQ(periodEnd),
		invoice.StatusEQ(string(types.StatusPublished)),
		invoice.InvoiceStatusNEQ(types.InvoiceStatusVoided),
	}
	if billingReason != "" {
		predicates = append(predicates, invoice.BillingReasonEQ(billingReason))
	}

	exists, err := r.client.Writer(ctx).Invoice.Query().
		Where(invoice.And(predicates...)).
		Exist(ctx)
	if err != nil {
		return false, ierr.WithError(err).WithHint("invoice existence check failed").WithReportableDetails(map[string]any{
			"subscription_id": subscriptionID,
			"period_start":    periodStart.String(),
			"period_end":      periodEnd.String(),
		}).Mark(ierr.ErrDatabase)
	}

	return exists, nil
}

func (r *invoiceRepository) GetForPeriod(ctx context.Context, subscriptionID string, periodStart, periodEnd time.Time, billingReason string) (*domainInvoice.Invoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "get_for_period", map[string]interface{}{
		"subscription_id": subscriptionID,
		"period_start":    periodStart,
		"period_end":      periodEnd,
		"billing_reason":  billingReason,
	})
	defer FinishSpan(span)

	predicates := []predicate.Invoice{
		invoice.TenantID(types.GetTenantID(ctx)),
		invoice.EnvironmentID(types.GetEnvironmentID(ctx)),
		invoice.SubscriptionIDEQ(subscriptionID),
		invoice.PeriodStartEQ(periodStart),
		invoice.PeriodEndEQ(periodEnd),
		invoice.StatusEQ(string(types.StatusPublished)),
		invoice.InvoiceStatusNEQ(types.InvoiceStatusVoided),
	}
	if billingReason != "" {
		predicates = append(predicates, invoice.BillingReasonEQ(billingReason))
	}

	inv, err := r.client.Reader(ctx).Invoice.Query().
		Where(invoice.And(predicates...)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ierr.WithError(err).WithHint("invoice not found for period").Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).WithHint("get for period failed").WithReportableDetails(map[string]any{
			"subscription_id": subscriptionID,
			"period_start":    periodStart.String(),
			"period_end":      periodEnd.String(),
		}).Mark(ierr.ErrDatabase)
	}

	return domainInvoice.FromEnt(inv), nil
}

func (r *invoiceRepository) getYearMonth(format types.InvoiceNumberFormat, timezone string) string {

	loc, err := time.LoadLocation(timezone)
	if err != nil {
		// If timezone parsing fails, fall back to UTC
		loc = time.UTC
	}

	// Get current time in the specified timezone
	now := clock.Now().In(loc)

	switch format {
	case types.InvoiceNumberFormatYYYYMM:
		return now.Format("200601")
	case types.InvoiceNumberFormatYYYY:
		return now.Format("2006")
	case types.InvoiceNumberFormatYYMMDD:
		return now.Format("060102")
	case types.InvoiceNumberFormatYYYYMMDD:
		return now.Format("20060102")
	case types.InvoiceNumberFormatYY:
		return now.Format("06")
	default:
		// Default to YYYYMM if format is not recognized
		return now.Format("200601")
	}
}

func (r *invoiceRepository) GetNextInvoiceNumber(ctx context.Context, invoiceConfig *types.InvoiceConfig, prefix string) (string, error) {

	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "get_next_invoice_number", map[string]interface{}{})
	defer FinishSpan(span)

	yearMonth := r.getYearMonth(invoiceConfig.InvoiceNumberFormat, types.ResolveTimezone(invoiceConfig.InvoiceNumberTimezone))
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	// One counter per prefix and period. The statements name no unique index, so a later
	// index change cannot break them mid-rollout.
	incrementQuery := `
		UPDATE invoice_sequences
		SET last_value = last_value + 1,
			updated_at = CURRENT_TIMESTAMP
		WHERE tenant_id = $1 AND environment_id = $2 AND prefix = $4 AND year_month = $3
		RETURNING last_value`
	insertQuery := `
		INSERT INTO invoice_sequences (tenant_id, environment_id, year_month, prefix, last_value, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT DO NOTHING
		RETURNING last_value`

	lastValue, found, err := r.queryInvoiceSequence(ctx, incrementQuery, tenantID, environmentID, yearMonth, prefix)
	if err == nil && !found {
		lastValue, found, err = r.queryInvoiceSequence(ctx, insertQuery, tenantID, environmentID, yearMonth, prefix, invoiceConfig.InvoiceNumberStartSequence)
	}
	if err == nil && !found {
		// Another finalization created the row first; it is committed and visible now.
		lastValue, found, err = r.queryInvoiceSequence(ctx, incrementQuery, tenantID, environmentID, yearMonth, prefix)
	}
	if err != nil {
		return "", err
	}
	if !found {
		return "", ierr.NewError("no sequence value returned").Mark(ierr.ErrInternal)
	}

	r.logger.Info(ctx, "generated invoice number",
		"tenant_id", tenantID,
		"prefix", prefix,
		"year_month", yearMonth,
		"sequence", lastValue)

	// Format the sequence number with the specified suffix length
	sequenceFormat := fmt.Sprintf("%%0%dd", invoiceConfig.InvoiceNumberSuffixLength)
	paddedSequence := fmt.Sprintf(sequenceFormat, lastValue)

	return fmt.Sprintf("%s%s%s%s%s", prefix, invoiceConfig.InvoiceNumberSeparator, yearMonth, invoiceConfig.InvoiceNumberSeparator, paddedSequence), nil
}

// queryInvoiceSequence runs a statement returning last_value; found is false when it returned no row.
func (r *invoiceRepository) queryInvoiceSequence(ctx context.Context, query string, args ...any) (int64, bool, error) {
	rows, err := r.client.Writer(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return 0, false, ierr.WithError(err).WithHint("invoice number generation failed").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, false, ierr.WithError(err).WithHint("failed to fetch sequence value").Mark(ierr.ErrDatabase)
		}
		return 0, false, nil
	}

	var lastValue int64
	if err := rows.Scan(&lastValue); err != nil {
		return 0, false, ierr.WithError(err).WithHint("invoice number generation failed").Mark(ierr.ErrDatabase)
	}
	return lastValue, true, nil
}

func (r *invoiceRepository) GetNextBillingSequence(ctx context.Context, subscriptionID string) (int, error) {
	// Start a span for this repository operation
	span := StartRepositorySpan(ctx, "invoice", "get_next_billing_sequence", map[string]interface{}{
		"subscription_id": subscriptionID,
	})
	defer FinishSpan(span)

	tenantID := types.GetTenantID(ctx)
	// Use raw SQL for atomic increment since ent doesn't support RETURNING with OnConflict
	query := `
		INSERT INTO billing_sequences (tenant_id, subscription_id, last_sequence, created_at, updated_at)
		VALUES ($1, $2, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT (tenant_id, subscription_id) DO UPDATE
		SET last_sequence = billing_sequences.last_sequence + 1,
			updated_at = CURRENT_TIMESTAMP
		RETURNING last_sequence`

	var lastSequence int
	rows, err := r.client.Writer(ctx).QueryContext(ctx, query, tenantID, subscriptionID)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("billing sequence generation failed").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, ierr.WithError(err).WithHint("failed to fetch billing sequence value").Mark(ierr.ErrDatabase)
		}
		return 0, ierr.NewError("no billing sequence value returned").Mark(ierr.ErrInternal)
	}

	if err := rows.Scan(&lastSequence); err != nil {
		return 0, ierr.WithError(err).WithHint("billing sequence generation failed").Mark(ierr.ErrDatabase)
	}

	r.logger.Debug(ctx, "generated billing sequence",
		"tenant_id", tenantID,
		"subscription_id", subscriptionID,
		"sequence", lastSequence)

	return lastSequence, nil
}

// InvoiceQuery type alias for better readability
type InvoiceQuery = *ent.InvoiceQuery

// InvoiceQueryOptions implements BaseQueryOptions for invoice queries
type InvoiceQueryOptions struct{}

func (o InvoiceQueryOptions) ApplyTenantFilter(ctx context.Context, query InvoiceQuery) InvoiceQuery {
	return query.Where(invoice.TenantID(types.GetTenantID(ctx)))
}

func (o InvoiceQueryOptions) ApplyEnvironmentFilter(ctx context.Context, query InvoiceQuery) InvoiceQuery {
	environmentID := types.GetEnvironmentID(ctx)
	if environmentID != "" {
		return query.Where(invoice.EnvironmentID(environmentID))
	}
	return query
}

func (o InvoiceQueryOptions) ApplyStatusFilter(query InvoiceQuery, status string) InvoiceQuery {
	if status == "" {
		return query.Where(invoice.StatusEQ(string(types.StatusPublished)))
	}
	return query.Where(invoice.Status(status))
}

func (o InvoiceQueryOptions) ApplySortFilter(query InvoiceQuery, field string, order string) InvoiceQuery {
	orderFunc := ent.Desc
	if order == "asc" {
		orderFunc = ent.Asc
	}
	return query.Order(orderFunc(o.GetFieldName(field)))
}

func (o InvoiceQueryOptions) ApplyPaginationFilter(query InvoiceQuery, limit int, offset int) InvoiceQuery {
	query = query.Limit(limit)
	if offset > 0 {
		query = query.Offset(offset)
	}
	return query
}

// GetFieldName returns the ent field name for invoice; delegates to ent's ValidColumn so new schema fields are supported automatically.
func (o InvoiceQueryOptions) GetFieldName(field string) string {
	if invoice.ValidColumn(field) {
		return field
	}
	return ""
}

func (o InvoiceQueryOptions) GetFieldResolver(field string) (string, error) {
	fieldName := o.GetFieldName(field)
	if fieldName == "" {
		return "", ierr.NewErrorf("unknown field name '%s' in invoice query", field).
			Mark(ierr.ErrValidation)
	}
	return fieldName, nil
}

func (o InvoiceQueryOptions) applyEntityQueryOptions(ctx context.Context, f *types.InvoiceFilter, query InvoiceQuery) (InvoiceQuery, error) {
	var err error
	if f == nil {
		return query, nil
	}

	if f.BillingEntityID != "" {
		query = query.Where(invoice.BillingEntityID(f.BillingEntityID))
	}

	// Apply entity-specific filters
	if f.CustomerID != "" {
		query = query.Where(invoice.CustomerID(f.CustomerID))
	}
	if f.SubscriptionID != "" {
		query = query.Where(invoice.SubscriptionID(f.SubscriptionID))
	}

	if len(f.SubscriptionCustomerIDs) > 0 {
		query = query.Where(invoice.SubscriptionCustomerIDIn(f.SubscriptionCustomerIDs...))
	}

	if f.InvoiceType != "" {
		query = query.Where(invoice.InvoiceType(f.InvoiceType))
	}
	if f.Currency != "" {
		query = query.Where(invoice.Currency(f.Currency))
	}
	if len(f.InvoiceIDs) > 0 {
		query = query.Where(invoice.IDIn(f.InvoiceIDs...))
	}
	if len(f.InvoiceStatus) > 0 {
		query = query.Where(invoice.InvoiceStatusIn(f.InvoiceStatus...))
	} else {
		// By default, exclude SKIPPED invoices from listings — they are zero-dollar
		// drafts with no financial data. Callers that need them can filter explicitly.
		query = query.Where(invoice.InvoiceStatusNEQ(types.InvoiceStatusSkipped))
	}
	if len(f.PaymentStatus) > 0 {
		query = query.Where(invoice.PaymentStatusIn(f.PaymentStatus...))
	}
	if f.BillingReason != "" {
		query = query.Where(invoice.BillingReasonEQ(string(f.BillingReason)))
	}
	if f.AmountDueGt != nil {
		query = query.Where(invoice.AmountDueGT(*f.AmountDueGt))
	}
	if f.AmountRemainingGt != nil {
		query = query.Where(invoice.AmountRemainingGT(*f.AmountRemainingGt))
	}

	// Apply time range filters
	if f.TimeRangeFilter != nil {
		if f.TimeRangeFilter.StartTime != nil {
			query = query.Where(invoice.PeriodStartGTE(*f.TimeRangeFilter.StartTime))
		}
		if f.TimeRangeFilter.EndTime != nil {
			query = query.Where(invoice.PeriodEndLTE(*f.TimeRangeFilter.EndTime))
		}
	}

	// Apply invoice period filters (period_start / period_end GTE/LTE)
	if f.PeriodStartGTE != nil {
		query = query.Where(invoice.PeriodStartGTE(*f.PeriodStartGTE))
	}
	if f.PeriodStartLTE != nil {
		query = query.Where(invoice.PeriodStartLTE(*f.PeriodStartLTE))
	}
	if f.PeriodEndGTE != nil {
		query = query.Where(invoice.PeriodEndGTE(*f.PeriodEndGTE))
	}
	if f.PeriodEndLTE != nil {
		query = query.Where(invoice.PeriodEndLTE(*f.PeriodEndLTE))
	}
	if f.PeriodStartLT != nil {
		query = query.Where(invoice.PeriodStartLT(*f.PeriodStartLT))
	}
	if f.PeriodEndGT != nil {
		query = query.Where(invoice.PeriodEndGT(*f.PeriodEndGT))
	}
	if f.FinalizedAtGTE != nil {
		query = query.Where(invoice.FinalizedAtGTE(*f.FinalizedAtGTE))
	}
	if f.VoidedAtGTE != nil {
		query = query.Where(invoice.VoidedAtGTE(*f.VoidedAtGTE))
	}
	if f.UpdatedAtGTE != nil {
		query = query.Where(invoice.UpdatedAtGTE(*f.UpdatedAtGTE))
	}

	if f.Filters != nil {
		query, err = dsl.ApplyFilters[InvoiceQuery, predicate.Invoice](
			query,
			f.Filters,
			o.GetFieldResolver,
			func(p dsl.Predicate) predicate.Invoice { return predicate.Invoice(p) },
		)
		if err != nil {
			return nil, err
		}
	}

	// Apply sorts using the generic function
	if f.Sort != nil {
		query, err = dsl.ApplySorts[InvoiceQuery, invoice.OrderOption](
			query,
			f.Sort,
			o.GetFieldResolver,
			func(o dsl.OrderFunc) invoice.OrderOption { return invoice.OrderOption(o) },
		)
		if err != nil {
			return nil, err
		}
	}

	return query, nil
}

// GetInvoicesForExport retrieves invoices for export purposes with pagination
func (r *invoiceRepository) GetInvoicesForExport(ctx context.Context, tenantID, envID string, startTime, endTime time.Time, limit, offset int, customerIDs []string) ([]*domainInvoice.Invoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "get_invoices_for_export", map[string]interface{}{
		"tenant_id":  tenantID,
		"env_id":     envID,
		"start_time": startTime,
		"end_time":   endTime,
		"limit":      limit,
		"offset":     offset,
	})
	defer FinishSpan(span)

	r.logger.Debug(ctx, "fetching invoices for export",
		"tenant_id", tenantID,
		"env_id", envID,
		"start_time", startTime,
		"end_time", endTime,
		"limit", limit,
		"offset", offset)

	query := r.client.Reader(ctx).Invoice.Query().
		Where(
			invoice.TenantID(tenantID),
			invoice.EnvironmentID(envID),
			invoice.StatusEQ(string(types.StatusPublished)),
			invoice.CreatedAtGTE(startTime),
			invoice.CreatedAtLTE(endTime),
		)
	if customerIDs != nil {
		query = query.Where(invoice.CustomerIDIn(customerIDs...))
	}
	invoices, err := query.
		Order(ent.Asc(invoice.FieldCreatedAt)).
		Limit(limit).
		Offset(offset).
		All(ctx)

	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).
			WithHint("Failed to fetch invoices for export").
			WithReportableDetails(map[string]interface{}{
				"tenant_id": tenantID,
				"env_id":    envID,
			}).
			Mark(ierr.ErrDatabase)
	}

	result := make([]*domainInvoice.Invoice, len(invoices))
	for i, inv := range invoices {
		result[i] = domainInvoice.FromEnt(inv)
	}

	return result, nil
}

// ListPendingInvoicesByProvider returns finalized+unpaid invoices already synced to
// an active connection of the given provider.
func (r *invoiceRepository) ListPendingInvoicesByProvider(ctx context.Context, provider types.SecretProvider) ([]domainInvoice.PendingProviderInvoice, error) {
	span := StartRepositorySpan(ctx, "invoice", "list_pending_invoices_by_provider", map[string]interface{}{
		"provider": provider,
	})
	defer FinishSpan(span)

	const query = `
		SELECT i.id, i.tenant_id, i.environment_id
		FROM invoices i
		WHERE i.invoice_status = $2
		  AND i.payment_status = $3
		  AND i.status         = 'published'
		  AND EXISTS (
			SELECT 1
			FROM entity_integration_mappings m
			INNER JOIN connections c
				ON  c.tenant_id      = m.tenant_id
				AND c.environment_id = m.environment_id
				AND c.provider_type  = $1
				AND c.status         = 'published'
				AND (m.connection_id = c.id OR m.connection_id IS NULL)
			WHERE m.tenant_id      = i.tenant_id
			  AND m.environment_id = i.environment_id
			  AND m.entity_id      = i.id
			  AND m.entity_type    = $4
			  AND m.provider_type  = $1
			  AND m.status         = 'published')`

	rows, err := r.client.Reader(ctx).QueryContext(ctx, query,
		string(provider),
		string(types.InvoiceStatusFinalized),
		string(types.PaymentStatusPending),
		string(types.IntegrationEntityTypeInvoice),
	)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to list pending invoices by provider").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var result []domainInvoice.PendingProviderInvoice
	for rows.Next() {
		var row domainInvoice.PendingProviderInvoice
		if err := rows.Scan(&row.InvoiceID, &row.TenantID, &row.EnvironmentID); err != nil {
			SetSpanError(span, err)
			return nil, ierr.WithError(err).WithHint("failed to scan pending provider invoice row").Mark(ierr.ErrDatabase)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to iterate pending provider invoice rows").Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return result, nil
}

// Helper functions for type conversion
func convertStringPtrToInvoiceLineItemEntityTypePtr(s *string) *types.InvoiceLineItemEntityType {
	if s == nil {
		return nil
	}
	t := types.InvoiceLineItemEntityType(*s)
	return &t
}

func convertStringPtrToPriceTypePtr(s *string) *types.PriceType {
	if s == nil {
		return nil
	}
	t := types.PriceType(*s)
	return &t
}

// GetRevenueTrend returns revenue trend data grouped by time windows
func (r *invoiceRepository) GetRevenueTrend(ctx context.Context, windowCount int) ([]types.RevenueTrendWindow, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	span := StartRepositorySpan(ctx, "invoice", "get_revenue_trend", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": envID,
		"window_count":   windowCount,
	})
	defer FinishSpan(span)

	// Note: windowSize parameter is accepted for API consistency, but currently only MONTH is supported
	// All revenue trend queries use monthly windows regardless of the parameter value
	// Revenue is calculated as the total amount of FINALIZED and published invoices (SUM of total) includes invoices with payment status PENDING, SUCCEEDED, or FAILED
	dateTruncPart := string(types.WindowSizeMonth)
	intervalUnit := "1 month"
	query := fmt.Sprintf(`
		WITH windows AS (
			SELECT
				gs AS window_index,
				(date_trunc('%s', now()) - (gs * interval '%s'))                    AS window_start,
				(date_trunc('%s', now()) - (gs * interval '%s') + interval '%s') AS window_end
			FROM generate_series(0, $1 - 1) AS gs
		),
		currencies AS (
			SELECT DISTINCT currency
			FROM invoices
			WHERE tenant_id = $2
			  AND environment_id = $3
			  AND invoice_status = 'FINALIZED'
			  AND status = 'published'
		)
		SELECT
			w.window_index,
			w.window_start,
			(w.window_end - interval '1 microsecond') AS window_end_inclusive,
			COALESCE(SUM(i.total), 0)::text     AS revenue,
			c.currency
		FROM windows w
		CROSS JOIN currencies c
		LEFT JOIN invoices i
			ON i.issue_date >= w.window_start
		 AND i.issue_date <  w.window_end
		 AND i.tenant_id = $2
		 AND i.environment_id = $3
		 AND i.invoice_status = 'FINALIZED'
		 AND i.status = 'published'
		 AND i.currency = c.currency
		GROUP BY w.window_index, w.window_start, w.window_end, c.currency
		ORDER BY c.currency, w.window_index ASC`, dateTruncPart, intervalUnit, dateTruncPart, intervalUnit, intervalUnit)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, query, windowCount, tenantID, envID)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to get revenue trend").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var results []types.RevenueTrendWindow
	for rows.Next() {
		var result types.RevenueTrendWindow
		if err := rows.Scan(&result.WindowIndex, &result.WindowStart, &result.WindowEnd, &result.Revenue, &result.Currency); err != nil {
			SetSpanError(span, err)
			return nil, ierr.WithError(err).WithHint("failed to scan revenue trend row").Mark(ierr.ErrDatabase)
		}
		results = append(results, result)
	}

	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to iterate revenue trend rows").Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return results, nil
}

// GetInvoicePaymentStatus returns invoice payment status counts
func (r *invoiceRepository) GetInvoicePaymentStatus(ctx context.Context) (*types.InvoicePaymentStatus, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	span := StartRepositorySpan(ctx, "invoice", "get_invoice_payment_status", map[string]interface{}{
		"tenant_id":      tenantID,
		"environment_id": envID,
	})
	defer FinishSpan(span)

	query := `
		WITH invoice_history AS (
			SELECT id, payment_status
			FROM invoices
			WHERE tenant_id = $1
				AND environment_id = $2
				AND invoice_status = 'FINALIZED'
				AND status = 'published'
		)
		SELECT
			COUNT(*) FILTER (WHERE payment_status = 'PENDING')   AS pending_count,
			COUNT(*) FILTER (WHERE payment_status = 'SUCCEEDED') AS succeeded_count,
			COUNT(*) FILTER (WHERE payment_status = 'FAILED')    AS failed_count
		FROM invoice_history`

	var result types.InvoicePaymentStatus
	rows, err := r.client.Reader(ctx).QueryContext(ctx, query, tenantID, envID)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to get invoice payment status").Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	if !rows.Next() {
		// No rows returned, return zero counts
		return &types.InvoicePaymentStatus{}, nil
	}

	if err := rows.Scan(&result.Pending, &result.Succeeded, &result.Failed); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to scan invoice payment status").Mark(ierr.ErrDatabase)
	}

	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("failed to iterate invoice payment status rows").Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return &result, nil
}

// searchedInvoiceIDs selects the ids of this tenant and environment's published invoices whose number contains search.
// Other tables filter by it as a subquery.
func searchedInvoiceIDs(ctx context.Context, search string) *sql.Selector {
	t := sql.Table(invoice.Table)
	return sql.Select(t.C(invoice.FieldID)).From(t).Where(sql.And(
		sql.EQ(t.C(invoice.FieldTenantID), types.GetTenantID(ctx)),
		sql.EQ(t.C(invoice.FieldEnvironmentID), types.GetEnvironmentID(ctx)),
		sql.EQ(t.C(invoice.FieldStatus), string(types.StatusPublished)),
		sql.ContainsFold(t.C(invoice.FieldInvoiceNumber), search),
	))
}
