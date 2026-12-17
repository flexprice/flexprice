package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"
	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/domain/user"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/ee/service/selfbilling"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/nedpals/supabase-go"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const supabaseUsersPath = "/auth/v1/admin/users"

// fakeSupabase serves the Supabase admin user endpoints the service calls.
type fakeSupabase struct {
	mu         sync.Mutex
	users      map[string]supabase.AdminUserParams
	created    int
	createCode int
	createMsg  string
}

func (f *fakeSupabase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodPost && r.URL.Path == supabaseUsersPath {
		if f.createCode != 0 {
			w.WriteHeader(f.createCode)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": f.createCode, "msg": f.createMsg})
			return
		}
		var params supabase.AdminUserParams
		_ = json.NewDecoder(r.Body).Decode(&params)
		f.created++
		id := fmt.Sprintf("supabase_user_%d", f.created)
		f.users[id] = params
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "email": params.Email})
		return
	}

	id := strings.TrimPrefix(r.URL.Path, supabaseUsersPath+"/")
	if _, ok := f.users[id]; !ok {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": http.StatusNotFound, "msg": "User not found"})
		return
	}
	if r.Method == http.MethodDelete {
		delete(f.users, id)
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": id})
}

func (f *fakeSupabase) user(id string) (supabase.AdminUserParams, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	return u, ok
}

func (f *fakeSupabase) counts() (created, remaining int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created, len(f.users)
}

// failingTenantStore fails every create, like a database error while saving the tenant.
type failingTenantStore struct {
	*testutil.InMemoryTenantStore
}

func (failingTenantStore) Create(context.Context, *tenant.Tenant) error {
	return ierr.NewError("database unavailable").Mark(ierr.ErrDatabase)
}

// failingEnvironmentStore fails every create, like a database error partway through the transaction.
type failingEnvironmentStore struct {
	*testutil.InMemoryEnvironmentStore
}

func (failingEnvironmentStore) Create(context.Context, *environment.Environment) error {
	return ierr.NewError("database unavailable").Mark(ierr.ErrDatabase)
}

type tenantTestDeps struct {
	supabase     *fakeSupabase
	users        *testutil.InMemoryUserStore
	tenants      *testutil.InMemoryTenantStore
	environments *testutil.InMemoryEnvironmentStore
	settings     *testutil.InMemorySettingsStore
	params       service.ServiceParams
}

