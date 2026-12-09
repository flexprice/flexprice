package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/flexprice/flexprice/internal/api/admin/v1"
	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEnvironmentService struct {
	req  admindto.CreateEnvironmentRequest
	resp *admindto.EnvironmentResponse
	err  error

	listTenantID string
	listResp     *admindto.ListEnvironmentsResponse
	listErr      error
}

func (f *fakeEnvironmentService) CreateEnvironment(_ context.Context, req admindto.CreateEnvironmentRequest) (*admindto.EnvironmentResponse, error) {
	f.req = req
	return f.resp, f.err
}

func (f *fakeEnvironmentService) ListEnvironments(_ context.Context, tenantID string) (*admindto.ListEnvironmentsResponse, error) {
	f.listTenantID = tenantID
	return f.listResp, f.listErr
}

type fakeTenantService struct {
	called bool
	req    admindto.CreateTenantRequest
	resp   *admindto.CreateTenantResponse
	err    error

	listCalled bool
	listResp   *admindto.ListTenantsResponse
	listErr    error

	getID   string
	getResp *admindto.TenantDetailResponse
	getErr  error

	updateStatusID   string
	updateStatusReq  admindto.UpdateTenantStatusRequest
	updateStatusResp *admindto.TenantDetailResponse
	updateStatusErr  error
}

func (f *fakeTenantService) CreateTenant(_ context.Context, req admindto.CreateTenantRequest) (*admindto.CreateTenantResponse, error) {
	f.called = true
	f.req = req
	return f.resp, f.err
}

func (f *fakeTenantService) ListTenants(_ context.Context, _ admindto.ListTenantsRequest) (*admindto.ListTenantsResponse, error) {
	f.listCalled = true
	return f.listResp, f.listErr
}

func (f *fakeTenantService) GetTenant(_ context.Context, tenantID string) (*admindto.TenantDetailResponse, error) {
	f.getID = tenantID
	return f.getResp, f.getErr
}

func (f *fakeTenantService) UpdateTenantStatus(_ context.Context, tenantID string, req admindto.UpdateTenantStatusRequest) (*admindto.TenantDetailResponse, error) {
	f.updateStatusID = tenantID
	f.updateStatusReq = req
	return f.updateStatusResp, f.updateStatusErr
}

func newTestServer(environments *fakeEnvironmentService) *Server {
	return newTestServerWith(environments, &fakeTenantService{})
}

func newTestServerWith(environments *fakeEnvironmentService, tenants *fakeTenantService) *Server {
	return NewRouter(Handlers{
		Health:      v1.NewHealthHandler(),
		Environment: v1.NewEnvironmentHandler(environments),
		Tenant:      v1.NewTenantHandler(tenants),
	}, nil, "test-secret")
}

func postTenant(server *Server, body, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/tenants", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set(secretHeader, secret)
	}
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	return rec
}

func TestCORSPreflightAllowsDashboard(t *testing.T) {
	server := newTestServer(&fakeEnvironmentService{})
	req := httptest.NewRequest(http.MethodOptions, "/v1/tenants", nil)
	req.Header.Set("Origin", "https://admin-dashboard-prod-usw1.tail2511f3.ts.net")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	req.Header.Set("Access-Control-Request-Headers", "x-admin-secret,content-type")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Headers"))
}

func TestHealth(t *testing.T) {
	server := newTestServer(&fakeEnvironmentService{})

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/health", nil)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{"status":"ok"}`, rec.Body.String())
	}
}

