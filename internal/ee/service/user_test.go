package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	cockroachErrors "github.com/cockroachdb/errors"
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
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"
	"golang.org/x/crypto/bcrypt"
)

type fakeRemoveProvider struct {
	authProvider.Provider
	errs  []error
	calls int
}

func (f *fakeRemoveProvider) RemoveUser(context.Context, string) error {
	err := f.errs[f.calls]
	f.calls++
	return err
}

type fakeInviteProvider struct {
	authProvider.Provider
	confirmed  bool
	confirmErr error
	sendErr    error
	invites    []authProvider.UserInviteRequest
	sentTo     []string
	sendCtxErr error
	removed    []string
}

func (f *fakeInviteProvider) UserInvite(_ context.Context, req authProvider.UserInviteRequest) (*authProvider.UserInviteResponse, error) {
	f.invites = append(f.invites, req)
	resp := &authProvider.UserInviteResponse{ID: "supabase-user-1"}
	if !req.EmailInvite {
		resp.Password = "generated-password"
	}
	return resp, nil
}

func (f *fakeInviteProvider) SendInvite(ctx context.Context, _ string, redirectTo string) error {
	f.sentTo = append(f.sentTo, redirectTo)
	f.sendCtxErr = ctx.Err()
	return f.sendErr
}

func (f *fakeInviteProvider) EmailConfirmed(context.Context, string) (bool, error) {
	return f.confirmed, f.confirmErr
}

func (f *fakeInviteProvider) RemoveUser(_ context.Context, userID string) error {
	f.removed = append(f.removed, userID)
	return nil
}

// commitLostDB runs the transaction body, then fails the commit as if its acknowledgement was lost.
type commitLostDB struct {
	postgres.IClient
}

func (d commitLostDB) WithTx(ctx context.Context, fn func(context.Context) error) error {
	if err := fn(ctx); err != nil {
		return err
	}
	return cockroachErrors.New("committing transaction: connection reset")
}

type UserServiceSuite struct {
	suite.Suite
	ctx         context.Context
	userService *userService
	userRepo    *testutil.InMemoryUserStore
	tenantRepo  *testutil.InMemoryTenantStore
	secretRepo  *testutil.InMemorySecretStore
}

func TestUserService(t *testing.T) {
	suite.Run(t, new(UserServiceSuite))
}

func (s *UserServiceSuite) SetupTest() {
	s.ctx = testutil.SetupContext()
	s.userRepo = testutil.NewInMemoryUserStore()
	s.tenantRepo = testutil.NewInMemoryTenantStore()
	s.secretRepo = testutil.NewInMemorySecretStore()
	s.userService = &userService{
		userRepo:        s.userRepo,
		tenantRepo:      s.tenantRepo,
		secretRepo:      s.secretRepo,
		db:              testutil.NewMockPostgresClient(nil),
		rbacService:     nil,
		settingsService: nil,
	}

	s.tenantRepo.Create(s.ctx, &tenant.Tenant{
		ID:   types.DefaultTenantID,
		Name: "Test Tenant",
	})
}

func (s *UserServiceSuite) TestGetUserInfo() {
	testCases := []struct {
		name          string
		setup         func(ctx context.Context)
		contextUserID string
		expectedError bool
		expectedID    string
	}{
		{
			name: "user_found",
			setup: func(ctx context.Context) {
				_ = s.userRepo.Create(ctx, &user.User{
					ID:        "user-1",
					Email:     "test@example.com",
					BaseModel: types.GetDefaultBaseModel(ctx),
				})
			},
			contextUserID: "user-1",
			expectedError: false,
			expectedID:    "user-1",
		},
		{
			name:          "user_not_found",
			setup:         nil,
			contextUserID: "nonexistent-id",
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.userRepo = testutil.NewInMemoryUserStore()
			s.userService = &userService{
				userRepo:    s.userRepo,
				tenantRepo:  s.tenantRepo,
				rbacService: nil,
			}

			ctx := testutil.SetupContext()
			ctx = context.WithValue(ctx, types.CtxUserID, tc.contextUserID)

			if tc.setup != nil {
				tc.setup(ctx)
			}

			resp, err := s.userService.GetUserInfo(ctx)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(tc.expectedID, resp.ID)
			}
		})
	}
}

func (s *UserServiceSuite) TestCreateUser_TableDriven() {
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "test-actor")
	// The caller can only grant access it holds, so these cases act as a super_admin.
	ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	rbacSvc, err := rbac.NewRBACService(&config.Configuration{
		RBAC: config.RBACConfig{RolesConfigPath: "../../config/rbac/roles.json"},
	})
	s.Require().NoError(err)

	tests := []struct {
		name        string
		req         dto.CreateUserRequest
		setup       func() *userService
		wantErr     bool
		errContains string
	}{
		{
			name: "type_user_without_supabase_returns_error",
			req:  dto.CreateUserRequest{Type: types.UserTypeUser, Email: "u@example.com"},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     nil,
					settingsService: nil,
				}
			},
			wantErr:     true,
			errContains: "settings service not configured",
		},
		{
			name: "type_service_account_without_rbac_returns_error",
			req:  dto.CreateUserRequest{Type: types.UserTypeServiceAccount, Roles: []string{"event_ingestor"}},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     nil,
					settingsService: nil,
				}
			},
			wantErr:     true,
			errContains: "RBAC not configured",
		},
		{
			name: "invalid_user_type_returns_error",
			req:  dto.CreateUserRequest{Type: types.UserType("invalid"), Email: "u@example.com"},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     nil,
					settingsService: nil,
				}
			},
			wantErr:     true,
			errContains: "invalid",
		},
		{
			name: "invalid_redirect_to_returns_error",
			req:  dto.CreateUserRequest{Type: types.UserTypeUser, Email: "u@example.com", RedirectTo: "not-a-url"},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     nil,
					settingsService: nil,
				}
			},
			wantErr:     true,
			errContains: "RedirectTo",
		},
	}

	{
		tests = append(tests, struct {
			name        string
			req         dto.CreateUserRequest
			setup       func() *userService
			wantErr     bool
			errContains string
		}{
			name: "type_service_account_success",
			req:  dto.CreateUserRequest{Type: types.UserTypeServiceAccount, Roles: []string{"event_ingestor"}},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     rbacSvc,
					settingsService: nil,
				}
			},
			wantErr:     false,
			errContains: "",
		})

		tests = append(tests, struct {
			name        string
			req         dto.CreateUserRequest
			setup       func() *userService
			wantErr     bool
			errContains string
		}{
			name: "type_service_account_with_all_reader_success",
			req:  dto.CreateUserRequest{Type: types.UserTypeServiceAccount, Roles: []string{types.RoleAllReader.String()}},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     rbacSvc,
					settingsService: nil,
				}
			},
			wantErr:     false,
			errContains: "",
		})

		tests = append(tests, struct {
			name        string
			req         dto.CreateUserRequest
			setup       func() *userService
			wantErr     bool
			errContains string
		}{
			name: "type_service_account_with_writer_role_rejected",
			req:  dto.CreateUserRequest{Type: types.UserTypeServiceAccount, Roles: []string{types.RoleAllWriter.String()}},
			setup: func() *userService {
				return &userService{
					userRepo:        s.userRepo,
					tenantRepo:      s.tenantRepo,
					rbacService:     rbacSvc,
					settingsService: nil,
				}
			},
			wantErr:     true,
			errContains: "not assignable to this user type",
		})
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.userRepo = testutil.NewInMemoryUserStore()
			s.tenantRepo = testutil.NewInMemoryTenantStore()
			_ = s.tenantRepo.Create(ctx, &tenant.Tenant{ID: types.DefaultTenantID, Name: "Test Tenant"})
			svc := tt.setup()

			resp, err := svc.CreateUser(ctx, &tt.req)

			if tt.wantErr {
				s.Error(err)
				s.Nil(resp)
				if tt.errContains != "" {
					s.Contains(err.Error(), tt.errContains)
				}
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.NotNil(resp.UserResponse)
				s.Equal(tt.req.Type, resp.UserResponse.Type)
			}
		})
	}
}

// Creating a principal is a way to hand out access, so it must not become a
// route around the caller's own limits: a reader minting a write-scoped service
// account would be a straightforward privilege escalation.
func (s *UserServiceSuite) TestCreateUser_CannotGrantBeyondCallerAccess() {
	rbacSvc, err := rbac.NewRBACService(&config.Configuration{
		RBAC: config.RBACConfig{RolesConfigPath: "../../config/rbac/roles.json"},
	})
	s.Require().NoError(err)

	testCases := []struct {
		name        string
		callerRoles []string
		saRoles     []string
		wantErr     bool
	}{
		{
			name:        "super_admin can create a write-scoped service account",
			callerRoles: []string{types.RoleSuperAdmin.String()},
			saRoles:     []string{types.RoleEventIngestor.String()},
		},
		{
			name:        "writer can create a write-scoped service account",
			callerRoles: []string{types.RoleAllWriter.String()},
			saRoles:     []string{types.RoleEventIngestor.String()},
		},
		{
			name:        "reader can create a read-only service account",
			callerRoles: []string{types.RoleAllReader.String()},
			saRoles:     []string{types.RoleAllReader.String()},
		},
		{
			name:        "reader cannot create a write-scoped service account",
			callerRoles: []string{types.RoleAllReader.String()},
			saRoles:     []string{types.RoleEventIngestor.String()},
			wantErr:     true,
		},
		{
			name:        "writer cannot create a super_admin service account",
			callerRoles: []string{types.RoleAllWriter.String()},
			saRoles:     []string{types.RoleSuperAdmin.String()},
			wantErr:     true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			ctx := testutil.SetupContext()
			ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
			ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
			ctx = context.WithValue(ctx, types.CtxRoles, tc.callerRoles)

			userRepo := testutil.NewInMemoryUserStore()
			tenantRepo := testutil.NewInMemoryTenantStore()
			_ = tenantRepo.Create(ctx, &tenant.Tenant{ID: types.DefaultTenantID, Name: "Test Tenant"})

			svc := &userService{userRepo: userRepo, tenantRepo: tenantRepo, rbacService: rbacSvc}

			resp, err := svc.CreateUser(ctx, &dto.CreateUserRequest{
				Type:  types.UserTypeServiceAccount,
				Name:  "sa",
				Roles: tc.saRoles,
			})

			if tc.wantErr {
				s.Error(err)
				s.Nil(resp)
				s.Contains(err.Error(), "exceeds your own access")
			} else {
				s.NoError(err)
				s.Require().NotNil(resp)
				s.Equal(tc.saRoles, resp.Roles)
			}
		})
	}
}