func newTenantTestDeps(t *testing.T) *tenantTestDeps {
	t.Helper()
	fake := &fakeSupabase{users: map[string]supabase.AdminUserParams{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	cfg := &config.Configuration{}
	cfg.Auth.Provider = types.AuthProviderSupabase
	cfg.Auth.Supabase.BaseURL = srv.URL
	cfg.Auth.Supabase.ServiceKey = "service-key"

	log := logger.NewNoopLogger()
	d := &tenantTestDeps{
		supabase:     fake,
		users:        testutil.NewInMemoryUserStore(),
		tenants:      testutil.NewInMemoryTenantStore(),
		environments: testutil.NewInMemoryEnvironmentStore(),
		settings:     testutil.NewInMemorySettingsStore(),
	}
	d.params = service.ServiceParams{
		Config:          cfg,
		Logger:          log,
		DB:              testutil.NewMockPostgresClient(log),
		UserRepo:        d.users,
		TenantRepo:      d.tenants,
		EnvironmentRepo: d.environments,
		SettingsRepo:    d.settings,
		SecretRepo:      testutil.NewInMemorySecretStore(),
		SelfBilling:     &recordingSelfBilling{},
	}
	return d
}

func (d *tenantTestDeps) storedEnvironments(t *testing.T) []*environment.Environment {
	t.Helper()
	envs, err := d.environments.List(context.Background(), types.Filter{Limit: 100})
	require.NoError(t, err)
	return envs
}

func (d *tenantTestDeps) storedTenantCount(t *testing.T) int {
	t.Helper()
	tenants, err := d.tenants.List(context.Background())
	require.NoError(t, err)
	return len(tenants)
}

// recordingSelfBilling records each tenant handed to self-billing as "tenant|name|email".
type recordingSelfBilling struct{ calls []string }

func (r *recordingSelfBilling) OnTenantCreated(_ context.Context, tenantID, name, email string) {
	r.calls = append(r.calls, tenantID+"|"+name+"|"+email)
}

func (r *recordingSelfBilling) OnTenantBillingDetailsUpdated(context.Context, string) {}

// withSelfBilling records every tenant handed to self-billing.
func (d *tenantTestDeps) withSelfBilling() *recordingSelfBilling {
	hook := &recordingSelfBilling{}
	d.params.SelfBilling = hook
	return hook
}

func TestCreateTenant(t *testing.T) {
	ctx := context.Background()
	acme := admindto.CreateTenantRequest{TenantName: "Acme", Email: "owner@acme.com", Password: "chosen-by-operator"}

	// saveFailures each break one of the saves made inside the create transaction.
	saveFailures := []struct {
		name string
		fail func(d *tenantTestDeps)
	}{
		{name: "tenant", fail: func(d *tenantTestDeps) { d.params.TenantRepo = failingTenantStore{d.tenants} }},
		{name: "owner", fail: func(d *tenantTestDeps) { d.params.UserRepo = failingUserStore{d.users} }},
		{name: "environment", fail: func(d *tenantTestDeps) { d.params.EnvironmentRepo = failingEnvironmentStore{d.environments} }},
	}

	t.Run("creates the tenant with a super_admin owner and a sandbox", func(t *testing.T) {
		d := newTenantTestDeps(t)

		resp, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.NoError(t, err)

		stored, err := d.tenants.GetByID(ctx, resp.TenantID)
		require.NoError(t, err)
		assert.Equal(t, "Acme", stored.Name)
		assert.Equal(t, types.StatusPublished, stored.Status)
		assert.Equal(t, types.TenantInternalStatusTrialing, stored.InternalStatus)
		assert.Empty(t, stored.BillingScope)

		owner, err := d.users.GetByEmail(ctx, "owner@acme.com")
		require.NoError(t, err)
		assert.Equal(t, resp.UserID, owner.ID)
		assert.Equal(t, resp.TenantID, owner.TenantID)
		assert.Equal(t, types.UserTypeUser, owner.Type)
		assert.Equal(t, []string{"super_admin"}, owner.Roles)
		assert.Equal(t, types.StatusPublished, owner.Status)

		envs := d.storedEnvironments(t)
		require.Len(t, envs, 1)
		assert.Equal(t, "Sandbox", envs[0].Name)
		assert.Equal(t, types.EnvironmentDevelopment, envs[0].Type)
		assert.Equal(t, resp.TenantID, envs[0].TenantID)

		require.Len(t, resp.Environments, 1)
		assert.Equal(t, envs[0].ID, resp.Environments[0].ID)
		assert.Equal(t, "Acme", resp.TenantName)
		assert.Equal(t, "owner@acme.com", resp.Email)
	})

	t.Run("stamps billing_scope from config on created tenant", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.params.Config.Billing.TenantScope = " partner "

		resp, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.NoError(t, err)

		stored, err := d.tenants.GetByID(ctx, resp.TenantID)
		require.NoError(t, err)
		assert.Equal(t, "partner", stored.BillingScope)
	})

	t.Run("creates a confirmed supabase user with the given password", func(t *testing.T) {
		d := newTenantTestDeps(t)

		resp, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.NoError(t, err)

		login, ok := d.supabase.user(resp.UserID)
		require.True(t, ok, "the user id must be the supabase user id")
		assert.Equal(t, "owner@acme.com", login.Email)
		require.NotNil(t, login.Password)
		assert.Equal(t, "chosen-by-operator", *login.Password)
		assert.True(t, login.EmailConfirm)
		assert.Equal(t, resp.TenantID, login.AppMetadata["tenant_id"])
	})

	t.Run("adds production and activates tenant when asked", func(t *testing.T) {
		d := newTenantTestDeps(t)
		hook := d.withSelfBilling()
		stub := &stubSelfBillingService{}

		req := acme
		req.CreateProduction = true
		resp, err := NewTenantService(d.params, stub, service.NewSettingsService(d.params)).CreateTenant(ctx, req)
		require.NoError(t, err)

		stored, err := d.tenants.GetByID(ctx, resp.TenantID)
		require.NoError(t, err)
		assert.Equal(t, types.TenantInternalStatusActive, stored.InternalStatus)

		byType := map[types.EnvironmentType]*environment.Environment{}
		for _, env := range d.storedEnvironments(t) {
			byType[env.Type] = env
		}
		require.Len(t, byType, 2)
		require.NotNil(t, byType[types.EnvironmentDevelopment])
		require.NotNil(t, byType[types.EnvironmentProduction])
		assert.Equal(t, "Sandbox", byType[types.EnvironmentDevelopment].Name)
		assert.Equal(t, "Production", byType[types.EnvironmentProduction].Name)
		assert.Equal(t, resp.TenantID, byType[types.EnvironmentProduction].TenantID)
		assert.Len(t, resp.Environments, 2)

		setting, err := d.settings.GetByKey(types.SetEnvironmentID(types.SetTenantID(ctx, resp.TenantID), ""), types.SettingKeyTenantConfig)
		require.NoError(t, err)
		assert.Equal(t, float64(1), setting.Value["production"])

		assert.Empty(t, hook.calls)
		assert.Equal(t, []string{resp.TenantID + "|Acme|owner@acme.com"}, stub.activeCreated)
	})

	t.Run("accepts an 8 character password", func(t *testing.T) {
		d := newTenantTestDeps(t)

		req := acme
		req.Password = "12345678"
		_, err := newTestTenantService(d.params).CreateTenant(ctx, req)
		require.NoError(t, err)
	})

	t.Run("stores the email in lowercase", func(t *testing.T) {
		d := newTenantTestDeps(t)

		req := acme
		req.Email = "  Owner@ACME.com "
		resp, err := newTestTenantService(d.params).CreateTenant(ctx, req)
		require.NoError(t, err)

		assert.Equal(t, "owner@acme.com", resp.Email)
		_, err = d.users.GetByEmail(ctx, "owner@acme.com")
		require.NoError(t, err)
		login, ok := d.supabase.user(resp.UserID)
		require.True(t, ok)
		assert.Equal(t, "owner@acme.com", login.Email)
	})

	t.Run("catches an existing email typed in another casing", func(t *testing.T) {
		d := newTenantTestDeps(t)
		require.NoError(t, d.users.Create(ctx, user.NewUser("owner@acme.com", "tenant_existing")))

		req := acme
		req.Email = "OWNER@acme.com"
		_, err := newTestTenantService(d.params).CreateTenant(ctx, req)
		require.Error(t, err)
		assert.True(t, ierr.IsAlreadyExists(err))

		created, _ := d.supabase.counts()
		assert.Zero(t, created, "the duplicate must be caught before Supabase is called")
	})

	t.Run("refuses an email that already has a user", func(t *testing.T) {
		d := newTenantTestDeps(t)
		require.NoError(t, d.users.Create(ctx, user.NewUser("owner@acme.com", "tenant_existing")))

		resp, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.Error(t, err)
		assert.True(t, ierr.IsAlreadyExists(err))
		assert.Nil(t, resp)

		created, _ := d.supabase.counts()
		assert.Zero(t, created, "no supabase user may be created for a taken email")
		assert.Zero(t, d.storedTenantCount(t))
	})

	t.Run("refuses an email supabase already has", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.supabase.createCode = http.StatusUnprocessableEntity
		d.supabase.createMsg = "A user with this email address has already been registered"

		_, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.Error(t, err)
		assert.True(t, ierr.IsAlreadyExists(err))

		assert.Zero(t, d.storedTenantCount(t))
		_, err = d.users.GetByEmail(ctx, "owner@acme.com")
		assert.True(t, ierr.IsNotFound(err))
		assert.Empty(t, d.storedEnvironments(t))
	})

	t.Run("reports a password supabase rejects as bad input, not a duplicate", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.supabase.createCode = http.StatusUnprocessableEntity
		d.supabase.createMsg = "Password should contain at least one character of each: abcdefghijklmnopqrstuvwxyz, ABCDEFGHIJKLMNOPQRSTUVWXYZ, 0123456789"

		_, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.False(t, ierr.IsAlreadyExists(err))
		assert.Contains(t, cerrors.FlattenHints(err), "Password should contain", "the operator must see why Supabase refused")

		assert.Zero(t, d.storedTenantCount(t))
	})

	t.Run("removes the supabase user when saving fails", func(t *testing.T) {
		for _, f := range saveFailures {
			t.Run(f.name, func(t *testing.T) {
				d := newTenantTestDeps(t)
				f.fail(d)

				_, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
				require.Error(t, err)
				assert.True(t, ierr.IsDatabase(err))

				created, remaining := d.supabase.counts()
				assert.Equal(t, 1, created)
				assert.Zero(t, remaining, "a supabase user without a tenant would block retrying this email")
			})
		}
	})

	t.Run("does not provision billing when saving fails", func(t *testing.T) {
		for _, f := range saveFailures {
			t.Run(f.name, func(t *testing.T) {
				d := newTenantTestDeps(t)
				hook := d.withSelfBilling()
				f.fail(d)

				_, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
				require.Error(t, err)
				assert.Empty(t, hook.calls, "provisioning before a rollback names a tenant that was never saved")
			})
		}
	})

	t.Run("hands the saved tenant to self-billing once", func(t *testing.T) {
		d := newTenantTestDeps(t)
		hook := d.withSelfBilling()

		resp, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.NoError(t, err)
		assert.Equal(t, []string{resp.TenantID + "|Acme|owner@acme.com"}, hook.calls)
	})

	t.Run("returns the save error when the cleanup also fails", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.params.EnvironmentRepo = failingEnvironmentStore{d.environments}
		d.params.Config.Auth.Supabase.BaseURL = cleanupFailingSupabase(t)

		_, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.Error(t, err)
		assert.True(t, ierr.IsDatabase(err), "a failed cleanup must not replace the original error")
	})

	t.Run("refuses to run without supabase auth", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.params.Config.Auth.Provider = types.AuthProviderFlexprice

		_, err := newTestTenantService(d.params).CreateTenant(ctx, acme)
		require.Error(t, err)
		assert.True(t, ierr.IsInvalidOperation(err))

		created, _ := d.supabase.counts()
		assert.Zero(t, created)
		assert.Zero(t, d.storedTenantCount(t))
	})
}

