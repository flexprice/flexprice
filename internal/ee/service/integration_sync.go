package service

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	integrationevents "github.com/flexprice/flexprice/internal/integration/events"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type IntegrationSyncService interface {
	SyncEntity(ctx context.Context, req dto.IntegrationSyncRequest) error
}

type integrationSyncService struct {
	ServiceParams
}

func NewIntegrationSyncService(params ServiceParams) IntegrationSyncService {
	return &integrationSyncService{ServiceParams: params}
}

func (s *integrationSyncService) SyncEntity(ctx context.Context, req dto.IntegrationSyncRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}

	// One connection named: only its provider is synced, not every connected one.
	var only *connection.Connection
	opts := []integrationevents.DispatchOption{integrationevents.Manual()}
	if req.ConnectionID != "" {
		conn, err := s.ConnectionRepo.Get(ctx, req.ConnectionID)
		if err != nil {
			if ierr.IsNotFound(err) {
				return ierr.NewError("connection not found").
					WithHint("The connection to sync with does not exist in this environment").
					Mark(ierr.ErrValidation)
			}
			return err
		}
		if conn.Status != types.StatusPublished {
			return ierr.NewError("connection is not active").
				WithHint("Sync with a published connection").
				Mark(ierr.ErrValidation)
		}
		only = conn
		opts = append(opts, integrationevents.OnlyProvider(conn.ProviderType))
	}

	switch req.EntityType {
	case types.IntegrationEntityTypeInvoice:
		if req.Method == dto.IntegrationSyncMethodPull {
			return s.pullInvoice(ctx, req.EntityID, only)
		}
		return s.syncInvoice(ctx, req.EntityID, req.Resync, only, opts...)
	case types.IntegrationEntityTypeCustomer:
		return s.syncCustomer(ctx, req.EntityID, opts...)
	case types.IntegrationEntityTypeCreditNote:
		if req.Method == dto.IntegrationSyncMethodPull {
			return ierr.NewError("credit notes cannot be pulled").
				WithHint("Credit notes sync one way, from Flexprice to the provider").
				Mark(ierr.ErrValidation)
		}
		return s.syncCreditNote(ctx, req.EntityID, opts...)
	default:
		return ierr.NewError("unsupported entity_type").Mark(ierr.ErrValidation)
	}
}

// pullInvoice reads the invoice back from each published connection in the
// invoice's scope, or from `only` when set.
func (s *integrationSyncService) pullInvoice(ctx context.Context, invoiceID string, only *connection.Connection) error {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, invoiceID)
	if err != nil {
		return err
	}

	connections, err := s.ConnectionRepo.ListPublishedInScope(ctx)
	if err != nil {
		return err
	}
	if only != nil {
		// The named connection must be one the invoice's scope may use.
		var inScope []*connection.Connection
		for _, conn := range connections {
			if conn.ID == only.ID {
				inScope = append(inScope, conn)
			}
		}
		if len(inScope) == 0 {
			return ierr.NewError("connection is not available for this invoice").
				WithHint("Sync with a connection that belongs to the invoice's billing entity").
				Mark(ierr.ErrValidation)
		}
		connections = inScope
	}

	for _, conn := range connections {
		integ, err := s.IntegrationFactory.GetIntegrationByProvider(ctx, conn.ProviderType)
		if err != nil {
			continue
		}
		if err := integ.PullAndUpdateInvoice(ctx, invoiceID); err != nil {
			return err
		}
	}

	return nil
}

func (s *integrationSyncService) syncInvoice(ctx context.Context, invoiceID string, resync bool, only *connection.Connection, opts ...integrationevents.DispatchOption) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}
	if inv.InvoiceStatus == types.InvoiceStatusSkipped {
		return ierr.NewError("cannot sync a skipped invoice").
			WithHint("Skipped invoices (zero-dollar) cannot be synced to external vendors").
			Mark(ierr.ErrValidation)
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	if only != nil {
		disabled, err := NewInvoiceService(s.ServiceParams).IsInvoiceSyncDisabled(ctx, inv.ID, only.ProviderType)
		if err != nil {
			return err
		}
		if disabled {
			return ierr.NewErrorf("invoice sync to %s is turned off for invoice %s", only.ProviderType, inv.ID).
				WithHintf("Invoice sync to %s is turned off for this invoice's customer or subscription, or the subscription is billed through a marketplace", only.ProviderType).
				Mark(ierr.ErrValidation)
		}
	}

	payload, err := json.Marshal(map[string]string{"invoice_id": invoiceID})
	if err != nil {
		return err
	}

	event := &types.WebhookEvent{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Payload:       payload,
	}
	err = integrationevents.DispatchInvoiceVendorSync(
		ctx, s.Config, s.ConnectionRepo, s.EntityIntegrationMappingRepo, s.Logger, event, "", resync, opts...,
	)
	// The dispatch joins provider errors, which drops their hints.
	if ierr.IsAlreadyExists(err) {
		return ierr.WithError(err).
			WithHint("A sync of this invoice is already running. Try again once it finishes.").
			Mark(ierr.ErrAlreadyExists)
	}
	return err
}

func (s *integrationSyncService) syncCreditNote(ctx context.Context, creditNoteID string, opts ...integrationevents.DispatchOption) error {
	cn, err := s.CreditNoteRepo.Get(ctx, creditNoteID)
	if err != nil {
		return err
	}

	event := &types.WebhookEvent{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
	}
	billingEntityService := NewBillingEntityService(s.ServiceParams)
	err = integrationevents.PushCreditNoteVendorSync(
		ctx, s.ConnectionRepo, s.EntityIntegrationMappingRepo, s.RefundRepo, billingEntityService, s.Logger, cn, event, opts...,
	)
	if ierr.IsAlreadyExists(err) {
		return ierr.WithError(err).
			WithHint("A sync of this credit note is already running. Try again once it finishes.").
			Mark(ierr.ErrAlreadyExists)
	}
	return err
}

func (s *integrationSyncService) syncCustomer(ctx context.Context, customerID string, opts ...integrationevents.DispatchOption) error {
	if _, err := s.CustomerRepo.Get(ctx, customerID); err != nil {
		return err
	}
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, customerID)
	if err != nil {
		return err
	}

	payload, err := json.Marshal(webhookDto.InternalCustomerEvent{CustomerID: customerID})
	if err != nil {
		return err
	}

	event := &types.WebhookEvent{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Payload:       payload,
	}
	return integrationevents.DispatchCustomerVendorSync(
		ctx, s.Config, s.ConnectionRepo, s.EntityIntegrationMappingRepo, s.Logger, event, "", opts...,
	)
}