// An invited user must land on a role rather than on no roles at all: with the
// empty-role-set fallback gone, a user created without roles would be refused
// every request.
func (s *UserServiceSuite) TestInviteUser_RoleAssignment() {
	rbacSvc, err := rbac.NewRBACService(&config.Configuration{
		RBAC: config.RBACConfig{RolesConfigPath: "../../config/rbac/roles.json"},
	})
	s.Require().NoError(err)

	testCases := []struct {
		name        string
		reqRoles    []string
		wantRoles   []string
		wantErr     bool
		errContains string
	}{
		{
			name:      "no roles requested defaults to super_admin",
			reqRoles:  nil,
			wantRoles: []string{types.RoleSuperAdmin.String()},
		},
		{
			name:      "empty roles requested defaults to super_admin",
			reqRoles:  []string{},
			wantRoles: []string{types.RoleSuperAdmin.String()},
		},
		{
			name:      "requested roles are honoured",
			reqRoles:  []string{types.RoleAllWriter.String()},
			wantRoles: []string{types.RoleAllWriter.String()},
		},
		{
			name:        "undefined role is rejected",
			reqRoles:    []string{"nonexistent"},
			wantErr:     true,
			errContains: "invalid role",
		},
		{
			name:        "super_admin cannot be combined with another role",
			reqRoles:    []string{types.RoleSuperAdmin.String(), types.RoleAllReader.String()},
			wantErr:     true,
			errContains: "super admin role need not be combined",
		},
		{
			name:        "a service account scope cannot be given to a person",
			reqRoles:    []string{types.RoleEventIngestor.String()},
			wantErr:     true,
			errContains: "not assignable to this user type",
		},
	}

	// Admitting someone to the tenant is restricted to super_admins, so a
	// writer is refused even when the invitee would only be a reader.
	s.Run("only a super_admin can invite", func() {
		for _, callerRoles := range [][]string{
			{types.RoleAllWriter.String()},
			{types.RoleAllReader.String()},
			{},
		} {
			ctx := testutil.SetupContext()
			ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
			ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
			ctx = context.WithValue(ctx, types.CtxRoles, callerRoles)

			tenantRepo := testutil.NewInMemoryTenantStore()
			_ = tenantRepo.Create(ctx, &tenant.Tenant{ID: types.DefaultTenantID, Name: "Test Tenant"})
			authRepo := testutil.NewInMemoryAuthRepository()

			svc := &userService{
				userRepo:    testutil.NewInMemoryUserStore(),
				tenantRepo:  tenantRepo,
				authRepo:    authRepo,
				rbacService: rbacSvc,
			}

			created, _, err := svc.InviteUser(ctx, &dto.CreateUserRequest{
				Type:  types.UserTypeUser,
				Email: "invitee@example.com",
				Roles: []string{types.RoleAllReader.String()},
			}, "actor-1")

			s.Error(err, "caller %v must not be able to invite", callerRoles)
			s.Nil(created)
			s.Contains(err.Error(), "only super_admin users can invite users")
			s.Zero(authRepo.Count(), "a refused invite must not leave auth material behind")
		}
	})

	s.Run("service account with super_admin role cannot invite", func() {
		ctx := testutil.SetupContext()
		ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
		ctx = context.WithValue(ctx, types.CtxUserID, "sa-1")
		ctx = context.WithValue(ctx, types.CtxUserType, string(types.UserTypeServiceAccount))
		ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

		tenantRepo := testutil.NewInMemoryTenantStore()
		_ = tenantRepo.Create(ctx, &tenant.Tenant{ID: types.DefaultTenantID, Name: "Test Tenant"})
		authRepo := testutil.NewInMemoryAuthRepository()

		svc := &userService{
			userRepo:    testutil.NewInMemoryUserStore(),
			tenantRepo:  tenantRepo,
			authRepo:    authRepo,
			rbacService: rbacSvc,
		}

		created, _, err := svc.InviteUser(ctx, &dto.CreateUserRequest{
			Type:  types.UserTypeUser,
			Email: "invitee@example.com",
			Roles: []string{types.RoleAllReader.String()},
		}, "sa-1")

		s.Require().Error(err)
		s.Nil(created)
		s.True(ierr.IsPermissionDenied(err))
		s.Zero(authRepo.Count())
	})

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			ctx := testutil.SetupContext()
			ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
			ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
			// The caller can only grant access it holds, so the inviter is a super_admin.
			ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

			userRepo := testutil.NewInMemoryUserStore()
			tenantRepo := testutil.NewInMemoryTenantStore()
			_ = tenantRepo.Create(ctx, &tenant.Tenant{ID: types.DefaultTenantID, Name: "Test Tenant"})

			authRepo := testutil.NewInMemoryAuthRepository()
			svc := &userService{
				userRepo:    userRepo,
				tenantRepo:  tenantRepo,
				authRepo:    authRepo,
				rbacService: rbacSvc,
				cfg: &config.Configuration{
					Auth: config.AuthConfig{
						Provider: types.AuthProviderFlexprice,
						Secret:   "test-secret-key-32-bytes-minimum!",
					},
				},
				settingsService: &settingsService{
					ServiceParams: ServiceParams{SettingsRepo: testutil.NewInMemorySettingsStore()},
				},
			}

			created, password, err := svc.InviteUser(ctx, &dto.CreateUserRequest{
				Type:  types.UserTypeUser,
				Email: "invitee@example.com",
				Roles: tc.reqRoles,
			}, "actor-1")

			if tc.wantErr {
				s.Error(err)
				s.Nil(created)
				s.Contains(err.Error(), tc.errContains)

				// A rejected role must fail before anything is provisioned,
				// otherwise an auth record is left behind holding the invitee's
				// identity with no user attached to it.
				s.Zero(authRepo.Count(), "a rejected role must not leave auth material behind")
				return
			}

			s.NoError(err)
			s.Require().NotNil(created)
			s.Equal(tc.wantRoles, created.Roles)
			s.Equal(types.UserTypeUser, created.Type)
			s.NotNil(password)

			// The role must be on the persisted record, not just the returned struct.
			stored, err := userRepo.GetByID(ctx, created.ID)
			s.NoError(err)
			s.Equal(tc.wantRoles, stored.Roles)
		})
	}
}