func TestCreateEnvironment(t *testing.T) {
	fake := &fakeEnvironmentService{
		resp: &admindto.EnvironmentResponse{
			ID:       "env_1",
			Name:     "Production",
			Type:     types.EnvironmentProduction,
			TenantID: "ten_1",
		},
	}
	server := newTestServer(fake)

	body := []byte(`{"name":"Production","type":"production","email":"owner@example.com"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/environments", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(secretHeader, "test-secret")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, "Production", fake.req.Name)
	require.Equal(t, "owner@example.com", fake.req.Email)

	var resp admindto.EnvironmentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "env_1", resp.ID)
	require.Equal(t, "ten_1", resp.TenantID)
	require.Equal(t, types.EnvironmentProduction, resp.Type)
}

func TestCreateEnvironmentValidation(t *testing.T) {
	fake := &fakeEnvironmentService{
		err: ierr.NewError("tenant_id or email is required").Mark(ierr.ErrValidation),
	}
	server := newTestServer(fake)

	req := httptest.NewRequest(http.MethodPost, "/v1/environments", bytes.NewReader([]byte(`{"name":"Production","type":"production"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(secretHeader, "test-secret")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestCreateEnvironmentUnauthorized(t *testing.T) {
	server := newTestServer(&fakeEnvironmentService{})
	body := []byte(`{"name":"Production","type":"production","tenant_id":"ten_1"}`)

	for _, header := range []string{"", "wrong-secret"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/environments", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if header != "" {
			req.Header.Set(secretHeader, header)
		}
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
	}
}

func TestMe(t *testing.T) {
	tests := []struct {
		name       string
		secret     string
		wantStatus int
		wantBody   string
	}{
		{name: "accepted secret", secret: "test-secret", wantStatus: http.StatusOK, wantBody: `{"ok": true}`},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewRouter(Handlers{Health: v1.NewHealthHandler(), Me: v1.NewMeHandler()}, nil, "test-secret")

			req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			if tt.wantBody != "" {
				assert.JSONEq(t, tt.wantBody, rec.Body.String())
			}
		})
	}
}

