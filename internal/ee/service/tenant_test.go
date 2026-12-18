package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type TenantServiceSuite struct {
	testutil.BaseServiceTestSuite
	tenantService TenantService // Pointer to the concrete implementation
	tenantRepo    *testutil.InMemoryTenantStore
}

func TestTenantService(t *testing.T) {
	suite.Run(t, new(TenantServiceSuite))
}

func (s *TenantServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

func (s *TenantServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.tenantRepo.Clear()
}

func (s *TenantServiceSuite) setupService() {
	s.tenantRepo = s.GetStores().TenantRepo.(*testutil.InMemoryTenantStore)

	s.tenantService = NewTenantService(ServiceParams{
		Logger:           s.GetLogger(),
		Config:           s.GetConfig(),
		DB:               s.GetDB(),
		SubRepo:          s.GetStores().SubscriptionRepo,
		PlanRepo:         s.GetStores().PlanRepo,
		PriceRepo:        s.GetStores().PriceRepo,
		EventRepo:        s.GetStores().EventRepo,
		MeterRepo:        s.GetStores().MeterRepo,
		CustomerRepo:     s.GetStores().CustomerRepo,
		InvoiceRepo:      s.GetStores().InvoiceRepo,
		EntitlementRepo:  s.GetStores().EntitlementRepo,
		EnvironmentRepo:  s.GetStores().EnvironmentRepo,
		FeatureRepo:      s.GetStores().FeatureRepo,
		TenantRepo:       s.GetStores().TenantRepo,
		UserRepo:         s.GetStores().UserRepo,
		AuthRepo:         s.GetStores().AuthRepo,
		WalletRepo:       s.GetStores().WalletRepo,
		PaymentRepo:      s.GetStores().PaymentRepo,
		EventPublisher:   s.GetPublisher(),
		WebhookPublisher: s.GetWebhookPublisher(),
	})
}

const (
	accessTestTargetTenantID   = "tenant-target"
	accessTestOperatorTenantID = "tenant-operator"
)

func (s *TenantServiceSuite) setupTestData() {
	_ = s.tenantRepo.Create(s.GetContext(), &tenant.Tenant{
		ID:             accessTestTargetTenantID,
		Name:           "Target Tenant",
		InternalStatus: types.TenantInternalStatusTrialing,
	})
}

func (s *TenantServiceSuite) TestCreateTenant() {
	testCases := []struct {
		name          string
		request       dto.CreateTenantRequest
		expectedError bool
		expectedName  string
	}{
		{
			name: "valid_tenant",
			request: dto.CreateTenantRequest{
				Name: "New Tenant",
			},
			expectedError: false,
			expectedName:  "New Tenant",
		},
		{
			name: "valid_tenant_with_metadata",
			request: dto.CreateTenantRequest{
				Name: "Metadata Tenant",
				Metadata: map[string]string{
					"signup_source": "partner_portal",
				},
			},
			expectedError: false,
			expectedName:  "Metadata Tenant",
		},
		{
			name: "invalid_tenant",
			request: dto.CreateTenantRequest{
				Name: "",
			},
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Call the service method
			resp, err := s.tenantService.CreateTenant(s.GetContext(), tc.request)

			// Assert results
			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(tc.expectedName, resp.Name)

				if tc.request.Metadata != nil {
					createdTenant, err := s.tenantRepo.GetByID(s.GetContext(), resp.ID)
					s.NoError(err)
					s.Equal(tc.request.Metadata, map[string]string(createdTenant.Metadata))
					s.Equal(tc.request.Metadata, map[string]string(*resp.Metadata))
				}
			}
		})
	}
}

func (s *TenantServiceSuite) TestGetTenantByID() {
	_ = s.tenantRepo.Create(s.GetContext(), &tenant.Tenant{
		ID:   "tenant-1",
		Name: "Test Tenant",
	})

	testCases := []struct {
		name          string
		id            string
		expectedError bool
		expectedName  string
	}{
		{
			name:          "tenant_found",
			id:            "tenant-1",
			expectedError: false,
			expectedName:  "Test Tenant",
		},
		{
			name:          "tenant_not_found",
			id:            "nonexistent-id",
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Call the service method
			resp, err := s.tenantService.GetTenantByID(s.GetContext(), tc.id)

			// Assert results
			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(tc.expectedName, resp.Name)
			}
		})
	}
}