func TestCreateTenantValidation(t *testing.T) {
	tests := []struct {
		name string
		req  admindto.CreateTenantRequest
	}{
		{name: "missing tenant name", req: admindto.CreateTenantRequest{Email: "owner@acme.com", Password: "chosen-by-operator"}},
		{name: "blank tenant name", req: admindto.CreateTenantRequest{TenantName: "   ", Email: "owner@acme.com", Password: "chosen-by-operator"}},
		{name: "missing email", req: admindto.CreateTenantRequest{TenantName: "Acme", Password: "chosen-by-operator"}},
		{name: "malformed email", req: admindto.CreateTenantRequest{TenantName: "Acme", Email: "owner-at-acme", Password: "chosen-by-operator"}},
		{name: "missing password", req: admindto.CreateTenantRequest{TenantName: "Acme", Email: "owner@acme.com"}},
		{name: "password under 8 characters", req: admindto.CreateTenantRequest{TenantName: "Acme", Email: "owner@acme.com", Password: "1234567"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTenantTestDeps(t)

			resp, err := newTestTenantService(d.params).CreateTenant(context.Background(), tt.req)
			require.Error(t, err)
			assert.True(t, ierr.IsValidation(err))
			assert.Nil(t, resp)

			created, _ := d.supabase.counts()
			assert.Zero(t, created)
		})
	}
}

