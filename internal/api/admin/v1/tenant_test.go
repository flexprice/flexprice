package v1

import (
	"context"
	"net/http"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto/admin"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTenantService struct {
	called bool
	req    admin.CreateTenantRequest
	resp   *admin.CreateTenantResponse
	err    error

	listCalled bool
	listReq    admin.ListTenantsRequest
	listResp   *admin.ListTenantsResponse
	listErr    error

	getID   string
	getResp *admin.TenantDetailResponse
	getErr  error

	updateStatusCalled bool
	updateStatusID     string
	updateStatusReq    admin.UpdateTenantStatusRequest
	updateStatusResp   *admin.TenantDetailResponse
	updateStatusErr    error
}

func (s *stubTenantService) CreateTenant(_ context.Context, req admin.CreateTenantRequest) (*admin.CreateTenantResponse, error) {
	s.called = true
	s.req = req
	return s.resp, s.err
}

func (s *stubTenantService) ListTenants(_ context.Context, req admin.ListTenantsRequest) (*admin.ListTenantsResponse, error) {
	s.listCalled = true
	s.listReq = req
	return s.listResp, s.listErr
}

func (s *stubTenantService) GetTenant(_ context.Context, tenantID string) (*admin.TenantDetailResponse, error) {
	s.getID = tenantID
	return s.getResp, s.getErr
}

func (s *stubTenantService) UpdateTenantStatus(_ context.Context, tenantID string, req admin.UpdateTenantStatusRequest) (*admin.TenantDetailResponse, error) {
	s.updateStatusCalled = true
	s.updateStatusID = tenantID
	s.updateStatusReq = req
	return s.updateStatusResp, s.updateStatusErr
}

func TestListTenants_Success(t *testing.T) {
	stub := &stubTenantService{listResp: &admin.ListTenantsResponse{Items: []*admin.TenantResponse{}}}
	router := setupAdminRouter(http.MethodGet, "/v1/tenants", NewTenantHandler(stub).ListTenants)

	w := doAdminRequest(router, http.MethodGet, "/v1/tenants?search=Sarvam+AI&internal_status=active&limit=10&offset=20", "")

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, admin.ListTenantsRequest{
		Search:         "Sarvam AI",
		InternalStatus: types.TenantInternalStatusActive,
		Limit:          10,
		Offset:         20,
	}, stub.listReq)
}

func TestListTenants_Errors(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		wantStatus int
	}{
		{name: "limit that is not a number", query: "?limit=ten", wantStatus: http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubTenantService{}
			router := setupAdminRouter(http.MethodGet, "/v1/tenants", NewTenantHandler(stub).ListTenants)

			w := doAdminRequest(router, http.MethodGet, "/v1/tenants"+tc.query, "")

			assert.Equal(t, tc.wantStatus, w.Code)
			assert.False(t, stub.listCalled)
		})
	}
}

const tenantStatusRoute = "/v1/tenants/:tenant_id/status"

func TestUpdateTenantStatus_Errors(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "malformed body", body: `{"internal_status":`, wantStatus: http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubTenantService{}
			router := setupAdminRouter(http.MethodPut, tenantStatusRoute, NewTenantHandler(stub).UpdateTenantStatus)

			w := doAdminRequest(router, http.MethodPut, "/v1/tenants/tenant_1/status", tc.body)

			assert.Equal(t, tc.wantStatus, w.Code)
			assert.False(t, stub.updateStatusCalled)
		})
	}
}