func (s *UserServiceSuite) TestInviteUser_EmailInvite() {
	const redirectTo = "https://app.example/accept-invite"

	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
	ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	newMember := func(id, email string) *user.User {
		baseModel := types.GetDefaultBaseModel(ctx)
		baseModel.TenantID = types.DefaultTenantID
		return &user.User{ID: id, Email: email, Type: types.UserTypeUser, Roles: []string{types.RoleSuperAdmin.String()}, BaseModel: baseModel}
	}

	newService := func(fake *fakeInviteProvider, members ...*user.User) (*userService, *testutil.InMemoryUserStore) {
		userRepo := testutil.NewInMemoryUserStore()
		_ = userRepo.Create(ctx, newMember("actor-1", "actor@example.com"))
		for _, member := range members {
			_ = userRepo.Create(ctx, member)
		}
		return &userService{
			userRepo:   userRepo,
			tenantRepo: s.tenantRepo,
			db:         testutil.NewMockPostgresClient(testLogger(s.T())),
			cfg:        &config.Configuration{},
			logger:     testLogger(s.T()),
			settingsService: &settingsService{
				ServiceParams: ServiceParams{SettingsRepo: testutil.NewInMemorySettingsStore()},
			},
			newProvider: func(*config.Configuration) authProvider.Provider { return fake },
		}, userRepo
	}

	invite := func(svc *userService, ctx context.Context, email, redirect string) (*user.User, *string, error) {
		return svc.InviteUser(ctx, &dto.CreateUserRequest{Type: types.UserTypeUser, Email: email, RedirectTo: redirect}, "actor-1")
	}

	s.Run("emails a new invite", func() {
		fake := &fakeInviteProvider{}
		svc, userRepo := newService(fake)

		created, password, err := invite(svc, ctx, "sam@acme.com", redirectTo)

		s.Require().NoError(err)
		s.Require().Len(fake.invites, 1)
		s.True(fake.invites[0].EmailInvite)
		s.Equal("Test Tenant", fake.invites[0].TenantName)
		s.Equal("actor@example.com", fake.invites[0].InvitedBy)
		s.Equal([]string{redirectTo}, fake.sentTo)
		s.Empty(*password)

		saved, err := userRepo.GetByID(ctx, "supabase-user-1")
		s.Require().NoError(err)
		s.Equal(created.ID, saved.ID)
		s.Equal("sam@acme.com", saved.Email)
		s.Equal([]string{types.RoleSuperAdmin.String()}, saved.Roles)
	})

	s.Run("failed email removes the provider account", func() {
		fake := &fakeInviteProvider{sendErr: ierr.NewError("smtp down").Mark(ierr.ErrSystem)}
		svc, _ := newService(fake)

		created, _, err := invite(svc, ctx, "sam@acme.com", redirectTo)

		s.Error(err)
		s.Nil(created)
		s.Equal([]string{"supabase-user-1"}, fake.removed)
	})

	s.Run("a lost commit acknowledgement keeps the saved invite", func() {
		fake := &fakeInviteProvider{}
		svc, userRepo := newService(fake)
		svc.db = commitLostDB{IClient: testutil.NewMockPostgresClient(testLogger(s.T()))}

		created, _, err := invite(svc, ctx, "sam@acme.com", redirectTo)

		s.Require().NoError(err)
		s.Equal("supabase-user-1", created.ID)
		s.Equal([]string{redirectTo}, fake.sentTo)
		s.Empty(fake.removed, "the account must stay while the member row exists")
		_, err = userRepo.GetByID(ctx, "supabase-user-1")
		s.NoError(err)
	})

	s.Run("a cancelled request still finishes the invite", func() {
		fake := &fakeInviteProvider{}
		svc, _ := newService(fake)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()

		_, _, err := invite(svc, cancelled, "sam@acme.com", redirectTo)

		s.Require().NoError(err)
		s.Equal([]string{redirectTo}, fake.sentTo)
		s.NoError(fake.sendCtxErr)
	})

	s.Run("re-invites a member who has not joined, even at the user limit", func() {
		fake := &fakeInviteProvider{}
		members := []*user.User{newMember("sam-1", "sam@acme.com")}
		for i := 0; i < 8; i++ {
			members = append(members, newMember("member-"+string(rune('a'+i)), "member"+string(rune('a'+i))+"@acme.com"))
		}
		svc, _ := newService(fake, members...)

		existing, password, err := invite(svc, ctx, "Sam@Acme.com", redirectTo)

		s.Require().NoError(err)
		s.Equal("sam-1", existing.ID)
		s.Empty(*password)
		s.Empty(fake.invites, "a re-invite must not create another account")
		s.Equal([]string{redirectTo}, fake.sentTo)
	})

	s.Run("refuses a member who joined", func() {
		fake := &fakeInviteProvider{confirmed: true}
		svc, _ := newService(fake, newMember("sam-1", "sam@acme.com"))

		existing, _, err := invite(svc, ctx, "sam@acme.com", redirectTo)

		s.Error(err)
		s.Nil(existing)
		s.True(ierr.IsAlreadyExists(err))
		s.Contains(err.Error(), "user already joined")
		s.Contains(cockroachErrors.FlattenHints(err), "They can reset their password from the sign-in page")
		s.Empty(fake.sentTo)
	})

	s.Run("refuses a member who signs in with SSO", func() {
		fake := &fakeInviteProvider{confirmErr: ierr.NewError("no account").Mark(ierr.ErrNotFound)}
		svc, _ := newService(fake, newMember("user_01sso", "sam@acme.com"))

		existing, _, err := invite(svc, ctx, "sam@acme.com", redirectTo)

		s.Nil(existing)
		s.True(ierr.IsAlreadyExists(err))
		s.Equal("sam@acme.com is already a member of this workspace.", cockroachErrors.FlattenHints(err))
		s.Empty(fake.sentTo)
	})

	s.Run("a provider outage is not read as already a member", func() {
		fake := &fakeInviteProvider{confirmErr: ierr.NewError("supabase down").Mark(ierr.ErrSystem)}
		svc, _ := newService(fake, newMember("sam-1", "sam@acme.com"))

		_, _, err := invite(svc, ctx, "sam@acme.com", redirectTo)

		s.True(ierr.IsSystem(err))
		s.False(ierr.IsAlreadyExists(err))
		s.Empty(fake.sentTo)
	})

	s.Run("without redirect_to the password invite is unchanged", func() {
		fake := &fakeInviteProvider{}
		svc, _ := newService(fake)

		_, password, err := invite(svc, ctx, "sam@acme.com", "")

		s.Require().NoError(err)
		s.Require().Len(fake.invites, 1)
		s.False(fake.invites[0].EmailInvite)
		s.Empty(fake.sentTo)
		s.Equal("generated-password", *password)
	})

	s.Run("without redirect_to an existing member is still refused", func() {
		fake := &fakeInviteProvider{}
		svc, _ := newService(fake, newMember("sam-1", "sam@acme.com"))

		_, _, err := invite(svc, ctx, "sam@acme.com", "")

		s.Error(err)
		s.Contains(err.Error(), "email already in use")
		s.Empty(fake.sentTo)
	})
}

func (s *UserServiceSuite) TestCreateUser_FlexpriceReturnsInviteLink() {
	rbacSvc, err := rbac.NewRBACService(&config.Configuration{
		RBAC: config.RBACConfig{RolesConfigPath: "../../config/rbac/roles.json"},
	})
	s.Require().NoError(err)

	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
	ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	tenantRepo := testutil.NewInMemoryTenantStore()
	_ = tenantRepo.Create(ctx, &tenant.Tenant{ID: types.DefaultTenantID, Name: "Test Tenant"})
	secret := "test-secret-key-32-bytes-minimum!"
	authRepo := testutil.NewInMemoryAuthRepository()
	svc := &userService{
		userRepo:    testutil.NewInMemoryUserStore(),
		tenantRepo:  tenantRepo,
		authRepo:    authRepo,
		rbacService: rbacSvc,
		cfg: &config.Configuration{
			Auth: config.AuthConfig{Provider: types.AuthProviderFlexprice, Secret: secret},
		},
		settingsService: &settingsService{
			ServiceParams: ServiceParams{SettingsRepo: testutil.NewInMemorySettingsStore()},
		},
	}

	resp, err := svc.CreateUser(ctx, &dto.CreateUserRequest{
		Type:  types.UserTypeUser,
		Email: "invitee@example.com",
		Roles: []string{types.RoleAllReader.String()},
	})

	s.Require().NoError(err)
	s.Empty(resp.Password)
	s.Zero(authRepo.Count(), "the invitee must not have a password until they set one")
	s.Require().NotNil(resp.InviteExpiresAt)
	s.WithinDuration(time.Now().Add(7*24*time.Hour), *resp.InviteExpiresAt, 5*time.Second)

	signer, err := authProvider.NewPasswordLinkSigner(secret)
	s.Require().NoError(err)
	claims, err := signer.Verify(resp.InviteToken, "", time.Now())
	s.Require().NoError(err)
	s.Equal(resp.ID, claims.UserID)
	s.Equal(types.DefaultTenantID, claims.TenantID)
	s.Equal(authProvider.PasswordLinkPurposeInvite, claims.Purpose)
}

func (s *UserServiceSuite) TestCreatePasswordLink() {
	const secret = "test-secret-key-32-bytes-minimum!"
	const storedHash = "stored-bcrypt-hash"
	flexpriceCfg := &config.Configuration{
		Auth: config.AuthConfig{Provider: types.AuthProviderFlexprice, Secret: secret},
	}
	supabaseCfg := &config.Configuration{
		Auth: config.AuthConfig{Provider: types.AuthProviderSupabase, Secret: secret},
	}
	superAdmin := []string{types.RoleSuperAdmin.String()}

	tests := []struct {
		name        string
		callerRoles []string
		viaAPIKey   bool
		cfg         *config.Configuration
		targetID    string
		wantErr     func(error) bool
		wantPurpose authProvider.PasswordLinkPurpose
		wantTTL     time.Duration
		wantHash    string
	}{
		{
			name:        "member with a password gets a reset link",
			callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "user_with_password",
			wantPurpose: authProvider.PasswordLinkPurposeReset, wantTTL: 24 * time.Hour, wantHash: storedHash,
		},
		{
			name:        "member who never set a password gets an invite link",
			callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "user_invited",
			wantPurpose: authProvider.PasswordLinkPurposeInvite, wantTTL: 7 * 24 * time.Hour, wantHash: "",
		},
		{
			name:        "caller is not a super_admin",
			callerRoles: []string{types.RoleAllWriter.String()}, cfg: flexpriceCfg, targetID: "user_with_password",
			wantErr: ierr.IsPermissionDenied,
		},
		{
			name:        "request made with a super_admin's API key",
			callerRoles: superAdmin, viaAPIKey: true, cfg: flexpriceCfg, targetID: "user_with_password",
			wantErr: ierr.IsPermissionDenied,
		},
		{
			name:        "Supabase deployment",
			callerRoles: superAdmin, cfg: supabaseCfg, targetID: "user_with_password",
			wantErr: ierr.IsValidation,
		},
		{name: "empty id", callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "", wantErr: ierr.IsValidation},
		{name: "unknown user", callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "user_missing", wantErr: ierr.IsNotFound},
		{name: "user in another tenant", callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "user_other_tenant", wantErr: ierr.IsNotFound},
		{name: "service account", callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "sa_1", wantErr: ierr.IsValidation},
		{name: "removed user", callerRoles: superAdmin, cfg: flexpriceCfg, targetID: "user_removed", wantErr: ierr.IsValidation},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			ctx := testutil.SetupContext()
			ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
			ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
			ctx = context.WithValue(ctx, types.CtxRoles, tc.callerRoles)
			actor, source := types.Actor{Type: types.ActorTypeUser, ID: "actor-1"}, types.SourceDashboard
			if tc.viaAPIKey {
				actor, source = types.Actor{Type: types.ActorTypeAPIKey, ID: "secret-1"}, types.SourceAPI
			}
			ctx = types.SetActor(ctx, actor, source)

			userRepo := testutil.NewInMemoryUserStore()
			seed := func(id string, userType types.UserType, status types.Status, tenantID string) {
				u := &user.User{ID: id, Email: id + "@example.com", Type: userType, BaseModel: types.GetDefaultBaseModel(ctx)}
				u.Status = status
				u.TenantID = tenantID
				s.Require().NoError(userRepo.Create(ctx, u))
			}
			seed("user_with_password", types.UserTypeUser, types.StatusPublished, types.DefaultTenantID)
			seed("user_invited", types.UserTypeUser, types.StatusPublished, types.DefaultTenantID)
			seed("user_other_tenant", types.UserTypeUser, types.StatusPublished, "tenant_other")
			seed("sa_1", types.UserTypeServiceAccount, types.StatusPublished, types.DefaultTenantID)
			seed("user_removed", types.UserTypeUser, types.StatusArchived, types.DefaultTenantID)

			authRepo := testutil.NewInMemoryAuthRepository()
			s.Require().NoError(authRepo.CreateAuth(ctx, domainAuth.NewAuth("user_with_password", types.AuthProviderFlexprice, storedHash)))

			svc := &userService{userRepo: userRepo, authRepo: authRepo, cfg: tc.cfg, logger: testLogger(s.T())}

			link, err := svc.CreatePasswordLink(ctx, tc.targetID)

			if tc.wantErr != nil {
				s.Nil(link)
				s.True(tc.wantErr(err), "unexpected error: %v", err)
				return
			}
			s.Require().NoError(err)
			s.Equal(string(tc.wantPurpose), link.Purpose)
			s.WithinDuration(time.Now().Add(tc.wantTTL), link.ExpiresAt, 5*time.Second)

			signer, err := authProvider.NewPasswordLinkSigner(secret)
			s.Require().NoError(err)
			claims, err := signer.Verify(link.Token, tc.wantHash, time.Now())
			s.Require().NoError(err, "the link must be bound to the member's current password state")
			s.Equal(tc.targetID, claims.UserID)
			s.Equal(types.DefaultTenantID, claims.TenantID)
		})
	}
}