func newTestTenantService(params service.ServiceParams) TenantService {
	return NewTenantService(params, selfbilling.New(params), service.NewSettingsService(params))
}

// cleanupFailingSupabase creates users but cannot delete them, like an outage right after the login is made.
func cleanupFailingSupabase(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": http.StatusInternalServerError, "msg": "boom"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": "supabase_user_1"})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// listedTenantStore lists exactly the tenants it holds, in that order, or fails with err.
type listedTenantStore struct {
	*testutil.InMemoryTenantStore
	tenants []*tenant.Tenant
	err     error
}

func (s listedTenantStore) List(context.Context) ([]*tenant.Tenant, error) {
	return s.tenants, s.err
}

// failingEmailLookupStore fails every email lookup, like a database error during a search.
type failingEmailLookupStore struct {
	*testutil.InMemoryUserStore
}

func (failingEmailLookupStore) GetByEmail(context.Context, string) (*user.User, error) {
	return nil, ierr.NewError("database unavailable").Mark(ierr.ErrDatabase)
}

// listTenantsFixture returns four tenants out of date order, as a repository might list them.
func listTenantsFixture() []*tenant.Tenant {
	firstOf := func(month time.Month) time.Time { return time.Date(2026, month, 1, 10, 0, 0, 0, time.UTC) }
	return []*tenant.Tenant{
		{ID: "tenant_sarvam", Name: "Sarvam AI", Status: types.StatusPublished, InternalStatus: types.TenantInternalStatusTrialing, CreatedAt: firstOf(time.May)},
		{ID: "tenant_acme", Name: "Acme Inc", Status: types.StatusPublished, InternalStatus: types.TenantInternalStatusActive, CreatedAt: firstOf(time.April)},
		{ID: "tenant_acme_cloud", Name: "acme cloud", Status: types.StatusPublished, InternalStatus: types.TenantInternalStatusTrialing, CreatedAt: firstOf(time.July)},
		{ID: "tenant_beta", Name: "Beta Labs", Status: types.StatusArchived, InternalStatus: types.TenantInternalStatusSuspended, CreatedAt: firstOf(time.June)},
	}
}

