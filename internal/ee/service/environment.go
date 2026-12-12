package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/environment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type EnvironmentService interface {
	CreateEnvironment(ctx context.Context, req dto.CreateEnvironmentRequest) (*dto.EnvironmentResponse, error)
	GetEnvironment(ctx context.Context, id string) (*dto.EnvironmentResponse, error)
	GetEnvironments(ctx context.Context, filter types.Filter) (*dto.ListEnvironmentsResponse, error)
	UpdateEnvironment(ctx context.Context, id string, req dto.UpdateEnvironmentRequest) (*dto.EnvironmentResponse, error)
	// CheckCloneAllowed rejects cloning from or into an environment with billing entities.
	CheckCloneAllowed(ctx context.Context, environmentIDs ...string) error
}

type environmentService struct {
	repo             environment.Repository
	envAccessService EnvAccessService
	settingsService  SettingsService
	ServiceParams
}

func NewEnvironmentService(repo environment.Repository, envAccessService EnvAccessService, settingsService SettingsService, params ServiceParams) EnvironmentService {
	return &environmentService{
		repo:             repo,
		envAccessService: envAccessService,
		settingsService:  settingsService,
		ServiceParams:    params,
	}
}

func (s *environmentService) CreateEnvironment(ctx context.Context, req dto.CreateEnvironmentRequest) (*dto.EnvironmentResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// A credential pinned to one environment may not bring new ones into being.
	if types.GetBoundEnvironmentID(ctx) != "" {
		return nil, ierr.NewError("environment-scoped credentials cannot create environments").
			WithHint("Use a credential that is not bound to a single environment").
			Mark(ierr.ErrPermissionDenied)
	}

	env := req.ToEnvironment(ctx)
	envType := types.EnvironmentType(req.Type)

	// Check environment limits for prod and sandbox environments
	if envType == types.EnvironmentProduction || envType == types.EnvironmentDevelopment {
		// Get tenant config with defaults (tenant-level, no environment_id)
		tenantConfig, err := GetSetting[types.TenantConfig](
			s.settingsService.(*settingsService),
			ctx,
			types.SettingKeyTenantConfig,
		)
		if err != nil {
			return nil, err
		}

		// Get current count of environments of this type
		currentCount, err := s.repo.CountByType(ctx, envType)
		if err != nil {
			return nil, err
		}

		// Determine the limit based on environment type
		var limit int
		if envType == types.EnvironmentProduction {
			limit = tenantConfig.Production
		} else {
			limit = tenantConfig.Development
		}

		// Check if limit is reached
		if currentCount >= limit {
			envTypeName := string(envType)
			return nil, ierr.NewErrorf("environment limit reached: maximum %d %s environment(s) allowed", limit, envTypeName).
				WithHintf("You have reached the maximum limit of %d %s environment(s)", limit, envTypeName).
				Mark(ierr.ErrValidation)
		}
	}

	if err := s.repo.Create(ctx, env); err != nil {
		return nil, err
	}

	return dto.NewEnvironmentResponse(env), nil
}

