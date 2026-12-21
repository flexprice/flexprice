package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/settings"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	authProvider "github.com/flexprice/flexprice/internal/auth"
	"github.com/flexprice/flexprice/internal/config"
	domainAuth "github.com/flexprice/flexprice/internal/domain/auth"
	domainEnvironment "github.com/flexprice/flexprice/internal/domain/environment"
	domainSecret "github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/domain/user"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/rbac"
	"github.com/flexprice/flexprice/internal/types"
)

// Lifetimes of the one-time links that let a user set their password.
const (
	inviteLinkTTL = 7 * 24 * time.Hour
	resetLinkTTL  = 24 * time.Hour
)

// Limits on an emailed invite, which keeps going when the caller goes away.
const (
	emailInviteTimeout   = 30 * time.Second
	inviteCleanupTimeout = 10 * time.Second
)

type UserService interface {
	GetUserInfo(ctx context.Context) (*dto.UserResponse, error)
	CreateUser(ctx context.Context, req *dto.CreateUserRequest) (*dto.CreateUserResponse, error)
	UpdateUser(ctx context.Context, req *dto.UpdateUserRequest) (*dto.UpdateUserResponse, error)
	UpdateServiceAccount(ctx context.Context, id string, req *dto.UpdateServiceAccountRequest) (*dto.UpdateServiceAccountResponse, error)
	UpdateUserRoles(ctx context.Context, id string, req *dto.UpdateUserRolesRequest) (*dto.UpdateUserRolesResponse, error)
	DeleteUser(ctx context.Context, id string) error
	RemoveUser(ctx context.Context, id string) error
	CreatePasswordLink(ctx context.Context, id string) (*dto.PasswordLinkResponse, error)
	ChangePassword(ctx context.Context, req *dto.ChangePasswordRequest) error
	ListUsersByFilter(ctx context.Context, filter *types.UserFilter) (*dto.ListUsersResponse, error)
	CreateSupportChatToken(ctx context.Context) (*dto.SupportChatTokenResponse, error)
}

type userService struct {
	userRepo        user.Repository
	tenantRepo      tenant.Repository
	authRepo        domainAuth.Repository
	secretRepo      domainSecret.Repository
	environmentRepo domainEnvironment.Repository
	db              postgres.IClient
	cfg             *config.Configuration
	rbacService     *rbac.RBACService
	settingsService SettingsService
	logger          *logger.Logger
	newProvider     func(*config.Configuration) authProvider.Provider
}

func NewUserService(
	userRepo user.Repository,
	tenantRepo tenant.Repository,
	authRepo domainAuth.Repository,
	secretRepo domainSecret.Repository,
	environmentRepo domainEnvironment.Repository,
	db postgres.IClient,
	cfg *config.Configuration,
	rbacService *rbac.RBACService,
	settingsService SettingsService,
	logger *logger.Logger,
) UserService {
	return &userService{
		userRepo:        userRepo,
		tenantRepo:      tenantRepo,
		authRepo:        authRepo,
		secretRepo:      secretRepo,
		environmentRepo: environmentRepo,
		db:              db,
		cfg:             cfg,
		rbacService:     rbacService,
		settingsService: settingsService,
		logger:          logger,
	}
}

func (s *userService) GetUserInfo(ctx context.Context) (*dto.UserResponse, error) {
	userID := types.GetUserID(ctx)
	if userID == "" {
		return nil, ierr.NewError("user ID is required").
			WithHint("User ID is required").
			Mark(ierr.ErrValidation)
	}

	tenantID := types.GetTenantID(ctx)
	if tenantID == "" {
		return nil, ierr.NewError("tenant ID is required").
			WithHint("Tenant ID is required").
			Mark(ierr.ErrValidation)
	}

	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}

	tenant, err := s.tenantRepo.GetByID(ctx, user.TenantID)
	if err != nil {
		return nil, err
	}

	return dto.NewUserResponse(user, tenant), nil
}