func (s *UserServiceSuite) TestChangePassword() {
	const secret = "test-secret-key-32-bytes-minimum!"
	flexpriceCfg := &config.Configuration{
		Auth: config.AuthConfig{Provider: types.AuthProviderFlexprice, Secret: secret},
	}
	supabaseCfg := &config.Configuration{
		Auth: config.AuthConfig{Provider: types.AuthProviderSupabase, Secret: secret},
	}
	asUser := func(userID string, source types.Source) context.Context {
		ctx := context.WithValue(testutil.SetupContext(), types.CtxUserID, userID)
		return types.SetActor(ctx, types.Actor{Type: types.ActorTypeUser, ID: userID}, source)
	}

	newService := func(cfg *config.Configuration) (*userService, *testutil.InMemoryAuthRepository, string) {
		authRepo := testutil.NewInMemoryAuthRepository()
		oldHash, err := authProvider.HashPassword("old-password-1")
		s.Require().NoError(err)
		s.Require().NoError(authRepo.CreateAuth(testutil.SetupContext(), domainAuth.NewAuth("user_member", types.AuthProviderFlexprice, oldHash)))
		return &userService{
			authRepo: authRepo,
			db:       testutil.NewMockPostgresClient(nil),
			cfg:      cfg,
			logger:   testLogger(s.T()),
		}, authRepo, oldHash
	}

	s.Run("a logged-in user sets a new password without the current one", func() {
		svc, authRepo, oldHash := newService(flexpriceCfg)
		signer, err := authProvider.NewPasswordLinkSigner(secret)
		s.Require().NoError(err)
		openLink, err := signer.Sign(authProvider.PasswordLinkClaims{
			UserID: "user_member", TenantID: types.DefaultTenantID,
			Purpose: authProvider.PasswordLinkPurposeReset, ExpiresAt: time.Now().Add(time.Hour).Unix(),
		}, oldHash)
		s.Require().NoError(err)

		err = svc.ChangePassword(asUser("user_member", types.SourceDashboard), &dto.ChangePasswordRequest{Password: "new-password-2"})

		s.Require().NoError(err)
		stored, err := authRepo.GetAuthByUserID(testutil.SetupContext(), "user_member")
		s.Require().NoError(err)
		s.NoError(bcrypt.CompareHashAndPassword([]byte(stored.Token), []byte("new-password-2")))
		s.Error(bcrypt.CompareHashAndPassword([]byte(stored.Token), []byte("old-password-1")))
		_, err = signer.Verify(openLink, stored.Token, time.Now())
		s.True(ierr.IsNotFound(err), "an open reset link must stop working once the password changes")
	})

	refused := []struct {
		name     string
		ctx      context.Context
		cfg      *config.Configuration
		password string
		wantErr  func(error) bool
	}{
		{name: "request made with an API key", ctx: asUser("user_member", types.SourceAPI), cfg: flexpriceCfg, password: "new-password-2", wantErr: ierr.IsPermissionDenied},
		{name: "no signed-in user", ctx: testutil.SetupContext(), cfg: flexpriceCfg, password: "new-password-2", wantErr: ierr.IsPermissionDenied},
		{name: "shorter than 8 characters", ctx: asUser("user_member", types.SourceDashboard), cfg: flexpriceCfg, password: "short12", wantErr: ierr.IsValidation},
		{name: "longer than 72 bytes", ctx: asUser("user_member", types.SourceDashboard), cfg: flexpriceCfg, password: strings.Repeat("a", 73), wantErr: ierr.IsValidation},
		{name: "account without a password, such as an SSO user", ctx: asUser("user_sso", types.SourceDashboard), cfg: flexpriceCfg, password: "new-password-2", wantErr: ierr.IsValidation},
		{name: "Supabase deployment", ctx: asUser("user_member", types.SourceDashboard), cfg: supabaseCfg, password: "new-password-2", wantErr: ierr.IsValidation},
	}
	for _, tc := range refused {
		s.Run(tc.name, func() {
			svc, authRepo, oldHash := newService(tc.cfg)

			err := svc.ChangePassword(tc.ctx, &dto.ChangePasswordRequest{Password: tc.password})

			s.True(tc.wantErr(err), "unexpected error: %v", err)
			stored, getErr := authRepo.GetAuthByUserID(testutil.SetupContext(), "user_member")
			s.Require().NoError(getErr)
			s.Equal(oldHash, stored.Token, "a refused change must leave the password as it was")
		})
	}
}

// otherTenantUserRepo returns another tenant's copy of a user, as a repository that
// skipped its tenant filter would.
type otherTenantUserRepo struct{ user.Repository }

func (r otherTenantUserRepo) GetByID(ctx context.Context, id string) (*user.User, error) {
	found, err := r.Repository.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	other := *found
	other.TenantID = "tenant_other"
	return &other, nil
}

func (s *UserServiceSuite) TestCreatePasswordLink_Failures() {
	const secret = "test-secret-key-32-bytes-minimum!"
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
	ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})
	ctx = types.SetActor(ctx, types.Actor{Type: types.ActorTypeUser, ID: "actor-1"}, types.SourceDashboard)

	tests := []struct {
		name    string
		secret  string
		inject  func(svc *userService)
		wantErr func(error) bool
	}{
		{name: "password lookup fails", secret: secret, inject: func(svc *userService) { svc.authRepo = failingAuthRepo{svc.authRepo} }, wantErr: ierr.IsDatabase},
		{name: "auth secret is not set", secret: "", inject: func(*userService) {}, wantErr: ierr.IsSystem},
		{name: "repository returns another tenant's user", secret: secret, inject: func(svc *userService) { svc.userRepo = otherTenantUserRepo{svc.userRepo} }, wantErr: ierr.IsNotFound},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			userRepo := testutil.NewInMemoryUserStore()
			member := &user.User{ID: "user_member", Email: "user_member@example.com", Type: types.UserTypeUser, BaseModel: types.GetDefaultBaseModel(ctx)}
			member.Status = types.StatusPublished
			s.Require().NoError(userRepo.Create(ctx, member))
			svc := &userService{
				userRepo: userRepo,
				authRepo: testutil.NewInMemoryAuthRepository(),
				cfg:      &config.Configuration{Auth: config.AuthConfig{Provider: types.AuthProviderFlexprice, Secret: tc.secret}},
				logger:   testLogger(s.T()),
			}
			tc.inject(svc)

			link, err := svc.CreatePasswordLink(ctx, "user_member")

			s.Nil(link)
			s.True(tc.wantErr(err), "unexpected error: %v", err)
		})
	}
}

func (s *UserServiceSuite) TestChangePassword_Failures() {
	const storedHash = "stored-bcrypt-hash"
	ctx := types.SetActor(context.WithValue(testutil.SetupContext(), types.CtxUserID, "user_member"),
		types.Actor{Type: types.ActorTypeUser, ID: "user_member"}, types.SourceDashboard)

	tests := []struct {
		name    string
		inject  func(svc *userService)
		wantErr func(error) bool
	}{
		{name: "password lookup fails", inject: func(svc *userService) { svc.authRepo = failingAuthRepo{svc.authRepo} }, wantErr: ierr.IsDatabase},
		{name: "lock cannot be taken", inject: func(svc *userService) { svc.db = failingLockDB{svc.db} }, wantErr: ierr.IsInternal},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			authRepo := testutil.NewInMemoryAuthRepository()
			s.Require().NoError(authRepo.CreateAuth(ctx, domainAuth.NewAuth("user_member", types.AuthProviderFlexprice, storedHash)))
			svc := &userService{
				authRepo: authRepo,
				db:       testutil.NewMockPostgresClient(nil),
				cfg:      &config.Configuration{Auth: config.AuthConfig{Provider: types.AuthProviderFlexprice, Secret: "test-secret-key-32-bytes-minimum!"}},
				logger:   testLogger(s.T()),
			}
			tc.inject(svc)

			err := svc.ChangePassword(ctx, &dto.ChangePasswordRequest{Password: "new-password-2"})

			s.True(tc.wantErr(err), "unexpected error: %v", err)
			stored, getErr := authRepo.GetAuthByUserID(ctx, "user_member")
			s.Require().NoError(getErr)
			s.Equal(storedHash, stored.Token, "a failed change must leave the password as it was")
		})
	}
}

func (s *UserServiceSuite) TestUpdateUser_MetadataMerge() {
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "user-1")

	baseModel := types.GetDefaultBaseModel(ctx)
	baseModel.TenantID = types.DefaultTenantID
	baseModel.CreatedBy = "seed-user"
	baseModel.UpdatedBy = "seed-user"

	err := s.userRepo.Create(ctx, &user.User{
		ID:        "user-1",
		Email:     "test@example.com",
		Type:      types.UserTypeUser,
		Roles:     []string{},
		Metadata:  map[string]string{"region": "us", "plan": "basic"},
		BaseModel: baseModel,
	})
	s.NoError(err)

	resp, err := s.userService.UpdateUser(ctx, &dto.UpdateUserRequest{
		Metadata: map[string]string{"plan": "pro", "team": "growth"},
	})

	s.NoError(err)
	s.NotNil(resp)
	s.NotNil(resp.UserResponse)
	s.Equal("user-1", resp.ID)
	s.Equal("us", resp.Metadata["region"])
	s.Equal("pro", resp.Metadata["plan"])
	s.Equal("growth", resp.Metadata["team"])
}

