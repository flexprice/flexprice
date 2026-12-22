package admin

import (
	"context"

	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/selfbilling"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// EnvironmentService creates and lists environments for the admin portal.
// Creating does not apply the self-serve environment quota used by the public API.
type EnvironmentService interface {
	CreateEnvironment(ctx context.Context, req admindto.CreateEnvironmentRequest) (*admindto.EnvironmentResponse, error)
	// ListEnvironments returns every published environment of a tenant, newest first.
	ListEnvironments(ctx context.Context, tenantID string) (*admindto.ListEnvironmentsResponse, error)
}

type environmentService struct {
	service.ServiceParams
	selfBilling selfbilling.Service
}

func NewEnvironmentService(params service.ServiceParams, selfBilling selfbilling.Service) EnvironmentService {
	return &environmentService{ServiceParams: params, selfBilling: selfBilling}
}

func (s *environmentService) CreateEnvironment(ctx context.Context, req admindto.CreateEnvironmentRequest) (*admindto.EnvironmentResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	tenantID, userID, err := s.resolveTenant(ctx, req.TenantID, req.Email)
	if err != nil {
		return nil, err
	}

	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, tenantID), "")
	if userID != "" {
		ctx = types.SetUserID(ctx, userID)
	}

	env := req.ToEnvironment(ctx)
	if env == nil {
		return nil, ierr.NewError("failed to build environment").Mark(ierr.ErrInternal)
	}

	if env.Type == types.EnvironmentProduction {
		// Creating a production environment also activates the tenant and syncs self-billing
		// in the same transaction so environment access and tenant status stay in sync.
		if err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			if err := s.EnvironmentRepo.Create(ctx, env); err != nil {
				return err
			}
			_, err := s.selfBilling.SetTenantStatus(ctx, tenantID, selfbilling.TenantStatusChange{Status: types.TenantInternalStatusActive})
			return err
		}); err != nil {
			return nil, err
		}
	} else {
		if err := s.EnvironmentRepo.Create(ctx, env); err != nil {
			return nil, err
		}
	}

	service.StartARRBackfillIfEnabled(types.SetEnvironmentID(ctx, env.ID), s.ServiceParams)

	if s.Logger != nil {
		s.Logger.Info(ctx, "created environment", "environment_id", env.ID, "tenant_id", tenantID, "type", env.Type.String())
	}
	return admindto.NewEnvironmentResponse(env), nil
}

func (s *environmentService) resolveTenant(ctx context.Context, tenantID, email string) (string, string, error) {
	// Cross-tenant email lookup is intentional; admin.secret on the router authorizes the caller.
	var userID string
	if email != "" {
		u, err := s.UserRepo.GetByEmail(ctx, email)
		if err != nil {
			return "", "", err
		}
		if u == nil || u.TenantID == "" {
			return "", "", ierr.NewError("user has no tenant").
				WithHint("The user for this email is not assigned to a tenant").
				Mark(ierr.ErrValidation)
		}
		if tenantID != "" && u.TenantID != tenantID {
			return "", "", ierr.NewError("email does not belong to the given tenant").
				WithHint("tenant_id and email must refer to the same tenant").
				Mark(ierr.ErrValidation)
		}
		tenantID = u.TenantID
		userID = u.ID
	}

	if _, err := s.TenantRepo.GetByID(ctx, tenantID); err != nil {
		return "", "", err
	}
	return tenantID, userID, nil
}

// environmentPageSize is the limit for each environment read. The repository returns nothing for a limit of 0.
const environmentPageSize = 50

func (s *environmentService) ListEnvironments(ctx context.Context, tenantID string) (*admindto.ListEnvironmentsResponse, error) {
	if _, err := s.TenantRepo.GetByID(ctx, tenantID); err != nil {
		return nil, err
	}

	ctx = types.SetTenantID(ctx, tenantID)
	var envs []*environment.Environment
	for offset := 0; ; offset += environmentPageSize {
		page, err := s.EnvironmentRepo.List(ctx, types.Filter{Limit: environmentPageSize, Offset: offset})
		if err != nil {
			return nil, err
		}
		envs = append(envs, page...)
		if len(page) < environmentPageSize {
			break
		}
	}
	return admindto.NewListEnvironmentsResponse(envs), nil
}