func (s *userService) CreateUser(ctx context.Context, req *dto.CreateUserRequest) (*dto.CreateUserResponse, error) {
	req.Email = types.NormalizeEmail(req.Email)
	if err := req.Validate(); err != nil {
		return nil, err
	}

	tenantID := types.GetTenantID(ctx)
	if tenantID == "" {
		return nil, ierr.NewError("tenant ID is required").
			WithHint("Tenant ID is required in context").
			Mark(ierr.ErrValidation)
	}

	// Verify tenant exists
	tenant, err := s.tenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	// Get current user ID for audit fields
	currentUserID := types.GetUserID(ctx)
	if currentUserID == "" {
		currentUserID = "system"
	}

	var newUser *user.User
	var password *string
	var inviteLink *dto.PasswordLinkResponse

	switch req.Type {
	case types.UserTypeUser:
		// invite user to the tenant
		newUser, password, err = s.InviteUser(ctx, req, currentUserID)
		if err != nil {
			return nil, err
		}
		// Self-hosted invitees get a one-time link to set their own password.
		if authProvider.NewProvider(s.cfg).GetProvider() == types.AuthProviderFlexprice {
			inviteLink, err = s.signPasswordLink(newUser, authProvider.PasswordLinkPurposeInvite, "")
			if err != nil {
				return nil, err
			}
		}

	case types.UserTypeServiceAccount:
		if s.rbacService == nil {
			return nil, ierr.NewError("RBAC not configured").
				WithHint("Service accounts require RBAC for role validation; provide a non-nil RBAC service.").
				Mark(ierr.ErrValidation)
		}
		if err := s.rbacService.ValidateRoles(req.Type, req.Roles); err != nil {
			return nil, err
		}
		if err := s.rbacService.CanGrantRoles(types.GetRoles(ctx), req.Roles); err != nil {
			return nil, err
		}
		newUser = &user.User{
			ID:    types.GenerateUUIDWithPrefix(types.UUID_PREFIX_USER),
			Name:  req.Name,
			Email: "",
			Type:  types.UserTypeServiceAccount,
			Roles: req.Roles,
		}
		newUser.BaseModel = types.GetDefaultBaseModel(ctx)
		newUser.BaseModel.CreatedBy = currentUserID
		newUser.BaseModel.UpdatedBy = currentUserID

		if err := newUser.Validate(); err != nil {
			return nil, err
		}
		if err := s.userRepo.Create(ctx, newUser); err != nil {
			return nil, err
		}
	default:
		return nil, ierr.NewError("invalid user type").WithHint("Type must be 'user' or 'service_account'").Mark(ierr.ErrValidation)
	}

	passwordValue := ""
	if password != nil {
		passwordValue = *password
	}
	resp := &dto.CreateUserResponse{
		UserResponse: dto.NewUserResponse(newUser, tenant),
		Password:     passwordValue,
	}
	if inviteLink != nil {
		resp.InviteToken = inviteLink.Token
		resp.InviteExpiresAt = &inviteLink.ExpiresAt
	}
	return resp, nil
}