func (s *UserServiceSuite) TestUpdateServiceAccount() {
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")

	baseModel := types.GetDefaultBaseModel(ctx)
	baseModel.TenantID = types.DefaultTenantID

	seedSA := func() {
		s.userRepo = testutil.NewInMemoryUserStore()
		s.secretRepo = testutil.NewInMemorySecretStore()
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "sa-1",
			Name:      "old name",
			Type:      types.UserTypeServiceAccount,
			BaseModel: baseModel,
		})
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "user-1",
			Email:     "u@example.com",
			Type:      types.UserTypeUser,
			BaseModel: baseModel,
		})
		s.userService = &userService{userRepo: s.userRepo, tenantRepo: s.tenantRepo, secretRepo: s.secretRepo}
	}

	s.Run("success_name_updated", func() {
		seedSA()
		resp, err := s.userService.UpdateServiceAccount(ctx, "sa-1", &dto.UpdateServiceAccountRequest{Name: "new name"})
		s.NoError(err)
		s.NotNil(resp)
		s.Equal("new name", resp.Name)
	})

	s.Run("no_op_when_name_unchanged", func() {
		seedSA()
		resp, err := s.userService.UpdateServiceAccount(ctx, "sa-1", &dto.UpdateServiceAccountRequest{Name: "old name"})
		s.NoError(err)
		s.NotNil(resp)
		s.Equal("old name", resp.Name)
	})

	s.Run("empty_id_returns_validation_error", func() {
		seedSA()
		resp, err := s.userService.UpdateServiceAccount(ctx, "", &dto.UpdateServiceAccountRequest{Name: "x"})
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "service account ID is required")
	})

	s.Run("empty_name_returns_validation_error", func() {
		seedSA()
		resp, err := s.userService.UpdateServiceAccount(ctx, "sa-1", &dto.UpdateServiceAccountRequest{Name: ""})
		s.Error(err)
		s.Nil(resp)
	})

	s.Run("non_service_account_id_returns_not_found", func() {
		seedSA()
		resp, err := s.userService.UpdateServiceAccount(ctx, "user-1", &dto.UpdateServiceAccountRequest{Name: "x"})
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "service account not found")
	})

	s.Run("unknown_id_returns_not_found", func() {
		seedSA()
		resp, err := s.userService.UpdateServiceAccount(ctx, "sa-unknown", &dto.UpdateServiceAccountRequest{Name: "x"})
		s.Error(err)
		s.Nil(resp)
	})

	s.Run("archived_service_account_cannot_be_updated", func() {
		seedSA()
		_ = s.userService.DeleteUser(ctx, "sa-1")
		resp, err := s.userService.UpdateServiceAccount(ctx, "sa-1", &dto.UpdateServiceAccountRequest{Name: "new name"})
		s.Error(err)
		s.Nil(resp)
		s.Contains(err.Error(), "archived")
	})
}

func (s *UserServiceSuite) TestDeleteUser() {
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")

	baseModel := types.GetDefaultBaseModel(ctx)
	baseModel.TenantID = types.DefaultTenantID

	seedStore := func() {
		s.userRepo = testutil.NewInMemoryUserStore()
		s.secretRepo = testutil.NewInMemorySecretStore()
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "sa-1",
			Type:      types.UserTypeServiceAccount,
			BaseModel: baseModel,
		})
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "user-1",
			Email:     "u@example.com",
			Type:      types.UserTypeUser,
			BaseModel: baseModel,
		})
		s.userService = &userService{userRepo: s.userRepo, tenantRepo: s.tenantRepo, secretRepo: s.secretRepo}
	}

	s.Run("success_service_account_archived", func() {
		seedStore()
		err := s.userService.DeleteUser(ctx, "sa-1")
		s.NoError(err)
	})

	s.Run("second_delete_returns_not_found", func() {
		seedStore()
		_ = s.userService.DeleteUser(ctx, "sa-1")
		err := s.userService.DeleteUser(ctx, "sa-1")
		s.Error(err)
		s.Contains(err.Error(), "not found")
	})

	s.Run("empty_id_returns_validation_error", func() {
		seedStore()
		err := s.userService.DeleteUser(ctx, "")
		s.Error(err)
		s.Contains(err.Error(), "service account ID is required")
	})

	s.Run("non_service_account_returns_validation_error", func() {
		seedStore()
		err := s.userService.DeleteUser(ctx, "user-1")
		s.Error(err)
		s.Contains(err.Error(), "only service accounts can be deleted")
	})

	s.Run("unknown_id_returns_not_found", func() {
		seedStore()
		err := s.userService.DeleteUser(ctx, "sa-unknown")
		s.Error(err)
	})

	s.Run("active_api_key_blocks_archive", func() {
		seedStore()
		_ = s.secretRepo.Create(ctx, &domainSecret.Secret{
			ID:       "key-1",
			UserID:   "sa-1",
			UserType: string(types.UserTypeServiceAccount),
			BaseModel: types.BaseModel{
				TenantID: types.DefaultTenantID,
				Status:   types.StatusPublished,
			},
		})
		err := s.userService.DeleteUser(ctx, "sa-1")
		s.Error(err)
		s.Contains(err.Error(), "active API keys")
	})

	s.Run("expired_api_key_allows_archive", func() {
		seedStore()
		past := time.Now().Add(-24 * time.Hour)
		_ = s.secretRepo.Create(ctx, &domainSecret.Secret{
			ID:        "key-2",
			UserID:    "sa-1",
			UserType:  string(types.UserTypeServiceAccount),
			ExpiresAt: &past,
			BaseModel: types.BaseModel{
				TenantID: types.DefaultTenantID,
				Status:   types.StatusPublished,
			},
		})
		err := s.userService.DeleteUser(ctx, "sa-1")
		s.NoError(err)
	})
}

func (s *UserServiceSuite) TestCreateSupportChatToken() {
	const (
		appID  = "pylon-app-id"
		secret = "deadbeefdeadbeefdeadbeefdeadbeef"
		email  = "support@example.com"
	)

	ctx := testutil.SetupContext()
	_ = s.userRepo.Create(ctx, &user.User{
		ID:        types.DefaultUserID,
		Email:     email,
		Name:      "Support User",
		Type:      types.UserTypeUser,
		BaseModel: types.GetDefaultBaseModel(ctx),
	})
	s.userService.cfg = &config.Configuration{
		ChatSupport: config.ChatSupportConfig{
			AppID:          appID,
			IdentitySecret: secret,
		},
	}

	resp, err := s.userService.CreateSupportChatToken(ctx)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Empty(resp.ExpiresAt)

	secretBytes, err := hex.DecodeString(secret)
	s.Require().NoError(err)
	mac := hmac.New(sha256.New, secretBytes)
	_, err = mac.Write([]byte(email))
	s.Require().NoError(err)
	s.Equal(hex.EncodeToString(mac.Sum(nil)), resp.Token)
}

func (s *UserServiceSuite) TestCreateSupportChatToken_InvalidHexSecret() {
	ctx := testutil.SetupContext()
	_ = s.userRepo.Create(ctx, &user.User{
		ID:        types.DefaultUserID,
		Email:     "support@example.com",
		Type:      types.UserTypeUser,
		BaseModel: types.GetDefaultBaseModel(ctx),
	})
	s.userService.cfg = &config.Configuration{
		ChatSupport: config.ChatSupportConfig{
			AppID:          "pylon-app-id",
			IdentitySecret: "not-a-hex-string",
		},
	}

	resp, err := s.userService.CreateSupportChatToken(ctx)
	s.Require().Error(err)
	s.Nil(resp)
}