func (s *TenantServiceSuite) TestGetTenantWithBillingDetails() {
	// Create tenant with billing details
	tenantWithBilling := &tenant.Tenant{
		ID:   "tenant-with-billing",
		Name: "Billing Tenant",
		BillingDetails: tenant.TenantBillingDetails{
			Email:     "billing@example.com",
			HelpEmail: "help@example.com",
			Phone:     "+1-555-987-6543",
			Address: tenant.TenantAddress{
				Line1:      "456 Market Street",
				Line2:      "Floor 3",
				City:       "San Francisco",
				State:      "CA",
				PostalCode: "94105",
				Country:    "US",
			},
		},
	}
	err := s.tenantRepo.Create(s.GetContext(), tenantWithBilling)
	s.NoError(err)

	// Create tenant without billing details
	tenantWithoutBilling := &tenant.Tenant{
		ID:   "tenant-without-billing",
		Name: "No Billing Tenant",
		BillingDetails: tenant.TenantBillingDetails{
			Email:     "",
			HelpEmail: "",
			Phone:     "",
			Address: tenant.TenantAddress{
				Line1:      "",
				Line2:      "",
				City:       "",
				State:      "",
				PostalCode: "",
				Country:    "",
			},
		},
	}
	err = s.tenantRepo.Create(s.GetContext(), tenantWithoutBilling)
	s.NoError(err)

	testCases := []struct {
		name                string
		id                  string
		expectedError       bool
		expectedName        string
		expectedBillingInfo bool
		expectedEmail       string
		expectedPhone       string
		expectedCountry     string
	}{
		{
			name:                "tenant_with_billing_details",
			id:                  "tenant-with-billing",
			expectedError:       false,
			expectedName:        "Billing Tenant",
			expectedBillingInfo: true,
			expectedEmail:       "billing@example.com",
			expectedPhone:       "+1-555-987-6543",
			expectedCountry:     "US",
		},
		{
			name:                "tenant_without_billing_details",
			id:                  "tenant-without-billing",
			expectedError:       false,
			expectedName:        "No Billing Tenant",
			expectedBillingInfo: true,
			expectedEmail:       "",
			expectedPhone:       "",
			expectedCountry:     "",
		},
		{
			name:          "tenant_not_found",
			id:            "nonexistent-tenant",
			expectedError: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Call the service method
			resp, err := s.tenantService.GetTenantByID(s.GetContext(), tc.id)

			// Assert results
			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(tc.expectedName, resp.Name)

				if tc.expectedBillingInfo {
					s.Equal(tc.expectedEmail, resp.BillingDetails.Email)
					s.Equal(tc.expectedPhone, resp.BillingDetails.Phone)
					s.Equal(tc.expectedCountry, resp.BillingDetails.Address.Country)
				}
			}
		})
	}
}