func (s *userService) ListUsersByFilter(ctx context.Context, filter *types.UserFilter) (*dto.ListUsersResponse, error) {
	// Get tenant ID from context
	tenantID := types.GetTenantID(ctx)
	if tenantID == "" {
		return nil, ierr.NewError("tenant_id not found in context").
			WithHint("Authentication context is missing tenant information").
			Mark(ierr.ErrValidation)
	}

	// Get users by filter from repository (tenantID comes from context in repo)
	users, total, err := s.userRepo.ListByFilter(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Get tenant for response construction
	tenant, err := s.tenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	// Convert to DTOs
	userResponses := make([]*dto.UserResponse, len(users))
	for i, u := range users {
		userResponses[i] = dto.NewUserResponse(u, tenant)
	}

	return &dto.ListUsersResponse{
		Items:      userResponses,
		Pagination: types.NewPaginationResponse(int(total), filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *userService) UpdateUser(ctx context.Context, req *dto.UpdateUserRequest) (*dto.UpdateUserResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	userID := types.GetUserID(ctx)
	if userID == "" {
		return nil, ierr.NewError("user ID is required").
			WithHint("User ID is required").
			Mark(ierr.ErrValidation)
	}

	tenantID := types.GetTenantID(ctx)
	if tenantID == "" {
		return nil, ierr.NewError("tenant ID is required").
			WithHint("Tenant ID is required").
			Mark(ierr.ErrValidation)
	}

	existingUser, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}

	tenant, err := s.tenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	mergedMetadata := make(map[string]string, len(existingUser.Metadata)+len(req.Metadata))
	for key, value := range existingUser.Metadata {
		mergedMetadata[key] = value
	}
	for key, value := range req.Metadata {
		mergedMetadata[key] = value
	}
	existingUser.Metadata = mergedMetadata

	if req.Name != "" {
		existingUser.Name = req.Name
	}

	existingUser.UpdatedBy = types.GetUserID(ctx)
	existingUser.UpdatedAt = types.GetDefaultBaseModel(ctx).UpdatedAt

	if err := s.userRepo.Update(ctx, existingUser); err != nil {
		return nil, err
	}

	return &dto.UpdateUserResponse{UserResponse: dto.NewUserResponse(existingUser, tenant)}, nil
}

func (s *userService) UpdateServiceAccount(ctx context.Context, id string, req *dto.UpdateServiceAccountRequest) (*dto.UpdateServiceAccountResponse, error) {
	if id == "" {
		return nil, ierr.NewError("service account ID is required").
			WithHint("Provide a valid service account ID").
			Mark(ierr.ErrValidation)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	tenantID := types.GetTenantID(ctx)
	if tenantID == "" {
		return nil, ierr.NewError("tenant ID is required").
			WithHint("Tenant ID is required").
			Mark(ierr.ErrValidation)
	}

	existingUser, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existingUser.Type != types.UserTypeServiceAccount {
		return nil, ierr.NewError("service account not found").
			WithHint("The provided ID does not belong to a service account").
			WithReportableDetails(map[string]interface{}{"id": id}).
			Mark(ierr.ErrNotFound)
	}
	if existingUser.Status == types.StatusArchived {
		return nil, ierr.NewError("service account is archived").
			WithHint("Archived service accounts cannot be updated").
			WithReportableDetails(map[string]interface{}{"id": id}).
			Mark(ierr.ErrValidation)
	}

	tenant, err := s.tenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	if req.Name != existingUser.Name {
		existingUser.Name = req.Name
		existingUser.UpdatedBy = types.GetUserID(ctx)
		existingUser.UpdatedAt = types.GetDefaultBaseModel(ctx).UpdatedAt

		if err := s.userRepo.Update(ctx, existingUser); err != nil {
			return nil, err
		}
	}

	return &dto.UpdateServiceAccountResponse{UserResponse: dto.NewUserResponse(existingUser, tenant)}, nil
}

// UpdateUserRoles updates the roles of a user account. Only a super_admin may
// call it, and nobody may change their own roles — so a tenant can never be
// left without a super_admin. Service accounts are excluded: their roles are
// fixed at creation.
func (s *userService) UpdateUserRoles(ctx context.Context, id string, req *dto.UpdateUserRolesRequest) (*dto.UpdateUserRolesResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, ierr.NewError("user ID is required").
			WithHint("Provide a valid user ID").
			Mark(ierr.ErrValidation)
	}

	tenantID := types.GetTenantID(ctx)
	if tenantID == "" {
		return nil, ierr.NewError("tenant ID is required").
			WithHint("Tenant ID is required").
			Mark(ierr.ErrValidation)
	}

	if !types.IsSuperAdminUser(ctx) {
		return nil, ierr.NewError("only super_admin can update roles").
			WithHint("Ask a tenant super_admin to update roles").
			Mark(ierr.ErrPermissionDenied)
	}

	callerID := types.GetUserID(ctx)
	if id == callerID {
		return nil, ierr.NewError("cannot update your own roles").
			WithHint("Ask another super_admin to change your roles").
			Mark(ierr.ErrPermissionDenied)
	}

	existingUser, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if existingUser.Type != types.UserTypeUser {
		return nil, ierr.NewError("role updates are only supported for user accounts").
			WithHint("Service account roles are fixed at creation and cannot be changed").
			WithReportableDetails(map[string]interface{}{"id": id, "type": existingUser.Type}).
			Mark(ierr.ErrValidation)
	}
	if existingUser.Status == types.StatusArchived {
		return nil, ierr.NewError("user is archived").
			WithHint("Archived users cannot have their roles updated").
			WithReportableDetails(map[string]interface{}{"id": id}).
			Mark(ierr.ErrValidation)
	}

	if s.rbacService == nil {
		return nil, ierr.NewError("RBAC not configured").
			WithHint("Role assignment requires RBAC for role validation; provide a non-nil RBAC service.").
			Mark(ierr.ErrValidation)
	}
	if err := s.rbacService.ValidateRoles(existingUser.Type, req.Roles); err != nil {
		return nil, err
	}

	if err := s.db.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.ensureNoActiveAPIKeys(txCtx, id); err != nil {
			return err
		}
		return s.userRepo.UpdateRoles(txCtx, id, req.Roles)
	}); err != nil {
		return nil, err
	}

	s.logger.Info(ctx, "user roles updated",
		"user_id", id, "tenant_id", tenantID, "actor_id", callerID,
		"old_roles", existingUser.Roles, "new_roles", req.Roles)

	// UpdateRoles invalidated the cache, so this reads the new state back and
	// repopulates it — the response reflects what was actually stored, and the
	// user's next /users/me is warm rather than waiting out the TTL.
	updatedUser, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	tenant, err := s.tenantRepo.GetByID(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	return &dto.UpdateUserRolesResponse{UserResponse: dto.NewUserResponse(updatedUser, tenant)}, nil
}

// ensureNoActiveAPIKeys fails if the user still holds an active (published,
// unexpired) API key anywhere in the tenant. A key snapshots its owner's roles
// at creation and never re-reads them (see ent/schema/secret.go), so changing
// the owner's roles would leave the key running on the old ones indefinitely.
// The error names the offending keys, grouped by environment ID, so the caller
// can tell the user exactly what to expire before retrying.
//
// Secrets are environment-scoped while roles are tenant-wide, hence the search
// across every environment rather than just the caller's.
func (s *userService) ensureNoActiveAPIKeys(ctx context.Context, userID string) error {
	now := clock.Now()
	tenantCtx := types.SetEnvironmentID(ctx, "")

	secrets, err := s.secretRepo.ListAll(tenantCtx, &types.SecretFilter{
		QueryFilter:  types.NewNoLimitPublishedQueryFilter(),
		UserID:       &userID,
		NotExpiredAt: &now,
	})
	if err != nil {
		return err
	}
	if len(secrets) == 0 {
		return nil
	}

	secretsByEnv := lo.GroupBy(secrets, func(sec *domainSecret.Secret) string {
		return sec.EnvironmentID
	})

	keysByEnv := make(map[string]dto.ActiveEnvironmentAPIKeys, len(secretsByEnv))
	for envID, envSecrets := range secretsByEnv {
		env, err := s.environmentRepo.Get(ctx, envID)
		if err != nil {
			return err
		}
		keysByEnv[envID] = dto.ActiveEnvironmentAPIKeys{
			EnvName: env.Name,
			APIKeys: lo.Map(envSecrets, func(sec *domainSecret.Secret, _ int) dto.ActiveAPIKey {
				return dto.ActiveAPIKey{ID: sec.ID, KeyName: sec.Name}
			}),
		}
	}

	return ierr.NewError("user has active API keys").
		WithHint("Expire this user's existing API keys before changing their role").
		WithReportableDetails(map[string]interface{}{
			"id":                   userID,
			"active_api_keys":      keysByEnv,
			"active_api_key_count": len(secrets),
		}).
		Mark(ierr.ErrValidation)
}

// InviteUser invites a user to the tenant
func (s *userService) InviteUser(ctx context.Context, req *dto.CreateUserRequest, currentUserID string) (*user.User, *string, error) {

	var userID string

	// Service accounts must not invite.
	if !types.IsSuperAdminUser(ctx) {
		return nil, nil, ierr.NewError("only super_admin users can invite users").
			WithHint("Ask a tenant super_admin to invite this user").
			Mark(ierr.ErrPermissionDenied)
	}

	// Resolve and check the roles up front. Everything below provisions state —
	// a provider identity, an auth record — that this function does not roll
	// back, so a rejected role must fail before any of it is created rather than
	// leaving an orphaned account behind holding the invitee's email.
	// Invited users default to super_admin when no roles are specified.
	roles := req.Roles
	if len(roles) == 0 {
		roles = []string{types.RoleSuperAdmin.String()}
	} else {
		if s.rbacService == nil {
			return nil, nil, ierr.NewError("RBAC not configured").
				WithHint("Role assignment requires RBAC for role validation; provide a non-nil RBAC service.").
				Mark(ierr.ErrValidation)
		}
		if err := s.rbacService.ValidateRoles(types.UserTypeUser, roles); err != nil {
			return nil, nil, err
		}
		if err := s.rbacService.CanGrantRoles(types.GetRoles(ctx), roles); err != nil {
			return nil, nil, err
		}
	}

	req.Email = types.NormalizeEmail(req.Email)
	existingUser, err := s.userRepo.GetByEmail(ctx, req.Email)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, nil, err
	}
	sender := s.inviteSender(req.RedirectTo)
	if existingUser != nil && sender != nil {
		if err := s.resendInvite(ctx, sender, existingUser, req.RedirectTo); err != nil {
			return nil, nil, err
		}
		return existingUser, lo.ToPtr(""), nil
	}
	if existingUser != nil {
		return nil, nil, ierr.NewError("email already in use").
			WithHint("A user with this email already exists in this tenant").
			WithReportableDetails(map[string]interface{}{"email": req.Email}).
			Mark(ierr.ErrAlreadyExists)
	}
	// Enforce per-tenant user limit from add_user_config (GetSetting returns default when not set)
	svc, ok := s.settingsService.(*settingsService)
	if !ok || svc == nil {
		return nil, nil, ierr.NewError("settings service not configured").
			WithHint("User creation requires settings service for add_user_config.").
			Mark(ierr.ErrValidation)
	}
	addUserConfig, err := GetSetting[settings.TenantConfig](svc, ctx, types.SettingKeyTenantConfig)
	if err != nil {
		return nil, nil, err
	}
	// ListByFilter uses tenant from context and repo filters by StatusPublished
	_, totalActiveUsers, err := s.userRepo.ListByFilter(ctx, &types.UserFilter{
		QueryFilter: &types.QueryFilter{
			Limit:  lo.ToPtr(1),
			Offset: lo.ToPtr(0),
			Status: lo.ToPtr(types.StatusPublished),
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if totalActiveUsers >= int64(addUserConfig.MaxUsers) {
		return nil, nil, ierr.NewError("user limit reached: you cannot add any more users").
			WithHintf("Maximum %d user(s) allowed for this tenant. Limit reached.", addUserConfig.MaxUsers).
			WithReportableDetails(map[string]interface{}{"max_users": addUserConfig.MaxUsers, "current_active_users": totalActiveUsers}).
			Mark(ierr.ErrValidation)
	}

	if s.cfg == nil {
		return nil, nil, ierr.NewError("auth configuration missing").
			WithHint("User creation requires auth provider configuration").
			Mark(ierr.ErrValidation)
	}

	provider := s.provider()
	inviteReq := authProvider.UserInviteRequest{Email: req.Email}
	if sender != nil {
		// Once the provider holds an account, finish or undo the invite even if the caller goes away.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), emailInviteTimeout)
		defer cancel()

		inviteReq.EmailInvite = true
		inviteReq.TenantName, inviteReq.InvitedBy = s.inviteEmailDetails(ctx, currentUserID)
	}
	inviteResp, err := provider.UserInvite(ctx, inviteReq)
	if err != nil {
		return nil, nil, err
	}
	userID = inviteResp.ID
	password := inviteResp.Password

	// Persist provider-specific auth material for later login (e.g. Flexprice bcrypt hash).
	if inviteResp.AuthRecord != nil {
		if s.authRepo == nil {
			return nil, nil, ierr.NewError("auth repository not configured").
				WithHint("Auth provider returned an auth record but auth repository is nil").
				Mark(ierr.ErrValidation)
		}
		if err := s.authRepo.CreateAuth(ctx, inviteResp.AuthRecord); err != nil {
			return nil, nil, err
		}
	}

	newUser := &user.User{
		ID:    userID,
		Email: req.Email,
		Type:  types.UserTypeUser,
		Roles: roles,
	}
	newUser.BaseModel = types.GetDefaultBaseModel(ctx)
	newUser.BaseModel.CreatedBy = currentUserID
	newUser.BaseModel.UpdatedBy = currentUserID

	if err := newUser.Validate(); err != nil {
		return nil, nil, err
	}
	if sender != nil {
		if err := s.saveAndEmailInvite(ctx, provider, sender, newUser, req.RedirectTo); err != nil {
			return nil, nil, err
		}
		return newUser, &password, nil
	}
	if err := s.userRepo.Create(ctx, newUser); err != nil {
		return nil, nil, err
	}
	return newUser, &password, nil
}

// provider returns the configured auth provider; tests replace it through newProvider.
func (s *userService) provider() authProvider.Provider {
	if s.newProvider != nil {
		return s.newProvider(s.cfg)
	}
	return authProvider.NewProvider(s.cfg)
}

// inviteSender returns the provider that emails invites when the dashboard asked for one, else nil.
func (s *userService) inviteSender(redirectTo string) authProvider.InviteSender {
	if redirectTo == "" || s.cfg == nil {
		return nil
	}
	sender, _ := s.provider().(authProvider.InviteSender)
	return sender
}

// inviteEmailDetails returns the workspace name and the inviter's email for the invite email; either is empty when unknown.
func (s *userService) inviteEmailDetails(ctx context.Context, inviterID string) (string, string) {
	tenantName := ""
	if t, err := s.tenantRepo.GetByID(ctx, types.GetTenantID(ctx)); err == nil {
		tenantName = t.Name
	}

	invitedBy := ""
	if inviter, err := s.userRepo.GetByID(ctx, inviterID); err == nil {
		invitedBy = inviter.Email
	}
	return tenantName, invitedBy
}

// resendInvite emails a fresh invite link to a member who has not joined yet.
func (s *userService) resendInvite(ctx context.Context, sender authProvider.InviteSender, member *user.User, redirectTo string) error {
	joined, err := sender.EmailConfirmed(ctx, member.ID)
	// No provider account means the member signs in another way (SSO), so there is no invite to re-send.
	if ierr.IsNotFound(err) {
		return ierr.NewError("user already joined").
			WithHintf("%s is already a member of this workspace.", member.Email).
			WithReportableDetails(map[string]interface{}{"email": member.Email}).
			Mark(ierr.ErrAlreadyExists)
	}
	if err != nil {
		return err
	}
	if joined {
		return ierr.NewError("user already joined").
			WithHintf("%s is already a member of this workspace. They can reset their password from the sign-in page.", member.Email).
			WithReportableDetails(map[string]interface{}{"email": member.Email}).
			Mark(ierr.ErrAlreadyExists)
	}
	return sender.SendInvite(ctx, member.Email, redirectTo)
}

// saveAndEmailInvite saves the member and emails the invite together, removing the provider's account if either fails.
func (s *userService) saveAndEmailInvite(ctx context.Context, provider authProvider.Provider, sender authProvider.InviteSender, member *user.User, redirectTo string) error {
	sent := false
	err := s.db.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.userRepo.Create(txCtx, member); err != nil {
			return err
		}
		if err := sender.SendInvite(txCtx, member.Email, redirectTo); err != nil {
			return err
		}
		sent = true
		return nil
	})
	if err == nil {
		return nil
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inviteCleanupTimeout)
	defer cancel()
	// Only the commit failed, and it may still have landed: a saved member keeps its account.
	if sent {
		if _, getErr := s.userRepo.GetByID(types.WithForceWriter(cleanupCtx), member.ID); getErr == nil {
			return nil
		}
	}
	if removeErr := provider.RemoveUser(cleanupCtx, member.ID); removeErr != nil {
		s.logger.Error(ctx, "failed to remove the invited user from the auth provider",
			"error", removeErr,
			"user_id", member.ID,
		)
	}
	return err
}

// CreatePasswordLink makes a one-time link that lets a team member set their
// password: an invite link if they never set one, otherwise a reset link.
func (s *userService) CreatePasswordLink(ctx context.Context, id string) (*dto.PasswordLinkResponse, error) {
	if id == "" {
		return nil, ierr.NewError("user ID is required").
			WithHint("Provide a valid user ID").
			Mark(ierr.ErrValidation)
	}

	if !types.IsSuperAdminUser(ctx) {
		return nil, ierr.NewError("only super_admin can create password links").
			WithHint("Ask a tenant super_admin to create this link").
			Mark(ierr.ErrPermissionDenied)
	}

	// The link replaces the member's password, so an API key must not be able to get one.
	if _, source, ok := types.GetActor(ctx); !ok || source != types.SourceDashboard {
		return nil, ierr.NewError("password link outside a dashboard session").
			WithHint("Create password links from the dashboard while signed in").
			Mark(ierr.ErrPermissionDenied)
	}

	if s.cfg == nil || authProvider.NewProvider(s.cfg).GetProvider() != types.AuthProviderFlexprice {
		return nil, ierr.NewError("password links need flexprice auth").
			WithHint("Password links are only available when Flexprice stores passwords").
			Mark(ierr.ErrValidation)
	}

	target, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if target.TenantID != types.GetTenantID(ctx) {
		return nil, ierr.NewError("user not found").
			WithHint("User not found").
			Mark(ierr.ErrNotFound)
	}
	if target.Type != types.UserTypeUser {
		return nil, ierr.NewError("password links are only for human users").
			WithHint("Password links are only for team members, not service accounts").
			Mark(ierr.ErrValidation)
	}
	if target.Status != types.StatusPublished {
		return nil, ierr.NewError("user is archived").
			WithHint("This user has been removed").
			Mark(ierr.ErrValidation)
	}

	purpose := authProvider.PasswordLinkPurposeReset
	currentPasswordHash := ""
	existingAuth, err := s.authRepo.GetAuthByUserID(ctx, id)
	switch {
	case err == nil:
		currentPasswordHash = existingAuth.Token
	case ierr.IsNotFound(err):
		purpose = authProvider.PasswordLinkPurposeInvite
	default:
		return nil, err
	}

	link, err := s.signPasswordLink(target, purpose, currentPasswordHash)
	if err != nil {
		return nil, err
	}

	s.logger.Info(ctx, "password link created",
		"actor_user_id", types.GetUserID(ctx),
		"target_user_id", id,
		"tenant_id", target.TenantID,
		"purpose", purpose,
	)
	return link, nil
}

// ChangePassword sets a new password for the signed-in user. Being signed in to the
// dashboard is the proof of identity: self-hosted has no email to fall back on when
// the current password is forgotten, so it is not asked for.
func (s *userService) ChangePassword(ctx context.Context, req *dto.ChangePasswordRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}

	// An API key must not be able to take over its owner's dashboard login.
	_, source, ok := types.GetActor(ctx)
	userID := types.GetUserID(ctx)
	if !ok || source != types.SourceDashboard || userID == "" {
		return ierr.NewError("password change outside a dashboard session").
			WithHint("Change your password from the dashboard while signed in").
			Mark(ierr.ErrPermissionDenied)
	}

	if s.cfg == nil || authProvider.NewProvider(s.cfg).GetProvider() != types.AuthProviderFlexprice {
		return ierr.NewError("password change needs flexprice auth").
			WithHint("Passwords can only be changed here when Flexprice stores them").
			Mark(ierr.ErrValidation)
	}

	hashedPassword, err := authProvider.HashPassword(req.Password)
	if err != nil {
		return err
	}

	err = s.db.WithTx(ctx, func(txCtx context.Context) error {
		// Same lock as setting a password from a link, so the two cannot interleave.
		if err := s.db.LockWithWait(txCtx, postgres.LockRequest{Key: "password_link:" + userID}); err != nil {
			return ierr.WithError(err).
				WithHint("Failed to change password").
				Mark(ierr.ErrInternal)
		}

		existingAuth, err := s.authRepo.GetAuthByUserID(txCtx, userID)
		if err != nil {
			if ierr.IsNotFound(err) {
				return ierr.NewError("user has no password row").
					WithHint("Your account doesn't use a password").
					Mark(ierr.ErrValidation)
			}
			return err
		}

		existingAuth.Token = hashedPassword
		existingAuth.UpdatedAt = clock.Now()
		return s.authRepo.UpdateAuth(txCtx, existingAuth)
	})
	if err != nil {
		return err
	}

	s.logger.Info(ctx, "password changed by its user",
		"user_id", userID,
		"tenant_id", types.GetTenantID(ctx),
	)
	return nil
}