func (s *UserServiceSuite) TestRemoveUser() {
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "actor-1")
	ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	baseModel := types.GetDefaultBaseModel(ctx)
	baseModel.TenantID = types.DefaultTenantID

	seedStore := func() {
		s.userRepo = testutil.NewInMemoryUserStore()
		s.secretRepo = testutil.NewInMemorySecretStore()
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "actor-1",
			Email:     "actor@example.com",
			Type:      types.UserTypeUser,
			BaseModel: baseModel,
		})
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "user-1",
			Email:     "u@example.com",
			Type:      types.UserTypeUser,
			BaseModel: baseModel,
		})
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "sa-1",
			Type:      types.UserTypeServiceAccount,
			BaseModel: baseModel,
		})
		s.userService = &userService{db: testutil.NewMockPostgresClient(testLogger(s.T())), userRepo: s.userRepo, tenantRepo: s.tenantRepo, secretRepo: s.secretRepo, cfg: &config.Configuration{}, logger: testLogger(s.T())}
	}

	s.Run("success_user_removed_api_key_revoked", func() {
		seedStore()
		_ = s.secretRepo.Create(ctx, &domainSecret.Secret{
			ID:       "key-1",
			UserID:   "user-1",
			UserType: string(types.UserTypeUser),
			BaseModel: types.BaseModel{
				TenantID: types.DefaultTenantID,
				Status:   types.StatusPublished,
			},
		})
		err := s.userService.RemoveUser(ctx, "user-1")
		s.NoError(err)

		removedUser, err := s.userRepo.GetByID(ctx, "user-1")
		s.NoError(err)
		s.Equal(types.StatusArchived, removedUser.Status)

		key, err := s.secretRepo.Get(ctx, "key-1")
		s.NoError(err)
		s.Equal(types.StatusDeleted, key.Status)
	})

	s.Run("provider_failure_then_retry_completes", func() {
		seedStore()
		_ = s.secretRepo.Create(ctx, &domainSecret.Secret{
			ID:        "key-1",
			UserID:    "user-1",
			UserType:  string(types.UserTypeUser),
			BaseModel: types.BaseModel{TenantID: types.DefaultTenantID, Status: types.StatusPublished},
		})
		fake := &fakeRemoveProvider{errs: []error{cockroachErrors.New("provider down"), nil}}
		s.userService.newProvider = func(*config.Configuration) authProvider.Provider { return fake }

		s.Error(s.userService.RemoveUser(ctx, "user-1"))
		archived, err := s.userRepo.GetByID(ctx, "user-1")
		s.NoError(err)
		s.Equal(types.StatusArchived, archived.Status)
		key, err := s.secretRepo.Get(ctx, "key-1")
		s.NoError(err)
		s.Equal(types.StatusDeleted, key.Status)

		s.NoError(s.userService.RemoveUser(ctx, "user-1"))
		s.Equal(2, fake.calls)
	})

	s.Run("retry_provider_not_found_is_success", func() {
		seedStore()
		fake := &fakeRemoveProvider{errs: []error{cockroachErrors.New("provider down"), ierr.NewError("gone").Mark(ierr.ErrNotFound)}}
		s.userService.newProvider = func(*config.Configuration) authProvider.Provider { return fake }

		s.Error(s.userService.RemoveUser(ctx, "user-1"))
		s.NoError(s.userService.RemoveUser(ctx, "user-1"))
		s.Equal(2, fake.calls)
	})

	s.Run("empty_id_returns_validation_error", func() {
		seedStore()
		err := s.userService.RemoveUser(ctx, "")
		s.Error(err)
		s.Contains(err.Error(), "user ID is required")
	})

	s.Run("unknown_id_returns_not_found", func() {
		seedStore()
		err := s.userService.RemoveUser(ctx, "user-unknown")
		s.Error(err)
	})

	s.Run("cross_tenant_target_returns_not_found", func() {
		seedStore()
		otherTenantModel := baseModel
		otherTenantModel.TenantID = "other-tenant"
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "other-tenant-user",
			Email:     "other@example.com",
			Type:      types.UserTypeUser,
			BaseModel: otherTenantModel,
		})

		err := s.userService.RemoveUser(ctx, "other-tenant-user")
		s.Error(err)
		s.Contains(err.Error(), "user not found")

		otherCtx := context.WithValue(ctx, types.CtxTenantID, "other-tenant")
		untouched, getErr := s.userRepo.GetByID(otherCtx, "other-tenant-user")
		s.NoError(getErr)
		s.Equal(types.StatusPublished, untouched.Status)
	})

	s.Run("service_account_returns_validation_error", func() {
		seedStore()
		err := s.userService.RemoveUser(ctx, "sa-1")
		s.Error(err)
		s.Contains(err.Error(), "only human users can be removed")
	})

	s.Run("self_removal_returns_permission_error", func() {
		seedStore()
		err := s.userService.RemoveUser(ctx, "actor-1")
		s.Error(err)
		s.Contains(err.Error(), "cannot remove yourself")

		untouched, getErr := s.userRepo.GetByID(ctx, "actor-1")
		s.NoError(getErr)
		s.Equal(types.StatusPublished, untouched.Status)
	})

	s.Run("non_super_admin_returns_permission_error", func() {
		seedStore()
		readerCtx := context.WithValue(ctx, types.CtxRoles, []string{types.RoleAllReader.String()})

		err := s.userService.RemoveUser(readerCtx, "user-1")
		s.Error(err)
		s.Contains(err.Error(), "only super_admin can remove users")

		untouched, getErr := s.userRepo.GetByID(ctx, "user-1")
		s.NoError(getErr)
		s.Equal(types.StatusPublished, untouched.Status)
	})

	s.Run("last_human_user_returns_validation_error", func() {
		s.userRepo = testutil.NewInMemoryUserStore()
		s.secretRepo = testutil.NewInMemorySecretStore()
		_ = s.userRepo.Create(ctx, &user.User{
			ID:        "user-1",
			Email:     "u@example.com",
			Type:      types.UserTypeUser,
			BaseModel: baseModel,
		})
		s.userService = &userService{db: testutil.NewMockPostgresClient(testLogger(s.T())), userRepo: s.userRepo, tenantRepo: s.tenantRepo, secretRepo: s.secretRepo, cfg: &config.Configuration{}, logger: testLogger(s.T())}

		err := s.userService.RemoveUser(ctx, "user-1")
		s.Error(err)
		s.Contains(err.Error(), "cannot remove the last user")

		untouched, getErr := s.userRepo.GetByID(ctx, "user-1")
		s.NoError(getErr)
		s.Equal(types.StatusPublished, untouched.Status)
	})
}

// ---------------------------------------------------------------------------
// RBAC permission tests
// ---------------------------------------------------------------------------

type RBACPermissionSuite struct {
	suite.Suite
	rbacSvc *rbac.RBACService
}

func TestRBACPermissions(t *testing.T) {
	suite.Run(t, new(RBACPermissionSuite))
}

func (s *RBACPermissionSuite) SetupSuite() {
	svc, err := rbac.NewRBACService(&config.Configuration{
		RBAC: config.RBACConfig{RolesConfigPath: "../../../internal/config/rbac/roles.json"},
	})
	if err != nil || svc == nil {
		svc, err = rbac.NewRBACService(&config.Configuration{
			RBAC: config.RBACConfig{RolesConfigPath: "internal/config/rbac/roles.json"},
		})
	}
	s.Require().NotNil(svc, "RBAC service must load — check roles.json path")
	s.rbacSvc = svc
}

func (s *RBACPermissionSuite) TestSuperAdmin_CanDoEverything() {
	roles := []string{"super_admin"}
	checks := []struct{ entity, action string }{
		{"event", "read"},
		{"event", "write"},
		{"customer", "read"},
		{"customer", "write"},
		{"invoice", "read"},
		{"invoice", "write"},
		{"subscription", "read"},
		{"subscription", "write"},
		{"meter", "write"},
		{"anything", "delete"},
	}
	for _, c := range checks {
		s.True(s.rbacSvc.HasPermission(roles, c.entity, c.action),
			"super_admin should have %s:%s", c.entity, c.action)
	}
}

func (s *RBACPermissionSuite) TestEventIngestor_CanOnlyWriteEvents() {
	roles := []string{"event_ingestor"}

	// allowed
	s.True(s.rbacSvc.HasPermission(roles, "event", "write"), "event_ingestor can write events")

	// denied
	denied := []struct{ entity, action string }{
		{"event", "read"},
		{"customer", "read"},
		{"customer", "write"},
		{"invoice", "read"},
		{"subscription", "read"},
		{"meter", "write"},
	}
	for _, c := range denied {
		s.False(s.rbacSvc.HasPermission(roles, c.entity, c.action),
			"event_ingestor should NOT have %s:%s", c.entity, c.action)
	}
}

func (s *RBACPermissionSuite) TestEventReader_CanOnlyReadEvents() {
	roles := []string{"event_reader"}

	// allowed
	s.True(s.rbacSvc.HasPermission(roles, "event", "read"), "event_reader can read events")

	// denied
	denied := []struct{ entity, action string }{
		{"event", "write"},
		{"customer", "read"},
		{"customer", "write"},
		{"invoice", "write"},
		{"subscription", "write"},
	}
	for _, c := range denied {
		s.False(s.rbacSvc.HasPermission(roles, c.entity, c.action),
			"event_reader should NOT have %s:%s", c.entity, c.action)
	}
}

// A writer that could not read would be unable to fetch the very records it is
// allowed to modify, so write implies read.
func (s *RBACPermissionSuite) TestWriter_CanReadAndWrite() {
	roles := []string{types.RoleAllWriter.String()}
	for _, entity := range []string{"customer", "invoice", "event"} {
		s.True(s.rbacSvc.HasPermission(roles, entity, "read"), "writer should read %s", entity)
		s.True(s.rbacSvc.HasPermission(roles, entity, "write"), "writer should write %s", entity)
	}
}

// Reader stays read-only; widening writer must not have widened reader with it.
func (s *RBACPermissionSuite) TestReader_CanOnlyRead() {
	roles := []string{types.RoleAllReader.String()}
	for _, entity := range []string{"customer", "invoice", "event"} {
		s.True(s.rbacSvc.HasPermission(roles, entity, "read"), "reader should read %s", entity)
		s.False(s.rbacSvc.HasPermission(roles, entity, "write"), "reader should NOT write %s", entity)
	}
}

func (s *RBACPermissionSuite) TestMultipleRoles_UnionOfPermissions() {
	roles := []string{"event_ingestor", "event_reader"}

	s.True(s.rbacSvc.HasPermission(roles, "event", "write"), "union: can write events")
	s.True(s.rbacSvc.HasPermission(roles, "event", "read"), "union: can read events")
	s.False(s.rbacSvc.HasPermission(roles, "customer", "read"), "union: cannot read customers")
}

func (s *RBACPermissionSuite) TestUnknownRole_DeniedEverything() {
	roles := []string{"nonexistent_role"}
	s.False(s.rbacSvc.HasPermission(roles, "event", "read"))
	s.False(s.rbacSvc.HasPermission(roles, "customer", "write"))
}

// A caller carrying no roles holds no grant, so every check must deny. This
// closes the former fail-open path, where an empty role set was read as full
// access and any principal whose roles were never populated passed every check.
func (s *RBACPermissionSuite) TestNoRoles_DeniedEverything() {
	s.False(s.rbacSvc.HasPermission([]string{}, "event", "read"))
	s.False(s.rbacSvc.HasPermission([]string{}, "customer", "write"))
	s.False(s.rbacSvc.HasPermission(nil, "customer", "read"))
}

func (s *RBACPermissionSuite) TestSuperAdmin_CombinedWithOtherRoles_StillFullAccess() {
	roles := []string{"event_reader", "super_admin"}
	s.True(s.rbacSvc.HasPermission(roles, "customer", "write"),
		"super_admin in role set grants full access regardless of other roles")
}

