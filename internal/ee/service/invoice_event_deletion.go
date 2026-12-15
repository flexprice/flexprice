package service

import (
	"context"
	"sort"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// invoiceExternalCustomerIDs resolves the external ids the fence is keyed on: both
// invoice customer columns, plus the usage customers of the invoice's subscription
// (inherited children of a parent), whose usage the invoice bills.
func (s *invoiceService) invoiceExternalCustomerIDs(ctx context.Context, inv *invoice.Invoice) ([]string, error) {
	customerIDs := lo.Uniq(lo.Compact([]string{inv.CustomerID, lo.FromPtr(inv.SubscriptionCustomerID)}))

	externalIDs := make([]string, 0)
	if len(customerIDs) > 0 {
		filter := types.NewNoLimitCustomerFilter()
		filter.CustomerIDs = customerIDs
		customers, err := s.CustomerRepo.List(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, c := range customers {
			externalIDs = append(externalIDs, c.ExternalID)
		}
	}

	if subscriptionID := lo.FromPtr(inv.SubscriptionID); subscriptionID != "" {
		sub, err := s.SubRepo.Get(ctx, subscriptionID)
		if err != nil {
			return nil, err
		}
		usageIDs, err := NewSubscriptionService(s.ServiceParams).ExternalCustomerIDsForSubscription(ctx, sub)
		if err != nil {
			return nil, err
		}
		externalIDs = append(externalIDs, usageIDs...)
	}

	return lo.Uniq(lo.Compact(externalIDs)), nil
}

func (s *invoiceService) eventDeletionFenceApplies(inv *invoice.Invoice) bool {
	return s.EventDeletionRequestRepo != nil && inv != nil && inv.PeriodStart != nil && inv.PeriodEnd != nil
}

// isInvoiceGatedOnEventDeletion reports the deletion holding this invoice, or nil
// when none is. Call it after the invoice row lock and after
// lockInvoiceCustomersForEventDeletion, or it deadlocks against the deletion.
func (s *invoiceService) isInvoiceGatedOnEventDeletion(ctx context.Context, inv *invoice.Invoice) (*events.DeletionRequest, error) {
	if !s.eventDeletionFenceApplies(inv) {
		return nil, nil
	}

	externalIDs, err := s.invoiceExternalCustomerIDs(ctx, inv)
	if err != nil {
		return nil, err
	}
	if len(externalIDs) == 0 {
		return nil, nil
	}

	// Same operators as the deletion guard, so the gate can never be narrower.
	filter := inProgressDeletionFilter(externalIDs)
	filter.PeriodStartLT = inv.PeriodEnd
	filter.PeriodEndGT = inv.PeriodStart

	requests, err := s.EventDeletionRequestRepo.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(requests) == 0 {
		return nil, nil
	}
	return requests[0], nil
}

// lockInvoiceCustomersForEventDeletion takes the same advisory key the deletion
// guard takes, so neither read can pass without seeing the other's write. Must run
// inside the finalization transaction.
func (s *invoiceService) lockInvoiceCustomersForEventDeletion(ctx context.Context, inv *invoice.Invoice) error {
	if !s.eventDeletionFenceApplies(inv) {
		return nil
	}

	externalIDs, err := s.invoiceExternalCustomerIDs(ctx, inv)
	if err != nil {
		return err
	}
	// Sorted, matching the deletion side, so two holders cannot wait on each other.
	sort.Strings(externalIDs)
	for _, externalCustomerID := range externalIDs {
		if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Key: deletionLockKey(ctx, externalCustomerID)}); err != nil {
			return ierr.WithError(err).
				WithHint("Could not serialize finalization against a running event deletion").
				WithReportableDetails(map[string]interface{}{"external_customer_id": externalCustomerID}).
				Mark(ierr.ErrDatabase)
		}
	}
	return nil
}

// Run inside the invoice row lock.
func (s *invoiceService) rejectIfGatedOnEventDeletion(ctx context.Context, inv *invoice.Invoice) error {
	if err := s.lockInvoiceCustomersForEventDeletion(ctx, inv); err != nil {
		return err
	}

	gatedDeletion, err := s.isInvoiceGatedOnEventDeletion(ctx, inv)
	if err != nil {
		return err
	}
	if gatedDeletion != nil {
		return errInvoiceEventDeletionGated(inv.ID, gatedDeletion.RequestID)
	}
	return nil
}

func errInvoiceEventDeletionGated(invoiceID, requestID string) error {
	return ierr.NewError("an event deletion is in progress for this customer and period").
		WithHint("Wait for the running event deletion to finish before changing this invoice").
		WithReportableDetails(map[string]interface{}{
			"invoice_id": invoiceID,
			"request_id": requestID,
		}).
		Mark(ierr.ErrAlreadyExists)
}