func TestListTenants(t *testing.T) {
	tests := []struct {
		name     string
		req      admindto.ListTenantsRequest
		wantIDs  []string
		wantPage types.PaginationResponse
	}{
		{
			name:     "no filters lists every tenant newest first",
			wantIDs:  []string{"tenant_acme_cloud", "tenant_beta", "tenant_sarvam", "tenant_acme"},
			wantPage: types.PaginationResponse{Total: 4, Limit: 50, Offset: 0},
		},
		{
			name:     "search matches part of the name ignoring case",
			req:      admindto.ListTenantsRequest{Search: "ACME"},
			wantIDs:  []string{"tenant_acme_cloud", "tenant_acme"},
			wantPage: types.PaginationResponse{Total: 2, Limit: 50, Offset: 0},
		},
		{
			name:     "search matches an exact tenant id",
			req:      admindto.ListTenantsRequest{Search: "tenant_beta"},
			wantIDs:  []string{"tenant_beta"},
			wantPage: types.PaginationResponse{Total: 1, Limit: 50, Offset: 0},
		},
		{
			name:     "search matches the email of a user in the tenant",
			req:      admindto.ListTenantsRequest{Search: "Owner@Sarvam.ai"},
			wantIDs:  []string{"tenant_sarvam"},
			wantPage: types.PaginationResponse{Total: 1, Limit: 50, Offset: 0},
		},
		{
			name:     "an email no user has matches nothing",
			req:      admindto.ListTenantsRequest{Search: "nobody@example.com"},
			wantIDs:  []string{},
			wantPage: types.PaginationResponse{Total: 0, Limit: 50, Offset: 0},
		},
		{
			name:     "internal status filter",
			req:      admindto.ListTenantsRequest{InternalStatus: types.TenantInternalStatusTrialing},
			wantIDs:  []string{"tenant_acme_cloud", "tenant_sarvam"},
			wantPage: types.PaginationResponse{Total: 2, Limit: 50, Offset: 0},
		},
		{
			name:     "search and internal status must both match",
			req:      admindto.ListTenantsRequest{Search: "acme", InternalStatus: types.TenantInternalStatusActive},
			wantIDs:  []string{"tenant_acme"},
			wantPage: types.PaginationResponse{Total: 1, Limit: 50, Offset: 0},
		},
		{
			name:     "a page counts every match in its total",
			req:      admindto.ListTenantsRequest{Limit: 2, Offset: 1},
			wantIDs:  []string{"tenant_beta", "tenant_sarvam"},
			wantPage: types.PaginationResponse{Total: 4, Limit: 2, Offset: 1},
		},
		{
			name:     "an offset past the end gives an empty page",
			req:      admindto.ListTenantsRequest{Offset: 10},
			wantIDs:  []string{},
			wantPage: types.PaginationResponse{Total: 4, Limit: 50, Offset: 10},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTenantTestDeps(t)
			d.params.TenantRepo = listedTenantStore{InMemoryTenantStore: d.tenants, tenants: listTenantsFixture()}
			require.NoError(t, d.users.Create(context.Background(), user.NewUser("owner@sarvam.ai", "tenant_sarvam")))

			resp, err := newTestTenantService(d.params).ListTenants(context.Background(), tt.req)

			require.NoError(t, err)
			require.NotNil(t, resp)
			ids := make([]string, 0, len(resp.Items))
			for _, item := range resp.Items {
				ids = append(ids, item.ID)
			}
			assert.Equal(t, tt.wantIDs, ids)
			assert.Equal(t, tt.wantPage, resp.Pagination)
		})
	}
}