// A caller must not be able to hand out access it does not itself hold,
// otherwise any writer could mint a super_admin service account and escalate.
func (s *RBACPermissionSuite) TestCanGrantRoles() {
	testCases := []struct {
		name        string
		callerRoles []string
		requested   []string
		wantErr     bool
	}{
		{
			name:        "super_admin can grant anything",
			callerRoles: []string{types.RoleSuperAdmin.String()},
			requested:   []string{types.RoleSuperAdmin.String()},
		},
		{
			name:        "super_admin can grant a narrow scope",
			callerRoles: []string{types.RoleSuperAdmin.String()},
			requested:   []string{types.RoleEventIngestor.String()},
		},
		{
			name:        "writer can grant a write scope it fully covers",
			callerRoles: []string{types.RoleAllWriter.String()},
			requested:   []string{types.RoleEventIngestor.String()},
		},
		{
			name:        "reader can grant a read scope it fully covers",
			callerRoles: []string{types.RoleAllReader.String()},
			requested:   []string{types.RoleEventReader.String()},
		},
		{
			name:        "reader can grant all_reader",
			callerRoles: []string{types.RoleAllReader.String()},
			requested:   []string{types.RoleAllReader.String()},
		},

		{
			name:        "reader cannot grant a write scope",
			callerRoles: []string{types.RoleAllReader.String()},
			requested:   []string{types.RoleEventIngestor.String()},
			wantErr:     true,
		},
		{
			name:        "reader cannot grant writer",
			callerRoles: []string{types.RoleAllReader.String()},
			requested:   []string{types.RoleAllWriter.String()},
			wantErr:     true,
		},
		{
			name:        "writer can grant a read scope, since writer includes read",
			callerRoles: []string{types.RoleAllWriter.String()},
			requested:   []string{types.RoleEventReader.String()},
		},
		{
			name:        "writer cannot grant super_admin",
			callerRoles: []string{types.RoleAllWriter.String()},
			requested:   []string{types.RoleSuperAdmin.String()},
			wantErr:     true,
		},
		{
			name:        "reader cannot grant super_admin",
			callerRoles: []string{types.RoleAllReader.String()},
			requested:   []string{types.RoleSuperAdmin.String()},
			wantErr:     true,
		},
		{
			name:        "caller with no roles can grant nothing",
			callerRoles: []string{},
			requested:   []string{types.RoleEventReader.String()},
			wantErr:     true,
		},
		{
			name:        "one ungrantable role rejects the whole set",
			callerRoles: []string{types.RoleAllReader.String()},
			requested:   []string{types.RoleEventReader.String(), types.RoleEventIngestor.String()},
			wantErr:     true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			err := s.rbacSvc.CanGrantRoles(tc.callerRoles, tc.requested)
			if tc.wantErr {
				s.Error(err)
				s.Contains(err.Error(), "exceeds your own access")
			} else {
				s.NoError(err)
			}
		})
	}
}

func (s *RBACPermissionSuite) TestValidateRoles() {
	testCases := []struct {
		name        string
		userType    types.UserType
		roles       []string
		wantErr     bool
		errContains string
	}{
		{name: "empty_role_set_is_allowed", userType: types.UserTypeUser, roles: []string{}},

		// A person holds an access level over the tenant.
		{name: "user_may_hold_super_admin", userType: types.UserTypeUser, roles: []string{types.RoleSuperAdmin.String()}},
		{name: "user_may_hold_reader", userType: types.UserTypeUser, roles: []string{types.RoleAllReader.String()}},
		{name: "user_may_hold_writer", userType: types.UserTypeUser, roles: []string{types.RoleAllWriter.String()}},
		{name: "user_may_hold_reader_and_writer", userType: types.UserTypeUser, roles: []string{types.RoleAllReader.String(), types.RoleAllWriter.String()}},

		// A service account holds full access, tenant-wide read, or a narrow event scope.
		{name: "service_account_may_hold_super_admin", userType: types.UserTypeServiceAccount, roles: []string{types.RoleSuperAdmin.String()}},
		{name: "service_account_may_hold_reader", userType: types.UserTypeServiceAccount, roles: []string{types.RoleAllReader.String()}},
		{name: "service_account_may_hold_event_scopes", userType: types.UserTypeServiceAccount, roles: []string{types.RoleEventIngestor.String(), types.RoleEventReader.String()}},

		// Event scopes stay service-account-only; all_writer stays user-only.
		{
			name:        "user_may_not_hold_event_ingestor",
			userType:    types.UserTypeUser,
			roles:       []string{types.RoleEventIngestor.String()},
			wantErr:     true,
			errContains: "not assignable to this user type",
		},
		{
			name:        "user_may_not_hold_event_reader",
			userType:    types.UserTypeUser,
			roles:       []string{types.RoleEventReader.String()},
			wantErr:     true,
			errContains: "not assignable to this user type",
		},
		{
			name:        "service_account_may_not_hold_writer",
			userType:    types.UserTypeServiceAccount,
			roles:       []string{types.RoleAllWriter.String()},
			wantErr:     true,
			errContains: "not assignable to this user type",
		},
		{
			name:        "one_disallowed_role_rejects_the_whole_set",
			userType:    types.UserTypeServiceAccount,
			roles:       []string{types.RoleEventReader.String(), types.RoleAllWriter.String()},
			wantErr:     true,
			errContains: "not assignable to this user type",
		},
		{
			name:        "unknown_user_type_may_hold_nothing",
			userType:    types.UserType("robot"),
			roles:       []string{types.RoleAllReader.String()},
			wantErr:     true,
			errContains: "not assignable to this user type",
		},

		{
			name:        "undefined_role_rejected",
			userType:    types.UserTypeUser,
			roles:       []string{"nonexistent"},
			wantErr:     true,
			errContains: "invalid role",
		},
		{
			name:        "empty_role_name_rejected",
			userType:    types.UserTypeUser,
			roles:       []string{""},
			wantErr:     true,
			errContains: "invalid role",
		},
		{
			name:        "one_undefined_role_rejects_the_whole_set",
			userType:    types.UserTypeUser,
			roles:       []string{types.RoleAllReader.String(), "nonexistent"},
			wantErr:     true,
			errContains: "invalid role",
		},
		{
			name:        "super_admin_cannot_be_combined",
			userType:    types.UserTypeUser,
			roles:       []string{types.RoleSuperAdmin.String(), types.RoleAllReader.String()},
			wantErr:     true,
			errContains: "super admin role need not be combined",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			err := s.rbacSvc.ValidateRoles(tc.userType, tc.roles)
			if tc.wantErr {
				s.Error(err)
				s.Contains(err.Error(), tc.errContains)
			} else {
				s.NoError(err)
			}
		})
	}
}

const (
	adminUserID  = "user_admin"
	targetUserID = "user_target"
	envProdID    = "env_prod"
	envStagingID = "env_staging"

	// Matches the encoding used by ErrorBuilder.WithReportableDetails.
	jsonDetailsPrefix = "__json__:"
)

type UserRolesSuite struct {
	suite.Suite
	ctx         context.Context
	userService *userService
	userRepo    *testutil.InMemoryUserStore
	tenantRepo  *testutil.InMemoryTenantStore
	secretRepo  *testutil.InMemorySecretStore
	envRepo     *testutil.InMemoryEnvironmentStore
}

func TestUserRoles(t *testing.T) {
	suite.Run(t, new(UserRolesSuite))
}