// signPasswordLink makes a one-time link that lets target set their password.
func (s *userService) signPasswordLink(target *user.User, purpose authProvider.PasswordLinkPurpose, currentPasswordHash string) (*dto.PasswordLinkResponse, error) {
	signer, err := authProvider.NewPasswordLinkSigner(s.cfg.Auth.Secret)
	if err != nil {
		return nil, err
	}

	ttl := resetLinkTTL
	if purpose == authProvider.PasswordLinkPurposeInvite {
		ttl = inviteLinkTTL
	}
	expiresAt := clock.Now().Add(ttl).Truncate(time.Second)

	token, err := signer.Sign(authProvider.PasswordLinkClaims{
		UserID:    target.ID,
		TenantID:  target.TenantID,
		Purpose:   purpose,
		ExpiresAt: expiresAt.Unix(),
	}, currentPasswordHash)
	if err != nil {
		return nil, err
	}

	return &dto.PasswordLinkResponse{
		Token:     token,
		Purpose:   string(purpose),
		ExpiresAt: expiresAt,
	}, nil
}

func (s *userService) DeleteUser(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("service account ID is required").
			WithHint("Provide a valid service account ID").
			Mark(ierr.ErrValidation)
	}
	existingUser, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existingUser.Type != types.UserTypeServiceAccount {
		return ierr.NewError("only service accounts can be deleted").
			WithHint("Deletion is supported for service accounts only").
			Mark(ierr.ErrValidation)
	}

	// Block archive if the service account has active (published, non-expired) API keys.
	// Service accounts are tenant-scoped, so check across all environments.
	now := clock.Now()
	tenantCtx := types.SetEnvironmentID(ctx, "")
	activeCount, err := s.secretRepo.Count(tenantCtx, &types.SecretFilter{
		QueryFilter: &types.QueryFilter{
			Status: lo.ToPtr(types.StatusPublished),
		},
		UserID:       &id,
		NotExpiredAt: &now,
	})
	if err != nil {
		return err
	}
	if activeCount > 0 {
		return ierr.NewError("service account has active API keys").
			WithHint("Revoke all API keys before archiving this service account").
			Mark(ierr.ErrValidation)
	}

	return s.userRepo.Delete(ctx, id)
}