func (s *environmentService) CheckCloneAllowed(ctx context.Context, environmentIDs ...string) error {
	for _, id := range environmentIDs {
		mode, err := NewBillingEntityService(s.ServiceParams).Status(types.SetEnvironmentID(ctx, id))
		if err != nil {
			return err
		}
		if mode != types.BillingEntityModeOff {
			return ierr.NewErrorf("environment %s has billing entities", id).
				WithHint("Environments with billing entities cannot be cloned from or into").
				WithReportableDetails(map[string]any{"environment_id": id}).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// authorizeEnvironment checks that the caller may act on the environment named
// by id. The id comes from the request (path or body), not from the caller's
// resolved environment, so it must be checked here: a credential bound to one
// environment is refused every other, and users are held to their env mapping.
// The bound check runs before any lookup so a refusal does not reveal whether
// the environment exists.
func (s *environmentService) authorizeEnvironment(ctx context.Context, id string) error {
	if bound := types.GetBoundEnvironmentID(ctx); bound != "" && bound != id {
		return ierr.NewErrorf("access denied to environment %s", id).
			WithHint("This credential is bound to a different environment").
			Mark(ierr.ErrPermissionDenied)
	}

	userID := types.GetUserID(ctx)
	tenantID := types.GetTenantID(ctx)
	if userID != "" && tenantID != "" {
		if !s.envAccessService.HasEnvironmentAccess(ctx, userID, tenantID, id) {
			return ierr.NewErrorf("access denied to environment %s", id).
				WithHint("You don't have access to this environment").
				Mark(ierr.ErrPermissionDenied)
		}
	}
	return nil
}

func (s *environmentService) GetEnvironment(ctx context.Context, id string) (*dto.EnvironmentResponse, error) {
	if err := s.authorizeEnvironment(ctx, id); err != nil {
		return nil, err
	}

	env, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return dto.NewEnvironmentResponse(env), nil
}

func (s *environmentService) GetEnvironments(ctx context.Context, filter types.Filter) (*dto.ListEnvironmentsResponse, error) {

	// explicitly set status to published
	filter.Status = types.StatusPublished

	// A pinned credential sees exactly its own environment. Look it up directly:
	// filtering a paginated List would drop it whenever it falls off the page.
	if bound := types.GetBoundEnvironmentID(ctx); bound != "" {
		response := &dto.ListEnvironmentsResponse{
			Environments: []dto.EnvironmentResponse{},
			Offset:       filter.Offset,
			Limit:        filter.Limit,
		}
		if filter.Offset > 0 {
			return response, nil
		}
		env, err := s.repo.Get(ctx, bound)
		if err != nil {
			return nil, err
		}
		if env.Status == types.StatusPublished {
			response.Environments = append(response.Environments, *dto.NewEnvironmentResponse(env))
		}
		response.Total = len(response.Environments)
		return response, nil
	}

	environments, err := s.repo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Filter environments based on user access
	userID := types.GetUserID(ctx)
	tenantID := types.GetTenantID(ctx)

	var allowedEnvironments []*environment.Environment

	if userID != "" && tenantID != "" {
		// Get user's allowed environments
		userAllowedEnvs := s.envAccessService.GetAllowedEnvironments(ctx, userID, tenantID)

		if len(userAllowedEnvs) == 0 {
			// Empty list means super admin - can see all environments
			allowedEnvironments = environments
		} else {
			// Filter environments based on user's allowed environments
			allowedEnvMap := make(map[string]bool)
			for _, envID := range userAllowedEnvs {
				allowedEnvMap[envID] = true
			}

			for _, env := range environments {
				if allowedEnvMap[env.ID] {
					allowedEnvironments = append(allowedEnvironments, env)
				}
			}
		}
	} else {
		// No user context, return all environments (for backwards compatibility)
		allowedEnvironments = environments
	}

	response := &dto.ListEnvironmentsResponse{
		Environments: make([]dto.EnvironmentResponse, len(allowedEnvironments)),
		Total:        len(allowedEnvironments),
		Offset:       filter.Offset,
		Limit:        filter.Limit,
	}

	for i, env := range allowedEnvironments {
		response.Environments[i] = *dto.NewEnvironmentResponse(env)
	}

	return response, nil
}

func (s *environmentService) UpdateEnvironment(ctx context.Context, id string, req dto.UpdateEnvironmentRequest) (*dto.EnvironmentResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Authorise the environment named in the path, not the one the caller
	// happens to have selected: the two differ whenever the request omits
	// X-Environment-ID, and only this check covers the target being written.
	if err := s.authorizeEnvironment(ctx, id); err != nil {
		return nil, err
	}

	env, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if req.Name != "" {
		env.Name = req.Name
	}
	if req.Type != "" && types.EnvironmentType(req.Type) != env.Type {
		return nil, ierr.NewError("environment type cannot be changed").
			WithHintf("type is immutable; current type is %q", env.Type).
			Mark(ierr.ErrValidation)
	}
	env.UpdatedAt = clock.Now()
	env.UpdatedBy = types.GetUserID(ctx)

	if err := s.repo.Update(ctx, env); err != nil {
		return nil, err
	}

	return dto.NewEnvironmentResponse(env), nil
}