func (s *UserRolesSuite) SetupTest() {
	s.userRepo = testutil.NewInMemoryUserStore()
	s.tenantRepo = testutil.NewInMemoryTenantStore()
	s.secretRepo = testutil.NewInMemorySecretStore()
	s.envRepo = testutil.NewInMemoryEnvironmentStore()

	rbacSvc, err := rbac.NewRBACService(&config.Configuration{
		RBAC: config.RBACConfig{RolesConfigPath: "../../config/rbac/roles.json"},
	})
	s.Require().NoError(err, "RBAC service must load, check roles.json path")

	log, err := logger.NewLogger(&config.Configuration{})
	s.Require().NoError(err)

	s.userService = &userService{
		userRepo:        s.userRepo,
		tenantRepo:      s.tenantRepo,
		secretRepo:      s.secretRepo,
		environmentRepo: s.envRepo,
		db:              testutil.NewMockPostgresClient(log),
		rbacService:     rbacSvc,
		logger:          log,
	}

	// The caller is a super_admin acting on a different user, which is the only
	// shape the endpoint accepts; individual cases override what they need.
	s.ctx = testutil.SetupContext()
	s.ctx = context.WithValue(s.ctx, types.CtxUserID, adminUserID)
	s.ctx = context.WithValue(s.ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	s.Require().NoError(s.tenantRepo.Create(s.ctx, &tenant.Tenant{
		ID:   types.DefaultTenantID,
		Name: "Test Tenant",
	}))

	for id, name := range map[string]string{envProdID: "Production", envStagingID: "Staging"} {
		s.Require().NoError(s.envRepo.Create(s.ctx, environmentFixture(id, name)))
	}

	s.seedUser(adminUserID, types.UserTypeUser, []string{types.RoleSuperAdmin.String()}, types.StatusPublished)
	s.seedUser(targetUserID, types.UserTypeUser, []string{types.RoleAllReader.String()}, types.StatusPublished)
}

func environmentFixture(id, name string) *domainEnvironment.Environment {
	return &domainEnvironment.Environment{
		ID:   id,
		Name: name,
		Type: types.EnvironmentDevelopment,
		BaseModel: types.BaseModel{
			TenantID: types.DefaultTenantID,
			Status:   types.StatusPublished,
		},
	}
}

func (s *UserRolesSuite) seedUser(id string, userType types.UserType, roles []string, status types.Status) {
	email := id + "@example.com"
	if userType == types.UserTypeServiceAccount {
		email = ""
	}
	s.Require().NoError(s.userRepo.Create(s.ctx, &user.User{
		ID:    id,
		Email: email,
		Type:  userType,
		Roles: roles,
		BaseModel: types.BaseModel{
			TenantID: types.DefaultTenantID,
			Status:   status,
		},
	}))
}

// seedAPIKey creates an active private key owned by userID in the given
// environment. expiresAt nil means the key never expires.
func (s *UserRolesSuite) seedAPIKey(id, name, userID, envID string, expiresAt *time.Time) {
	s.Require().NoError(s.secretRepo.Create(s.ctx, &domainSecret.Secret{
		ID:            id,
		Name:          name,
		Type:          types.SecretTypePrivateKey,
		Provider:      types.SecretProviderFlexPrice,
		Value:         "hashed_" + id,
		EnvironmentID: envID,
		UserID:        userID,
		ExpiresAt:     expiresAt,
		BaseModel: types.BaseModel{
			TenantID: types.DefaultTenantID,
			Status:   types.StatusPublished,
		},
	}))
}

func (s *UserRolesSuite) update(id string, roles ...string) (*dto.UpdateUserRolesResponse, error) {
	return s.userService.UpdateUserRoles(s.ctx, id, &dto.UpdateUserRolesRequest{Roles: roles})
}

func (s *UserRolesSuite) TestSuperAdminUpdatesAnotherUser() {
	resp, err := s.update(targetUserID, types.RoleAllWriter.String())

	s.NoError(err)
	s.Require().NotNil(resp)
	s.Equal([]string{types.RoleAllWriter.String()}, resp.Roles)

	// The write must be visible through the repository, not just echoed back.
	stored, err := s.userRepo.GetByID(s.ctx, targetUserID)
	s.NoError(err)
	s.Equal([]string{types.RoleAllWriter.String()}, stored.Roles)
}

func (s *UserRolesSuite) TestPromotionToSuperAdmin() {
	resp, err := s.update(targetUserID, types.RoleSuperAdmin.String())

	s.NoError(err)
	s.Equal([]string{types.RoleSuperAdmin.String()}, resp.Roles)
}

func (s *UserRolesSuite) TestCallerWithoutSuperAdminIsDenied() {
	s.ctx = context.WithValue(s.ctx, types.CtxRoles, []string{types.RoleAllWriter.String()})

	_, err := s.update(targetUserID, types.RoleAllReader.String())

	s.Error(err)
	s.True(ierr.IsPermissionDenied(err), "expected permission denied, got %v", err)
	s.assertRolesUnchanged(targetUserID, types.RoleAllReader.String())
}

func (s *UserRolesSuite) TestCallerWithNoRolesIsDenied() {
	s.ctx = context.WithValue(s.ctx, types.CtxRoles, []string{})

	_, err := s.update(targetUserID, types.RoleAllWriter.String())

	s.Error(err)
	s.True(ierr.IsPermissionDenied(err), "expected permission denied, got %v", err)
}

// A super_admin must not be able to demote themselves; this is what guarantees
// a tenant always retains at least one super_admin.
func (s *UserRolesSuite) TestCallerCannotUpdateOwnRoles() {
	_, err := s.update(adminUserID, types.RoleAllReader.String())

	s.Error(err)
	s.True(ierr.IsPermissionDenied(err), "expected permission denied, got %v", err)
	s.assertRolesUnchanged(adminUserID, types.RoleSuperAdmin.String())
}

func (s *UserRolesSuite) TestServiceAccountRolesCannotBeChanged() {
	const svcAccountID = "user_service_account"
	s.seedUser(svcAccountID, types.UserTypeServiceAccount, []string{types.RoleEventIngestor.String()}, types.StatusPublished)

	_, err := s.update(svcAccountID, types.RoleEventReader.String())

	s.Error(err)
	s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
	s.assertRolesUnchanged(svcAccountID, types.RoleEventIngestor.String())
}

func (s *UserRolesSuite) TestArchivedUserIsRejected() {
	const archivedID = "user_archived"
	s.seedUser(archivedID, types.UserTypeUser, []string{types.RoleAllReader.String()}, types.StatusArchived)

	_, err := s.update(archivedID, types.RoleAllWriter.String())

	s.Error(err)
	s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
}

func (s *UserRolesSuite) TestUnknownUserIsRejected() {
	_, err := s.update("user_does_not_exist", types.RoleAllWriter.String())

	s.Error(err)
	s.True(ierr.IsNotFound(err), "expected not found, got %v", err)
}

func (s *UserRolesSuite) TestRoleValidation() {
	testCases := []struct {
		name  string
		id    string
		roles []string
	}{
		{
			name:  "empty user id",
			id:    "",
			roles: []string{types.RoleAllWriter.String()},
		},
		{
			name:  "no roles supplied",
			id:    targetUserID,
			roles: []string{},
		},
		{
			name:  "role does not exist",
			id:    targetUserID,
			roles: []string{"not_a_real_role"},
		},
		{
			name:  "service account scope cannot be given to a person",
			id:    targetUserID,
			roles: []string{types.RoleEventIngestor.String()},
		},
		{
			name:  "super_admin cannot be combined with another role",
			id:    targetUserID,
			roles: []string{types.RoleSuperAdmin.String(), types.RoleAllReader.String()},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			_, err := s.update(tc.id, tc.roles...)

			s.Error(err)
			s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
			s.assertRolesUnchanged(targetUserID, types.RoleAllReader.String())
		})
	}
}

func (s *UserRolesSuite) TestActiveAPIKeyBlocksUpdate() {
	s.seedAPIKey("sec_1", "billing-key", targetUserID, envProdID, nil)

	_, err := s.update(targetUserID, types.RoleAllWriter.String())

	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
	s.assertRolesUnchanged(targetUserID, types.RoleAllReader.String())

	details := s.errorDetails(err)
	s.EqualValues(1, details["active_api_key_count"])

	keysByEnv := s.activeAPIKeys(details)
	s.Require().Contains(keysByEnv, envProdID)
	s.Equal("Production", keysByEnv[envProdID].EnvName)
	s.Equal([]dto.ActiveAPIKey{{ID: "sec_1", KeyName: "billing-key"}}, keysByEnv[envProdID].APIKeys)
}

// Roles are tenant-wide while secrets are environment-scoped, so a key living
// outside the caller's current environment must still block the change.
func (s *UserRolesSuite) TestKeysAreFoundAcrossEnvironments() {
	s.seedAPIKey("sec_prod", "prod-key", targetUserID, envProdID, nil)
	s.seedAPIKey("sec_stg_a", "ci-key", targetUserID, envStagingID, nil)
	s.seedAPIKey("sec_stg_b", "test-key", targetUserID, envStagingID, nil)

	_, err := s.update(targetUserID, types.RoleAllWriter.String())

	s.Require().Error(err)

	details := s.errorDetails(err)
	s.EqualValues(3, details["active_api_key_count"])

	keysByEnv := s.activeAPIKeys(details)
	s.Len(keysByEnv, 2)
	s.Equal("Production", keysByEnv[envProdID].EnvName)
	s.Len(keysByEnv[envProdID].APIKeys, 1)
	s.Equal("Staging", keysByEnv[envStagingID].EnvName)
	s.Len(keysByEnv[envStagingID].APIKeys, 2)
}

func (s *UserRolesSuite) TestKeysThatDoNotBlockUpdate() {
	// Another user's key is irrelevant to this user's role change.
	s.seedAPIKey("sec_other_user", "other-key", adminUserID, envProdID, nil)
	// An expired key can no longer authenticate, so it cannot carry stale roles.
	s.seedAPIKey("sec_expired", "expired-key", targetUserID, envProdID, lo.ToPtr(time.Now().UTC().Add(-time.Hour)))

	_, err := s.update(targetUserID, types.RoleAllWriter.String())

	s.NoError(err)
	s.assertRolesUnchanged(targetUserID, types.RoleAllWriter.String())
}

func (s *UserRolesSuite) TestDeletedKeyDoesNotBlockUpdate() {
	s.seedAPIKey("sec_1", "billing-key", targetUserID, envProdID, nil)
	s.Require().NoError(s.secretRepo.Delete(s.ctx, "sec_1"))

	_, err := s.update(targetUserID, types.RoleAllWriter.String())

	s.NoError(err)
	s.assertRolesUnchanged(targetUserID, types.RoleAllWriter.String())
}

func (s *UserRolesSuite) assertRolesUnchanged(id string, want ...string) {
	stored, err := s.userRepo.GetByID(s.ctx, id)
	s.Require().NoError(err)
	s.Equal(want, stored.Roles)
}

// errorDetails extracts an ierr error's reportable details the same way the HTTP
// error handler does (see middleware/errhandler.go), so assertions see exactly
// the JSON payload a client receives rather than the in-process Go values.
func (s *UserRolesSuite) errorDetails(err error) map[string]any {
	for _, sdp := range cockroachErrors.GetAllSafeDetails(err) {
		for _, payload := range sdp.SafeDetails {
			if !strings.HasPrefix(payload, jsonDetailsPrefix) {
				continue
			}
			var details map[string]any
			if json.Unmarshal([]byte(payload[len(jsonDetailsPrefix):]), &details) == nil {
				return details
			}
		}
	}
	s.Failf("no reportable details", "error carried no JSON details: %v", err)
	return nil
}

// activeAPIKeys re-decodes the details payload into the typed shape the docs
// promise, which also asserts the wire format has not drifted.
func (s *UserRolesSuite) activeAPIKeys(details map[string]any) map[string]dto.ActiveEnvironmentAPIKeys {
	raw, err := json.Marshal(details["active_api_keys"])
	s.Require().NoError(err)

	var byEnv map[string]dto.ActiveEnvironmentAPIKeys
	s.Require().NoError(json.Unmarshal(raw, &byEnv))
	return byEnv
}

func (s *UserServiceSuite) TestSuperAdminChecksRejectServiceAccounts() {
	ctx := testutil.SetupContext()
	ctx = context.WithValue(ctx, types.CtxTenantID, types.DefaultTenantID)
	ctx = context.WithValue(ctx, types.CtxUserID, "sa-actor")
	ctx = context.WithValue(ctx, types.CtxUserType, string(types.UserTypeServiceAccount))
	ctx = context.WithValue(ctx, types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	s.Run("update_roles_denied", func() {
		_, err := s.userService.UpdateUserRoles(ctx, "user-1", &dto.UpdateUserRolesRequest{
			Roles: []string{types.RoleAllReader.String()},
		})
		s.Require().Error(err)
		s.True(ierr.IsPermissionDenied(err))
	})

	s.Run("remove_user_denied", func() {
		err := s.userService.RemoveUser(ctx, "user-1")
		s.Require().Error(err)
		s.True(ierr.IsPermissionDenied(err))
	})

	s.Run("create_password_link_denied", func() {
		link, err := s.userService.CreatePasswordLink(ctx, "user-1")
		s.Require().Error(err)
		s.True(ierr.IsPermissionDenied(err), "got %v", err)
		s.Nil(link)
	})
}
