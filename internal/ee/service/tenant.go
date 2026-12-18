package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/auth"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/types"
)

type TenantService interface {
	CreateTenant(ctx context.Context, req dto.CreateTenantRequest) (*dto.TenantResponse, error)
	GetTenantByID(ctx context.Context, id string) (*dto.TenantResponse, error)
	GetTenantInternalStatus(ctx context.Context, id string) (types.TenantInternalStatus, error)
	AssignTenantToUser(ctx context.Context, req dto.AssignTenantRequest) error
	GetAllTenants(ctx context.Context) ([]*dto.TenantResponse, error)
	UpdateTenant(ctx context.Context, id string, req dto.UpdateTenantRequest) (*dto.TenantResponse, error)
}

type tenantService struct {
	ServiceParams
}

func NewTenantService(
	params ServiceParams,
) TenantService {
	return &tenantService{
		ServiceParams: params,
	}
}

func (s *tenantService) CreateTenant(ctx context.Context, req dto.CreateTenantRequest) (*dto.TenantResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	newTenant := req.ToTenant(ctx)
	if s.Config != nil {
		newTenant = tenant.NewBuilder(newTenant).WithBillingScope(s.Config.Billing.NormalizedTenantScope()).Build()
	}

	if err := s.TenantRepo.Create(ctx, newTenant); err != nil {
		return nil, err
	}

	return dto.NewTenantResponse(newTenant), nil
}

func (s *tenantService) GetTenantByID(ctx context.Context, id string) (*dto.TenantResponse, error) {
	t, err := s.TenantRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	return dto.NewTenantResponse(t), nil
}

func (s *tenantService) GetTenantInternalStatus(ctx context.Context, id string) (types.TenantInternalStatus, error) {
	t, err := s.TenantRepo.GetByID(ctx, id)
	if err != nil {
		return "", err
	}

	return t.InternalStatus, nil
}

func (s *tenantService) AssignTenantToUser(ctx context.Context, req dto.AssignTenantRequest) error {
	if err := req.Validate(ctx); err != nil {
		return err
	}

	// Verify tenant exists
	_, err := s.GetTenantByID(ctx, req.TenantID)
	if err != nil {
		return err
	}

	authProvider := auth.NewProvider(s.Config)

	// Assign tenant to user using auth provider
	if err := authProvider.AssignUserToTenant(ctx, req.UserID, req.TenantID); err != nil {
		return err
	}

	return nil
}

func (s *tenantService) GetAllTenants(ctx context.Context) ([]*dto.TenantResponse, error) {
	tenants, err := s.TenantRepo.List(ctx)
	if err != nil {
		return nil, err
	}

	tenantResponses := make([]*dto.TenantResponse, 0, len(tenants))
	for _, t := range tenants {
		tenantResponses = append(tenantResponses, dto.NewTenantResponse(t))
	}

	return tenantResponses, nil
}

func (s *tenantService) UpdateTenant(ctx context.Context, id string, req dto.UpdateTenantRequest) (*dto.TenantResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var updated *tenant.Tenant
	var notifyBilling bool
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Update writes internal_status too, so merge settings into the same locked row as billing transitions.
		current, err := s.TenantRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}

		details := req.BillingDetails.MergeInto(current.BillingDetails)
		updated = tenant.NewBuilder(current).WithSettings(req.Name, details, req.Metadata).Build()
		notifyBilling = current.Name != updated.Name || current.BillingDetails.Address != details.Address
		return s.TenantRepo.Update(txCtx, updated)
	})
	if err != nil {
		return nil, err
	}

	if s.SelfBilling != nil && notifyBilling {
		s.SelfBilling.OnTenantBillingDetailsUpdated(ctx, updated.ID)
	}
	return dto.NewTenantResponse(updated), nil
}