func (s *TenantServiceSuite) TestUpdateTenantBillingDetails() {
	stored := tenant.TenantBillingDetails{
		Email:     "billing@example.com",
		HelpEmail: "help@example.com",
		Phone:     "+1-555-987-6543",
		Address: tenant.TenantAddress{
			Line1:      "456 Market Street",
			Line2:      "Floor 3",
			City:       "San Francisco",
			State:      "CA",
			PostalCode: "94105",
			Country:    "US",
		},
	}

	testCases := []struct {
		name     string
		request  dto.UpdateTenantRequest
		expected func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails
	}{
		{
			name:     "nil_billing_details_keeps_stored_values",
			request:  dto.UpdateTenantRequest{Name: lo.ToPtr("Renamed")},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails { return b },
		},
		{
			name: "omitted_email_is_kept",
			request: dto.UpdateTenantRequest{BillingDetails: &dto.UpdateTenantBillingDetails{
				Phone: lo.ToPtr("+1-555-000-0000"),
			}},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails {
				b.Phone = "+1-555-000-0000"
				return b
			},
		},
		{
			name: "new_email_replaces_stored_email",
			request: dto.UpdateTenantRequest{BillingDetails: &dto.UpdateTenantBillingDetails{
				Email: lo.ToPtr("finance@example.com"),
			}},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails {
				b.Email = "finance@example.com"
				return b
			},
		},
		{
			name: "empty_email_clears_stored_email",
			request: dto.UpdateTenantRequest{BillingDetails: &dto.UpdateTenantBillingDetails{
				Email: lo.ToPtr(""),
			}},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails {
				b.Email = ""
				return b
			},
		},
		{
			name: "omitted_address_fields_are_kept",
			request: dto.UpdateTenantRequest{BillingDetails: &dto.UpdateTenantBillingDetails{
				Address: &dto.UpdateTenantAddress{City: lo.ToPtr("Oakland")},
			}},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails {
				b.Address.City = "Oakland"
				return b
			},
		},
		{
			name: "empty_address_line_clears_only_that_line",
			request: dto.UpdateTenantRequest{BillingDetails: &dto.UpdateTenantBillingDetails{
				Address: &dto.UpdateTenantAddress{Line2: lo.ToPtr("")},
			}},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails {
				b.Address.Line2 = ""
				return b
			},
		},
		{
			name: "empty_country_clears_country",
			request: dto.UpdateTenantRequest{BillingDetails: &dto.UpdateTenantBillingDetails{
				Address: &dto.UpdateTenantAddress{Country: lo.ToPtr("")},
			}},
			expected: func(b tenant.TenantBillingDetails) tenant.TenantBillingDetails {
				b.Address.Country = ""
				return b
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			id := "tenant-update-" + tc.name
			s.NoError(s.tenantRepo.Create(s.GetContext(), &tenant.Tenant{
				ID:             id,
				Name:           "Billing Tenant",
				BillingDetails: stored,
			}))

			resp, err := s.tenantService.UpdateTenant(s.GetContext(), id, tc.request)
			s.NoError(err)
			s.NotNil(resp)

			updated, err := s.tenantRepo.GetByID(s.GetContext(), id)
			s.NoError(err)
			s.Equal(tc.expected(stored), updated.BillingDetails)
		})
	}
}

func (s *TenantServiceSuite) TestUpdateTenantRejectsInvalidCountry() {
	id := "tenant-update-invalid-country"
	s.NoError(s.tenantRepo.Create(s.GetContext(), &tenant.Tenant{ID: id, Name: "Tenant"}))

	_, err := s.tenantService.UpdateTenant(s.GetContext(), id, dto.UpdateTenantRequest{
		BillingDetails: &dto.UpdateTenantBillingDetails{
			Address: &dto.UpdateTenantAddress{Country: lo.ToPtr("USA")},
		},
	})
	s.Error(err)
}

// CreateTenant can run inside a caller's transaction, so provisioning is left to the caller after commit.
func TestCreateTenant_DoesNotCallSelfBillingHook(t *testing.T) {
	hook := &recordingHook{}
	params := ServiceParams{
		Logger:      logger.NewNoopLogger(),
		Config:      &config.Configuration{},
		TenantRepo:  testutil.NewInMemoryTenantStore(),
		SelfBilling: hook,
	}

	_, err := NewTenantService(params).CreateTenant(context.Background(), dto.CreateTenantRequest{
		ID:             "tenant_1",
		Name:           "Acme",
		BillingDetails: &dto.TenantBillingDetails{Email: "a@acme.io"},
	})
	require.NoError(t, err)
	assert.Empty(t, hook.calls)
}

func TestCreateTenant_StampsBillingScopeAndUpdatePreservesIt(t *testing.T) {
	tenants := testutil.NewInMemoryTenantStore()
	svc := NewTenantService(ServiceParams{
		DB:     testutil.NewMockPostgresClient(logger.NewNoopLogger()),
		Logger: logger.NewNoopLogger(),
		Config: &config.Configuration{
			Billing: config.BillingConfig{TenantScope: " partner "},
		},
		TenantRepo: tenants,
	})

	resp, err := svc.CreateTenant(context.Background(), dto.CreateTenantRequest{
		ID:   "tenant_scoped",
		Name: "Acme",
	})
	require.NoError(t, err)

	stored, err := tenants.GetByID(context.Background(), resp.ID)
	require.NoError(t, err)
	assert.Equal(t, "partner", stored.BillingScope)

	_, err = svc.UpdateTenant(context.Background(), resp.ID, dto.UpdateTenantRequest{
		Name:     lo.ToPtr("Acme Updated"),
		Metadata: &types.Metadata{"source": "spoofed"},
	})
	require.NoError(t, err)

	updated, err := tenants.GetByID(context.Background(), resp.ID)
	require.NoError(t, err)
	assert.Equal(t, "partner", updated.BillingScope, "updating tenant metadata must never change billing_scope")
}