func TestListTenantsErrors(t *testing.T) {
	tests := []struct {
		name  string
		req   admindto.ListTenantsRequest
		setup func(d *tenantTestDeps)
		check func(error) bool
	}{
		{
			name:  "limit above 100",
			req:   admindto.ListTenantsRequest{Limit: 500},
			check: ierr.IsValidation,
		},
		{
			name: "listing tenants fails",
			setup: func(d *tenantTestDeps) {
				d.params.TenantRepo = listedTenantStore{
					InMemoryTenantStore: d.tenants,
					err:                 ierr.NewError("database unavailable").Mark(ierr.ErrDatabase),
				}
			},
			check: ierr.IsDatabase,
		},
		{
			name: "email lookup fails",
			req:  admindto.ListTenantsRequest{Search: "owner@sarvam.ai"},
			setup: func(d *tenantTestDeps) {
				d.params.TenantRepo = listedTenantStore{InMemoryTenantStore: d.tenants, tenants: listTenantsFixture()}
				d.params.UserRepo = failingEmailLookupStore{InMemoryUserStore: d.users}
			},
			check: ierr.IsDatabase,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTenantTestDeps(t)
			if tt.setup != nil {
				tt.setup(d)
			}

			resp, err := newTestTenantService(d.params).ListTenants(context.Background(), tt.req)

			require.Error(t, err)
			assert.True(t, tt.check(err))
			assert.Nil(t, resp)
		})
	}
}