func (s *userService) CreateSupportChatToken(ctx context.Context) (*dto.SupportChatTokenResponse, error) {
	if s.cfg == nil || s.cfg.ChatSupport.AppID == "" || s.cfg.ChatSupport.IdentitySecret == "" {
		return nil, ierr.NewError("chat support identity verification is not configured").
			WithHint("Set chat_support.app_id and chat_support.identity_secret").
			Mark(ierr.ErrInternal)
	}

	u, err := s.GetUserInfo(ctx)
	if err != nil {
		return nil, err
	}

	if u.Email == "" {
		return nil, ierr.NewError("user has no email").
			WithHint("Support chat identity verification requires a user with an email").
			Mark(ierr.ErrValidation)
	}

	secretBytes, err := hex.DecodeString(s.cfg.ChatSupport.IdentitySecret)
	if err != nil {

		return nil, ierr.WithError(err).
			WithHint("chat_support.identity_secret must be a hex string").
			Mark(ierr.ErrInternal)
	}

	mac := hmac.New(sha256.New, secretBytes)
	if _, err := mac.Write([]byte(u.Email)); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to hash the support chat email").
			Mark(ierr.ErrInternal)
	}

	return &dto.SupportChatTokenResponse{
		Token: hex.EncodeToString(mac.Sum(nil)),
	}, nil
}

