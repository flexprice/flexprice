package admin

import (
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// baseValidCreateTenantRequest returns a CreateTenantRequest that passes Validate,
// so tests can vary a single field in isolation.
func baseValidCreateTenantRequest() CreateTenantRequest {
	return CreateTenantRequest{TenantName: "Acme", Email: "owner@acme.com", Password: "chosen-by-operator"}
}

func TestCreateTenantRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		modify  func(r *CreateTenantRequest)
		wantErr bool
	}{
		{name: "valid request", modify: func(*CreateTenantRequest) {}},
		{name: "password of exactly 8 characters", modify: func(r *CreateTenantRequest) { r.Password = "12345678" }},
		{name: "missing tenant name", modify: func(r *CreateTenantRequest) { r.TenantName = "" }, wantErr: true},
		{name: "blank tenant name", modify: func(r *CreateTenantRequest) { r.TenantName = "   " }, wantErr: true},
		{name: "malformed email", modify: func(r *CreateTenantRequest) { r.Email = "owner-at-acme" }, wantErr: true},
		{name: "password of 7 characters", modify: func(r *CreateTenantRequest) { r.Password = "1234567" }, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := baseValidCreateTenantRequest()
			tc.modify(&req)

			err := req.Validate()
			if tc.wantErr {
				require.Error(t, err)
				assert.True(t, ierr.IsValidation(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCreateTenantRequest_ValidateNormalises(t *testing.T) {
	req := CreateTenantRequest{TenantName: "  Acme  ", Email: "  Owner@ACME.com ", Password: "chosen-by-operator"}

	require.NoError(t, req.Validate())
	assert.Equal(t, "Acme", req.TenantName)
	assert.Equal(t, "owner@acme.com", req.Email)
}

func TestListTenantsRequest_Validate(t *testing.T) {
	cases := []struct {
		name      string
		req       ListTenantsRequest
		wantLimit int
		wantErr   bool
	}{
		{name: "no values gives a page of 50", req: ListTenantsRequest{}, wantLimit: 50},
		{name: "limit above 100", req: ListTenantsRequest{Limit: 101}, wantErr: true},
		{name: "negative limit", req: ListTenantsRequest{Limit: -1}, wantErr: true},
		{name: "unknown internal status", req: ListTenantsRequest{InternalStatus: "deleted"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req

			err := req.Validate()
			if tc.wantErr {
				require.Error(t, err)
				assert.True(t, ierr.IsValidation(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantLimit, req.Limit)
		})
	}
}

func TestUpdateTenantStatusRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		req     *UpdateTenantStatusRequest
		wantErr bool
	}{
		{name: "active", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusActive}},
		{name: "trialing with trial days", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusTrialing, TrialDays: lo.ToPtr(30)}},
		{name: "trialing with longest trial", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusTrialing, TrialDays: lo.ToPtr(maxTrialDays)}},
		{name: "trialing with plan and trial days", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusTrialing, TrialDays: lo.ToPtr(14), PlanID: "plan_custom"}},
		{name: "trialing with plan but no trial days", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusTrialing, PlanID: "plan_custom"}, wantErr: true},
		{name: "plan with active", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusActive, PlanID: "plan_custom"}, wantErr: true},
		{name: "zero trial days", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusTrialing, TrialDays: lo.ToPtr(0)}, wantErr: true},
		{name: "trial days over the cap", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusTrialing, TrialDays: lo.ToPtr(maxTrialDays + 1)}, wantErr: true},
		{name: "trial days with active", req: &UpdateTenantStatusRequest{InternalStatus: types.TenantInternalStatusActive, TrialDays: lo.ToPtr(30)}, wantErr: true},
		{name: "unknown status", req: &UpdateTenantStatusRequest{InternalStatus: "deleted"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr {
				require.Error(t, err)
				assert.True(t, ierr.IsValidation(err))
				return
			}
			require.NoError(t, err)
		})
	}
}
