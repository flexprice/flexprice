package cron

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
)

// InvoiceOverdueActivities wraps the overdue detector cron job.
type InvoiceOverdueActivities struct {
	invoiceService service.InvoiceService
	logger         *logger.Logger
}

// NewInvoiceOverdueActivities builds activities for the overdue detector workflow.
func NewInvoiceOverdueActivities(invoiceService service.InvoiceService, log *logger.Logger) *InvoiceOverdueActivities {
	return &InvoiceOverdueActivities{
		invoiceService: invoiceService,
		logger:         log,
	}
}

// MarkOverdueInvoicesActivity marks newly overdue invoices in every environment.
func (a *InvoiceOverdueActivities) MarkOverdueInvoicesActivity(ctx context.Context) error {
	if err := a.invoiceService.MarkOverdueInvoices(ctx); err != nil {
		a.logger.Error(ctx, "MarkOverdueInvoicesActivity failed", "error", err)
		return err
	}
	return nil
}