// RemoveUser removes a human user (type=user) from their tenant. Service accounts
// are not supported here; use DeleteUser for those.
func (s *userService) RemoveUser(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("user ID is required").
			WithHint("Provide a valid user ID").
			Mark(ierr.ErrValidation)
	}

	if !types.IsSuperAdminUser(ctx) {
		return ierr.NewError("only super_admin can remove users").
			WithHint("Ask a tenant super_admin to remove this user").
			Mark(ierr.ErrPermissionDenied)
	}

	actorUserID := types.GetUserID(ctx)
	if id == actorUserID {
		return ierr.NewError("cannot remove yourself").
			WithHint("Ask another super_admin to remove you").
			Mark(ierr.ErrPermissionDenied)
	}

	existingUser, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}

	authTenantID := types.GetTenantID(ctx)
	if authTenantID == "" {
		return ierr.NewError("tenant ID is required").
			WithHint("Tenant ID is required in context").
			Mark(ierr.ErrValidation)
	}
	if existingUser.TenantID != authTenantID {
		return ierr.NewError("user not found").
			WithHint("User does not belong to your tenant").
			Mark(ierr.ErrNotFound)
	}

	if existingUser.Type != types.UserTypeUser {
		return ierr.NewError("only human users can be removed").
			WithHint("Use the service account delete API to remove a service account").
			Mark(ierr.ErrValidation)
	}

	if s.cfg == nil {
		return ierr.NewError("auth configuration missing").
			WithHint("User removal requires auth provider configuration").
			Mark(ierr.ErrValidation)
	}

	tenantID := existingUser.TenantID
	newProvider := s.newProvider
	if newProvider == nil {
		newProvider = authProvider.NewProvider
	}
	provider := newProvider(s.cfg)

	if existingUser.Status != types.StatusPublished {
		if _, err := s.secretRepo.RevokeByUserID(ctx, id); err != nil {
			return err
		}
		s.userRepo.DeleteCache(ctx, id)
		return s.removeProviderLogin(ctx, provider, actorUserID, id, tenantID)
	}

	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		if err := s.db.LockWithWait(ctx, postgres.LockRequest{Key: "user_removal:" + tenantID}); err != nil {
			return ierr.WithError(err).
				WithHint("Failed to acquire tenant lock for user removal").
				Mark(ierr.ErrInternal)
		}

		_, totalHumanUsers, err := s.userRepo.ListByFilter(ctx, &types.UserFilter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			Type:        lo.ToPtr(types.UserTypeUser),
		})
		if err != nil {
			return err
		}
		if totalHumanUsers <= 1 {
			return ierr.NewError("cannot remove the last user in the tenant").
				WithHint("At least one human user must remain in the tenant").
				Mark(ierr.ErrValidation)
		}

		if _, err := s.secretRepo.RevokeByUserID(ctx, id); err != nil {
			return err
		}

		return s.userRepo.Delete(ctx, id)
	})
	if err != nil {
		return err
	}

	return s.removeProviderLogin(ctx, provider, actorUserID, id, tenantID)
}

func (s *userService) removeProviderLogin(ctx context.Context, provider authProvider.Provider, actorUserID, id, tenantID string) error {
	if err := provider.RemoveUser(ctx, id); err != nil && !ierr.IsNotFound(err) {
		return ierr.WithError(err).
			WithHint("Failed to remove login for user " + id).
			Mark(ierr.ErrInternal)
	}

	s.logger.Info(ctx, "user removed from tenant",
		"actor_user_id", actorUserID,
		"target_user_id", id,
		"tenant_id", tenantID,
	)

	return nil
}
