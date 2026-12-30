package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

const (
	// overdueDetectionLookback bounds how far back the detector looks for invoices to mark, so its first run
	// after a deploy does not replay invoice.overdue for every invoice that went past due long ago.
	overdueDetectionLookback = 7 * 24 * time.Hour
	// overdueBatchSize is how many invoices one transaction marks.
	overdueBatchSize = 200
)

// invoiceOverdueEventID is fixed per invoice, so a repeated publish is deduplicated by system_events.
func invoiceOverdueEventID(invoiceID string) string {
	return types.UUID_PREFIX_SYSTEM_EVENT + "_overdue_" + invoiceID
}

func (s *invoiceService) MarkOverdueInvoices(ctx context.Context) error {
	now := clock.Now()
	dueAfter := now.Add(-overdueDetectionLookback)

	envs, err := s.InvoiceRepo.ListEnvironmentsWithNewlyOverdueInvoices(ctx, dueAfter, now)
	if err != nil {
		s.Logger.Error(ctx, "failed to list environments with overdue invoices", "error", err)
		return err
	}

	var failures []error
	for _, env := range envs {
		envCtx := envContext(ctx, env.TenantID, env.EnvironmentID)
		marked, err := s.markEnvironmentOverdue(envCtx, dueAfter, now)
		if err != nil {
			s.Logger.Error(ctx, "failed to mark invoices overdue",
				"error", err,
				"tenant_id", env.TenantID,
				"environment_id", env.EnvironmentID)
			failures = append(failures, err)
			continue
		}

		s.Logger.Info(ctx, "marked invoices overdue",
			"tenant_id", env.TenantID,
			"environment_id", env.EnvironmentID,
			"count", marked)
	}

	// Marking is idempotent, so failing the run lets Temporal retry the environments that failed.
	return errors.Join(failures...)
}

// markEnvironmentOverdue marks the environment's newly overdue invoices in batches; each batch sets overdue_at and
// writes its invoice.overdue events in one transaction, and the events go out after it commits.
func (s *invoiceService) markEnvironmentOverdue(ctx context.Context, dueAfter, now time.Time) (int, error) {
	total := 0
	for {
		var batch []*invoice.Invoice
		err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
			var err error
			batch, err = s.InvoiceRepo.MarkOverdue(txCtx, dueAfter, now, overdueBatchSize)
			if err != nil {
				return err
			}

			for _, inv := range batch {
				if err := s.publishInvoiceOverdue(txCtx, inv, now); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return total, err
		}

		total += len(batch)
		if len(batch) < overdueBatchSize {
			return total, nil
		}
	}
}

func (s *invoiceService) publishInvoiceOverdue(ctx context.Context, inv *invoice.Invoice, now time.Time) error {
	payload, err := json.Marshal(webhookDto.InternalInvoiceEvent{
		InvoiceID: inv.ID,
		TenantID:  inv.TenantID,
	})
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to build the invoice overdue event").
			Mark(ierr.ErrSystem)
	}

	return s.WebhookPublisher.PublishWebhook(ctx, &types.WebhookEvent{
		ID:            invoiceOverdueEventID(inv.ID),
		EventName:     types.WebhookEventInvoiceOverdue,
		TenantID:      inv.TenantID,
		EnvironmentID: inv.EnvironmentID,
		UserID:        types.GetUserID(ctx),
		Timestamp:     now,
		Payload:       payload,
		EntityType:    types.SystemEntityTypeInvoice,
		EntityID:      inv.ID,
	})
}