func TestUpdateTenant_NotifiesSelfBillingOnNameOrAddressChange(t *testing.T) {
	tests := []struct {
		name       string
		req        dto.UpdateTenantRequest
		wantNotify bool
	}{
		{
			name: "address_changed",
			req: dto.UpdateTenantRequest{
				BillingDetails: &dto.UpdateTenantBillingDetails{
					Address: &dto.UpdateTenantAddress{City: lo.ToPtr("Pune")},
				},
			},
			wantNotify: true,
		},
		{
			name:       "name_changed",
			req:        dto.UpdateTenantRequest{Name: lo.ToPtr("Acme Inc")},
			wantNotify: true,
		},
		{
			name: "only_email_changed",
			req: dto.UpdateTenantRequest{
				BillingDetails: &dto.UpdateTenantBillingDetails{Email: lo.ToPtr("new@acme.io")},
			},
		},
		{
			name: "nothing_changed",
			req:  dto.UpdateTenantRequest{Name: lo.ToPtr("Acme")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := &recordingHook{}
			tenants := testutil.NewInMemoryTenantStore()
			require.NoError(t, tenants.Create(context.Background(), &tenant.Tenant{
				ID:     "tenant_1",
				Name:   "Acme",
				Status: types.StatusPublished,
				BillingDetails: tenant.TenantBillingDetails{
					Address: tenant.TenantAddress{City: "Mumbai", Country: "IN"},
				},
			}))

			svc := NewTenantService(ServiceParams{
				DB:          testutil.NewMockPostgresClient(logger.NewNoopLogger()),
				Logger:      logger.NewNoopLogger(),
				Config:      &config.Configuration{},
				TenantRepo:  tenants,
				SelfBilling: hook,
			})

			_, err := svc.UpdateTenant(context.Background(), "tenant_1", tt.req)
			require.NoError(t, err)

			if tt.wantNotify {
				assert.Equal(t, []string{"tenant_1"}, hook.updated)
			} else {
				assert.Empty(t, hook.updated)
			}
		})
	}
}

type staleTenantStore struct {
	*testutil.InMemoryTenantStore
}

func (s *staleTenantStore) GetByID(ctx context.Context, id string) (*tenant.Tenant, error) {
	current, err := s.InMemoryTenantStore.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return tenant.NewBuilder(current).WithInternalStatus(types.TenantInternalStatusActive).Build(), nil
}

func TestUpdateTenant_PreservesOwnerSuspension(t *testing.T) {
	ctx := context.Background()
	tenants := testutil.NewInMemoryTenantStore()
	require.NoError(t, tenants.Create(ctx, &tenant.Tenant{
		ID:             "tenant_1",
		Name:           "Acme",
		BillingScope:   "partner",
		InternalStatus: types.TenantInternalStatusSuspended,
	}))
	log := logger.NewNoopLogger()
	svc := NewTenantService(ServiceParams{
		Logger:     log,
		DB:         testutil.NewMockPostgresClient(log),
		TenantRepo: &staleTenantStore{tenants},
		Config:     &config.Configuration{},
	})

	_, err := svc.UpdateTenant(ctx, "tenant_1", dto.UpdateTenantRequest{Name: lo.ToPtr("Renamed")})
	require.NoError(t, err)
	stored, err := tenants.GetByID(ctx, "tenant_1")
	require.NoError(t, err)
	assert.Equal(t, "Renamed", stored.Name)
	assert.Equal(t, types.TenantInternalStatusSuspended, stored.InternalStatus)
}