// notFoundTenantStore reports every tenant as missing, the way the Postgres repository does.
type notFoundTenantStore struct {
	*testutil.InMemoryTenantStore
}

func (notFoundTenantStore) GetByID(context.Context, string) (*tenant.Tenant, error) {
	return nil, ierr.NewError("tenant not found").WithHint("Tenant not found").Mark(ierr.ErrNotFound)
}

func TestGetTenant(t *testing.T) {
	t.Run("existing tenant", func(t *testing.T) {
		d := newTenantTestDeps(t)
		ctx := context.Background()
		require.NoError(t, d.tenants.Create(ctx, &tenant.Tenant{ID: "tenant_other", Name: "Other Co"}))
		require.NoError(t, d.tenants.Create(ctx, &tenant.Tenant{
			ID:             "tenant_acme",
			Name:           "Acme Inc",
			BillingDetails: tenant.TenantBillingDetails{Email: "billing@acme.com"},
		}))

		resp, err := newTestTenantService(d.params).GetTenant(ctx, "tenant_acme")

		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "tenant_acme", resp.ID)
		assert.Equal(t, "Acme Inc", resp.Name)
		require.NotNil(t, resp.BillingDetails)
		assert.Equal(t, "billing@acme.com", resp.BillingDetails.Email)
	})

	t.Run("unknown tenant", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.params.TenantRepo = notFoundTenantStore{InMemoryTenantStore: d.tenants}

		resp, err := newTestTenantService(d.params).GetTenant(context.Background(), "tenant_missing")

		require.Error(t, err)
		assert.True(t, ierr.IsNotFound(err))
		assert.Nil(t, resp)
	})
}

type stubSelfBillingService struct {
	selfbilling.Service
	ctx           context.Context
	tenantID      string
	target        types.TenantInternalStatus
	change        selfbilling.TenantStatusChange
	resp          *tenant.Tenant
	err           error
	activeCreated []string
}

func (s *stubSelfBillingService) SetTenantStatus(ctx context.Context, tenantID string, change selfbilling.TenantStatusChange) (*tenant.Tenant, error) {
	s.ctx = ctx
	s.tenantID = tenantID
	s.target = change.Status
	s.change = change
	return s.resp, s.err
}

func (s *stubSelfBillingService) OnActiveTenantCreated(_ context.Context, tenantID, name, email string) {
	s.activeCreated = append(s.activeCreated, tenantID+"|"+name+"|"+email)
}