func TestEmptySecretFailsClosed(t *testing.T) {
	server := NewRouter(Handlers{
		Health:      v1.NewHealthHandler(),
		Environment: v1.NewEnvironmentHandler(&fakeEnvironmentService{}),
	}, nil, "")
	req := httptest.NewRequest(http.MethodPost, "/v1/environments", bytes.NewReader([]byte(`{"name":"Production","type":"production","tenant_id":"ten_1"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(secretHeader, "anything")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestPublicRouteNotMounted(t *testing.T) {
	server := newTestServer(&fakeEnvironmentService{})
	req := httptest.NewRequest(http.MethodGet, "/v1/customers", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCreateTenant(t *testing.T) {
	fake := &fakeTenantService{
		resp: &admindto.CreateTenantResponse{
			TenantID:   "tenant_1",
			TenantName: "Acme",
			UserID:     "user_1",
			Email:      "owner@acme.com",
			Environments: []*admindto.EnvironmentResponse{
				{ID: "env_1", Name: "Sandbox", Type: types.EnvironmentDevelopment, TenantID: "tenant_1"},
			},
		},
	}
	server := newTestServerWith(&fakeEnvironmentService{}, fake)

	rec := postTenant(server, `{"tenant_name":"Acme","email":"owner@acme.com","password":"chosen-by-operator","create_production":true}`, "test-secret")

	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, admindto.CreateTenantRequest{
		TenantName:       "Acme",
		Email:            "owner@acme.com",
		Password:         "chosen-by-operator",
		CreateProduction: true,
	}, fake.req)

	var resp admindto.CreateTenantResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "tenant_1", resp.TenantID)
	assert.Equal(t, "user_1", resp.UserID)
	require.Len(t, resp.Environments, 1)
	assert.Equal(t, "env_1", resp.Environments[0].ID)
	assert.NotContains(t, rec.Body.String(), "chosen-by-operator")
}

func TestCreateTenantErrors(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		secret     string
		serviceErr error
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "missing secret",
			body:       `{"tenant_name":"Acme","email":"owner@acme.com","password":"chosen-by-operator"}`,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "wrong secret",
			body:       `{"tenant_name":"Acme","email":"owner@acme.com","password":"chosen-by-operator"}`,
			secret:     "wrong-secret",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "malformed body",
			body:       `{"tenant_name":`,
			secret:     "test-secret",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "email already in use",
			body:       `{"tenant_name":"Acme","email":"owner@acme.com","password":"chosen-by-operator"}`,
			secret:     "test-secret",
			serviceErr: ierr.NewError("email already in use").Mark(ierr.ErrAlreadyExists),
			wantStatus: http.StatusConflict,
			wantCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeTenantService{err: tt.serviceErr}
			server := newTestServerWith(&fakeEnvironmentService{}, fake)

			rec := postTenant(server, tt.body, tt.secret)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, fake.called)
		})
	}
}

func TestListTenantsRoute(t *testing.T) {
	tests := []struct {
		name       string
		secret     string
		wantStatus int
		wantCalled bool
	}{
		{name: "with the secret", secret: "test-secret", wantStatus: http.StatusOK, wantCalled: true},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeTenantService{listResp: &admindto.ListTenantsResponse{Items: []*admindto.TenantResponse{}}}
			server := newTestServerWith(&fakeEnvironmentService{}, fake)

			req := httptest.NewRequest(http.MethodGet, "/v1/tenants?search=acme", nil)
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, fake.listCalled)
		})
	}
}

func TestGetTenantRoute(t *testing.T) {
	tests := []struct {
		name       string
		secret     string
		wantStatus int
		wantID     string
	}{
		{name: "with the secret", secret: "test-secret", wantStatus: http.StatusOK, wantID: "tenant_1"},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeTenantService{getResp: &admindto.TenantDetailResponse{TenantResponse: admindto.TenantResponse{ID: "tenant_1"}}}
			server := newTestServerWith(&fakeEnvironmentService{}, fake)

			req := httptest.NewRequest(http.MethodGet, "/v1/tenants/tenant_1", nil)
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantID, fake.getID)
		})
	}
}

func TestListEnvironmentsRoute(t *testing.T) {
	tests := []struct {
		name         string
		secret       string
		wantStatus   int
		wantTenantID string
	}{
		{name: "with the secret", secret: "test-secret", wantStatus: http.StatusOK, wantTenantID: "tenant_1"},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeEnvironmentService{listResp: &admindto.ListEnvironmentsResponse{Items: []*admindto.EnvironmentResponse{}}}
			server := newTestServer(fake)

			req := httptest.NewRequest(http.MethodGet, "/v1/tenants/tenant_1/environments", nil)
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantTenantID, fake.listTenantID)
		})
	}
}

type fakeUserService struct {
	called bool
	req    admindto.AddUserRequest
	resp   *admindto.UserResponse
	err    error

	removeCalled bool
	removeReq    admindto.RemoveUserRequest
	removeResp   *admindto.RemoveUserResponse
	removeErr    error

	listTenantID string
	listResp     *admindto.ListUsersResponse
	listErr      error
}

func (f *fakeUserService) AddUser(_ context.Context, req admindto.AddUserRequest) (*admindto.UserResponse, error) {
	f.called = true
	f.req = req
	return f.resp, f.err
}

func (f *fakeUserService) RemoveUser(_ context.Context, req admindto.RemoveUserRequest) (*admindto.RemoveUserResponse, error) {
	f.removeCalled = true
	f.removeReq = req
	return f.removeResp, f.removeErr
}

func (f *fakeUserService) ListUsersForTenant(_ context.Context, tenantID string) (*admindto.ListUsersResponse, error) {
	f.listTenantID = tenantID
	return f.listResp, f.listErr
}

func newUserTestServer(users *fakeUserService) *Server {
	return NewRouter(Handlers{
		Health:      v1.NewHealthHandler(),
		Environment: v1.NewEnvironmentHandler(&fakeEnvironmentService{}),
		Tenant:      v1.NewTenantHandler(&fakeTenantService{}),
		User:        v1.NewUserHandler(users),
	}, nil, "test-secret")
}

func postUser(server *Server, body, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/users", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set(secretHeader, secret)
	}
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	return rec
}

func TestAddUser(t *testing.T) {
	fake := &fakeUserService{
		resp: &admindto.UserResponse{
			UserID:   "user_1",
			Email:    "teammate@acme.com",
			TenantID: "tenant_1",
			Roles:    []string{"all_writer"},
		},
	}
	server := newUserTestServer(fake)

	rec := postUser(server, `{"tenant_id":"tenant_1","email":"teammate@acme.com","password":"chosen-by-operator","role":"all_writer"}`, "test-secret")

	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, admindto.AddUserRequest{
		TenantID: "tenant_1",
		Email:    "teammate@acme.com",
		Password: "chosen-by-operator",
		Role:     "all_writer",
	}, fake.req)

	var resp admindto.UserResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "user_1", resp.UserID)
	assert.Equal(t, "tenant_1", resp.TenantID)
	assert.Equal(t, []string{"all_writer"}, resp.Roles)
	assert.NotContains(t, rec.Body.String(), "chosen-by-operator")
}

func TestAddUserErrors(t *testing.T) {
	body := `{"tenant_id":"tenant_1","email":"teammate@acme.com","password":"chosen-by-operator"}`
	tests := []struct {
		name       string
		body       string
		secret     string
		serviceErr error
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "missing secret",
			body:       body,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "malformed body",
			body:       `{"tenant_id":`,
			secret:     "test-secret",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown tenant",
			body:       body,
			secret:     "test-secret",
			serviceErr: ierr.NewError("tenant not found").Mark(ierr.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantCalled: true,
		},
		{
			name:       "email already in use",
			body:       body,
			secret:     "test-secret",
			serviceErr: ierr.NewError("email already in use").Mark(ierr.ErrAlreadyExists),
			wantStatus: http.StatusConflict,
			wantCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeUserService{err: tt.serviceErr}
			server := newUserTestServer(fake)

			rec := postUser(server, tt.body, tt.secret)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, fake.called)
		})
	}
}

func TestListUsersForTenantRoute(t *testing.T) {
	tests := []struct {
		name         string
		secret       string
		wantStatus   int
		wantTenantID string
	}{
		{name: "with the secret", secret: "test-secret", wantStatus: http.StatusOK, wantTenantID: "tenant_1"},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeUserService{listResp: &admindto.ListUsersResponse{Items: []*admindto.TenantUserResponse{}}}
			server := newUserTestServer(fake)

			req := httptest.NewRequest(http.MethodGet, "/v1/tenants/tenant_1/users", nil)
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantTenantID, fake.listTenantID)
		})
	}
}

type fakeSettingsService struct {
	called bool
	req    admindto.UpdateTenantConfigRequest
	resp   *admindto.TenantConfigResponse
	err    error

	listTenantID string
	listResp     *admindto.ListSettingsResponse
	listErr      error

	getTenantID      string
	getEnvironmentID string
	getKey           types.SettingKey
	updateReq        admindto.UpdateSettingRequest
}

func (f *fakeSettingsService) UpdateTenantConfig(_ context.Context, req admindto.UpdateTenantConfigRequest) (*admindto.TenantConfigResponse, error) {
	f.called = true
	f.req = req
	return f.resp, f.err
}

func (f *fakeSettingsService) ListTenantSettings(_ context.Context, tenantID, _ string) (*admindto.ListSettingsResponse, error) {
	f.listTenantID = tenantID
	return f.listResp, f.listErr
}

func (f *fakeSettingsService) UpdateTenantSetting(_ context.Context, tenantID, environmentID string, key types.SettingKey, req admindto.UpdateSettingRequest) (*admindto.SettingResponse, error) {
	f.getTenantID, f.getEnvironmentID, f.getKey, f.updateReq = tenantID, environmentID, key, req
	return &admindto.SettingResponse{Key: key}, nil
}

func newSettingsTestServer(settings *fakeSettingsService) *Server {
	return NewRouter(Handlers{
		Health:      v1.NewHealthHandler(),
		Environment: v1.NewEnvironmentHandler(&fakeEnvironmentService{}),
		Tenant:      v1.NewTenantHandler(&fakeTenantService{}),
		User:        v1.NewUserHandler(&fakeUserService{}),
		Settings:    v1.NewSettingsHandler(settings),
	}, nil, "test-secret")
}

func putSetting(server *Server, key, body, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/v1/settings/"+key, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set(secretHeader, secret)
	}
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	return rec
}

func TestUpdateTenantConfig(t *testing.T) {
	fake := &fakeSettingsService{
		resp: &admindto.TenantConfigResponse{TenantID: "tenant_1", Production: 2, Development: 5, MaxUsers: 20},
	}
	server := newSettingsTestServer(fake)

	rec := putSetting(server, "tenant_config", `{"tenant_id":"tenant_1","value":{"max_users":20}}`, "test-secret")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "tenant_1", fake.req.TenantID)
	require.NotNil(t, fake.req.Value.MaxUsers)
	assert.Equal(t, 20, *fake.req.Value.MaxUsers)
	assert.Nil(t, fake.req.Value.Production, "a limit left out must reach the service as not sent")
	assert.Nil(t, fake.req.Value.Development, "a limit left out must reach the service as not sent")
	assert.JSONEq(t, `{"tenant_id":"tenant_1","production":2,"development":5,"max_users":20}`, rec.Body.String())
}

func TestUpdateTenantConfigErrors(t *testing.T) {
	body := `{"tenant_id":"tenant_1","value":{"development":5}}`
	tests := []struct {
		name       string
		body       string
		secret     string
		serviceErr error
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "missing secret",
			body:       body,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "malformed body",
			body:       `{"tenant_id":`,
			secret:     "test-secret",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown tenant",
			body:       body,
			secret:     "test-secret",
			serviceErr: ierr.NewError("tenant not found").Mark(ierr.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSettingsService{err: tt.serviceErr}
			server := newSettingsTestServer(fake)

			rec := putSetting(server, "tenant_config", tt.body, tt.secret)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, fake.called)
		})
	}
}

func TestOnlyTenantConfigIsExposed(t *testing.T) {
	fake := &fakeSettingsService{}
	server := newSettingsTestServer(fake)

	rec := putSetting(server, "invoice_config", `{"tenant_id":"tenant_1","value":{}}`, "test-secret")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.False(t, fake.called)
}

func postRemoveUser(server *Server, body, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/users/remove", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set(secretHeader, secret)
	}
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	return rec
}

func TestRemoveUser(t *testing.T) {
	fake := &fakeUserService{
		removeResp: &admindto.RemoveUserResponse{UserID: "user_1", Email: "teammate@acme.com", TenantID: "tenant_1", Status: "archived"},
	}
	server := newUserTestServer(fake)

	rec := postRemoveUser(server, `{"tenant_id":"tenant_1","email":"teammate@acme.com"}`, "test-secret")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, admindto.RemoveUserRequest{TenantID: "tenant_1", Email: "teammate@acme.com"}, fake.removeReq)
	assert.JSONEq(t, `{"user_id":"user_1","email":"teammate@acme.com","tenant_id":"tenant_1","status":"archived"}`, rec.Body.String())
}

func TestRemoveUserErrors(t *testing.T) {
	body := `{"tenant_id":"tenant_1","email":"teammate@acme.com"}`
	tests := []struct {
		name       string
		body       string
		secret     string
		serviceErr error
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "missing secret",
			body:       body,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "malformed body",
			body:       `{"tenant_id":`,
			secret:     "test-secret",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "user not in this tenant",
			body:       body,
			secret:     "test-secret",
			serviceErr: ierr.NewError("user not found in this tenant").Mark(ierr.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantCalled: true,
		},
		{
			name:       "service account",
			body:       body,
			secret:     "test-secret",
			serviceErr: ierr.NewError("only human users can be removed").Mark(ierr.ErrValidation),
			wantStatus: http.StatusBadRequest,
			wantCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeUserService{removeErr: tt.serviceErr}
			server := newUserTestServer(fake)

			rec := postRemoveUser(server, tt.body, tt.secret)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantCalled, fake.removeCalled)
		})
	}
}

func TestListTenantSettingsRoute(t *testing.T) {
	tests := []struct {
		name         string
		secret       string
		wantStatus   int
		wantTenantID string
	}{
		{name: "with the secret", secret: "test-secret", wantStatus: http.StatusOK, wantTenantID: "tenant_1"},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSettingsService{listResp: &admindto.ListSettingsResponse{Items: []*admindto.SettingResponse{}}}
			server := newSettingsTestServer(fake)

			req := httptest.NewRequest(http.MethodGet, "/v1/tenants/tenant_1/settings", nil)
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantTenantID, fake.listTenantID)
		})
	}
}

func TestUpdateTenantSettingRoute(t *testing.T) {
	fake := &fakeSettingsService{}
	server := newSettingsTestServer(fake)

	req := httptest.NewRequest(http.MethodPut, "/v1/tenants/tenant_1/settings/invoice_config",
		strings.NewReader(`{"environment_id": "env_1", "value": {"prefix": "ACME"}}`))
	req.Header.Set(secretHeader, "test-secret")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "tenant_1", fake.getTenantID)
	assert.Equal(t, "env_1", fake.getEnvironmentID)
	assert.Equal(t, types.SettingKeyInvoiceConfig, fake.getKey)
}

func TestUpdateTenantStatusRoute(t *testing.T) {
	tests := []struct {
		name         string
		secret       string
		wantStatus   int
		wantTenantID string
	}{
		{name: "with the secret", secret: "test-secret", wantStatus: http.StatusOK, wantTenantID: "tenant_1"},
		{name: "missing secret", wantStatus: http.StatusUnauthorized},
		{name: "wrong secret", secret: "wrong-secret", wantStatus: http.StatusUnauthorized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeTenantService{
				updateStatusResp: &admindto.TenantDetailResponse{
					TenantResponse: admindto.TenantResponse{ID: "tenant_1", InternalStatus: types.TenantInternalStatusActive},
				},
			}
			server := newTestServerWith(&fakeEnvironmentService{}, fake)

			req := httptest.NewRequest(http.MethodPut, "/v1/tenants/tenant_1/status",
				strings.NewReader(`{"internal_status":"active"}`))
			req.Header.Set("Content-Type", "application/json")
			if tt.secret != "" {
				req.Header.Set(secretHeader, tt.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantTenantID, fake.updateStatusID)
			if tt.wantTenantID != "" {
				assert.Equal(t, types.TenantInternalStatusActive, fake.updateStatusReq.InternalStatus)
			}
		})
	}
}