func TestUpdateTenantStatus(t *testing.T) {
	t.Run("delegates to self-billing and returns detail response", func(t *testing.T) {
		d := newTenantTestDeps(t)
		stub := &stubSelfBillingService{
			resp: &tenant.Tenant{
				ID:             "tenant_acme",
				Name:           "Acme Inc",
				Status:         types.StatusPublished,
				InternalStatus: types.TenantInternalStatusActive,
			},
		}
		svc := NewTenantService(d.params, stub, service.NewSettingsService(d.params))

		resp, err := svc.UpdateTenantStatus(context.Background(), "tenant_acme", admindto.UpdateTenantStatusRequest{
			InternalStatus: types.TenantInternalStatusActive,
		})

		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, "tenant_acme", stub.tenantID)
		assert.Equal(t, "tenant_acme", types.GetTenantID(stub.ctx))
		assert.Empty(t, types.GetEnvironmentID(stub.ctx))
		assert.Equal(t, types.TenantInternalStatusActive, stub.target)
		assert.Equal(t, types.TenantInternalStatusActive, resp.InternalStatus)
		assert.Equal(t, lo.ToPtr(false), resp.CloudSynced)
	})

	t.Run("reports cloud_synced when self-billing is configured", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.params.Config.Billing = config.BillingConfig{
			Enabled:       true,
			Region:        "us",
			APIHost:       "https://cloud.test/v1",
			APIKey:        "sk",
			DefaultPlanID: "plan_1",
			DashboardURL:  "https://us.app.test",
		}
		stub := &stubSelfBillingService{
			resp: &tenant.Tenant{ID: "tenant_acme", InternalStatus: types.TenantInternalStatusSuspended},
		}
		svc := NewTenantService(d.params, stub, service.NewSettingsService(d.params))

		resp, err := svc.UpdateTenantStatus(context.Background(), "tenant_acme", admindto.UpdateTenantStatusRequest{
			InternalStatus: types.TenantInternalStatusSuspended,
		})

		require.NoError(t, err)
		assert.Equal(t, lo.ToPtr(true), resp.CloudSynced)
	})

	t.Run("reports cloud_synced false when tenant belongs to another billing scope", func(t *testing.T) {
		d := newTenantTestDeps(t)
		d.params.Config.Billing = config.BillingConfig{
			Enabled:       true,
			Region:        "us",
			APIHost:       "https://cloud.test/v1",
			APIKey:        "sk",
			DefaultPlanID: "plan_1",
			DashboardURL:  "https://us.app.test",
			TenantScope:   "partner",
		}
		stub := &stubSelfBillingService{
			resp: &tenant.Tenant{
				ID:             "tenant_other",
				InternalStatus: types.TenantInternalStatusSuspended,
				BillingScope:   "",
			},
		}
		svc := NewTenantService(d.params, stub, service.NewSettingsService(d.params))

		resp, err := svc.UpdateTenantStatus(context.Background(), "tenant_other", admindto.UpdateTenantStatusRequest{
			InternalStatus: types.TenantInternalStatusSuspended,
		})

		require.NoError(t, err)
		assert.Equal(t, lo.ToPtr(false), resp.CloudSynced)
	})

	t.Run("passes the chosen trial length and plan to self-billing", func(t *testing.T) {
		d := newTenantTestDeps(t)
		stub := &stubSelfBillingService{
			resp: &tenant.Tenant{ID: "tenant_acme", InternalStatus: types.TenantInternalStatusTrialing},
		}
		svc := NewTenantService(d.params, stub, service.NewSettingsService(d.params))

		_, err := svc.UpdateTenantStatus(context.Background(), "tenant_acme", admindto.UpdateTenantStatusRequest{
			InternalStatus: types.TenantInternalStatusTrialing,
			TrialDays:      lo.ToPtr(30),
			PlanID:         "plan_custom",
		})

		require.NoError(t, err)
		assert.Equal(t, selfbilling.TenantStatusChange{
			Status:    types.TenantInternalStatusTrialing,
			TrialDays: 30,
			PlanID:    "plan_custom",
		}, stub.change)
	})

	t.Run("rejects invalid status before calling self-billing", func(t *testing.T) {
		d := newTenantTestDeps(t)
		stub := &stubSelfBillingService{}
		svc := NewTenantService(d.params, stub, service.NewSettingsService(d.params))

		resp, err := svc.UpdateTenantStatus(context.Background(), "tenant_acme", admindto.UpdateTenantStatusRequest{
			InternalStatus: "invalid",
		})

		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.Nil(t, resp)
		assert.Empty(t, stub.tenantID)
	})

	t.Run("propagates self-billing errors", func(t *testing.T) {
		d := newTenantTestDeps(t)
		stub := &stubSelfBillingService{
			err: ierr.NewError("cloud unavailable").Mark(ierr.ErrHTTPClient),
		}
		svc := NewTenantService(d.params, stub, service.NewSettingsService(d.params))

		resp, err := svc.UpdateTenantStatus(context.Background(), "tenant_acme", admindto.UpdateTenantStatusRequest{
			InternalStatus: types.TenantInternalStatusSuspended,
		})

		require.Error(t, err)
		assert.True(t, ierr.IsHTTPClient(err))
		assert.Nil(t, resp)
	})
}
