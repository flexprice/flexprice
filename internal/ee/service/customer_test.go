// Test code for the customer service
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type CustomerServiceSuite struct {
	testutil.BaseServiceTestSuite
	service CustomerService
	ctx     context.Context
}

func TestCustomerService(t *testing.T) {
	suite.Run(t, new(CustomerServiceSuite))
}

func (s *CustomerServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.ctx = context.Background()
	s.service = NewCustomerService(ServiceParams{
		Logger:              s.GetLogger(),
		Config:              s.GetConfig(),
		DB:                  s.GetDB(),
		SubRepo:             s.GetStores().SubscriptionRepo,
		PlanRepo:            s.GetStores().PlanRepo,
		PriceRepo:           s.GetStores().PriceRepo,
		EventRepo:           s.GetStores().EventRepo,
		MeterRepo:           s.GetStores().MeterRepo,
		CustomerRepo:        s.GetStores().CustomerRepo,
		InvoiceRepo:         s.GetStores().InvoiceRepo,
		EntitlementRepo:     s.GetStores().EntitlementRepo,
		EnvironmentRepo:     s.GetStores().EnvironmentRepo,
		FeatureRepo:         s.GetStores().FeatureRepo,
		TenantRepo:          s.GetStores().TenantRepo,
		UserRepo:            s.GetStores().UserRepo,
		AuthRepo:            s.GetStores().AuthRepo,
		WalletRepo:          s.GetStores().WalletRepo,
		PaymentRepo:         s.GetStores().PaymentRepo,
		EventPublisher:      s.GetPublisher(),
		WebhookPublisher:    s.GetWebhookPublisher(),
		TaxRateRepo:         s.GetStores().TaxRateRepo,
		TaxAppliedRepo:      s.GetStores().TaxAppliedRepo,
		TaxAssociationRepo:  s.GetStores().TaxAssociationRepo,
		ConnectionRepo:      s.GetStores().ConnectionRepo,
		AlertLogsRepo:       s.GetStores().AlertLogsRepo,
		SettingsRepo:        s.GetStores().SettingsRepo,
		FXRateRepo:          s.GetStores().FXRateRepo,
		CheckoutSessionRepo: s.GetStores().CheckoutSessionRepo,
		IntegrationFactory:  s.GetIntegrationFactory(),
	})

}

func (s *CustomerServiceSuite) TestCreateCustomer() {
	testCases := []struct {
		name          string
		request       dto.CreateCustomerRequest
		setup         func()
		expectedError bool
		errorCode     ierr.ErrorCode
	}{
		{
			name: "valid_customer",
			request: dto.CreateCustomerRequest{
				ExternalID:        "ext-1",
				Name:              "Test Customer",
				Email:             "test@example.com",
				AddressLine1:      "123 Main St",
				AddressLine2:      "Apt 4B",
				AddressCity:       "New York",
				AddressState:      "NY",
				AddressPostalCode: "10001",
				AddressCountry:    "US",
				Metadata: map[string]string{
					"source": "web",
					"type":   "business",
				},
			},
			expectedError: false,
		},
		{
			name: "invalid_country_code",
			request: dto.CreateCustomerRequest{
				ExternalID:     "ext-2",
				Name:           "Test Customer",
				AddressCountry: "USA", // Invalid: should be 2 characters
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name: "invalid_postal_code",
			request: dto.CreateCustomerRequest{
				ExternalID:        "ext-3",
				Name:              "Test Customer",
				AddressPostalCode: "12345678901234567890123", // Too long
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name: "invalid_address_line1",
			request: dto.CreateCustomerRequest{
				ExternalID:   "ext-4",
				Name:         "Test Customer",
				AddressLine1: string(make([]byte, 256)), // Too long
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			if tc.setup != nil {
				tc.setup()
			}

			resp, err := s.service.CreateCustomer(s.ctx, tc.request)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
				if tc.errorCode == ierr.ErrCodeValidation {
					s.True(ierr.IsValidation(err), "Expected validation error")
				}
			} else {
				s.NoError(err)
				s.NotNil(resp)
				// Verify the customer was created with correct fields
				s.Equal(tc.request.Name, resp.Customer.Name)
				s.Equal(tc.request.Email, resp.Customer.Email)
				s.Equal(tc.request.AddressLine1, resp.Customer.AddressLine1)
				s.Equal(tc.request.AddressLine2, resp.Customer.AddressLine2)
				s.Equal(tc.request.AddressCity, resp.Customer.AddressCity)
				s.Equal(tc.request.AddressState, resp.Customer.AddressState)
				s.Equal(tc.request.AddressPostalCode, resp.Customer.AddressPostalCode)
				s.Equal(tc.request.AddressCountry, resp.Customer.AddressCountry)
				s.Equal(tc.request.Metadata, resp.Customer.Metadata)
				s.NotEmpty(resp.Customer.ID)
				s.NotEmpty(resp.Customer.CreatedAt)
				s.NotEmpty(resp.Customer.UpdatedAt)
			}
		})
	}
}

func (s *CustomerServiceSuite) TestGetCustomer() {
	customer := &domainCustomer.Customer{
		ID:                "cust-1",
		Name:              "Test Customer",
		Email:             "test@example.com",
		AddressLine1:      "123 Main St",
		AddressLine2:      "Apt 4B",
		AddressCity:       "New York",
		AddressState:      "NY",
		AddressPostalCode: "10001",
		AddressCountry:    "US",
		Metadata: map[string]string{
			"source": "web",
		},
	}
	_ = s.GetStores().CustomerRepo.Create(s.ctx, customer)

	testCases := []struct {
		name             string
		id               string
		setup            func()
		expectedError    bool
		errorCode        ierr.ErrorCode
		expectedCustomer *domainCustomer.Customer
	}{
		{
			name:          "customer_found",
			id:            "cust-1",
			expectedError: false,
		},
		{
			name:          "customer_not_found",
			id:            "nonexistent-id",
			expectedError: true,
			errorCode:     ierr.ErrCodeNotFound,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetCustomer(s.ctx, tc.id)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
				if tc.errorCode == ierr.ErrCodeNotFound {
					s.True(ierr.IsNotFound(err), "Expected not found error")
				}
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(customer.Name, resp.Customer.Name)
				s.Equal(customer.AddressLine1, resp.Customer.AddressLine1)
				s.Equal(customer.AddressCountry, resp.Customer.AddressCountry)
				s.Equal(customer.Metadata["source"], resp.Customer.Metadata["source"])
			}
		})
	}
}

func (s *CustomerServiceSuite) TestGetCustomers() {
	// Reset and prepopulate the repository with customers
	_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
		ID:             "cust-1",
		Name:           "Customer One",
		Email:          "one@example.com",
		AddressCountry: "US",
	})
	_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
		ID:             "cust-2",
		Name:           "Customer Two",
		Email:          "two@example.com",
		AddressCountry: "GB",
	})

	testCases := []struct {
		name          string
		filter        *types.CustomerFilter
		expectedError bool
		expectedCount int
	}{
		{
			name: "all_customers",
			filter: &types.CustomerFilter{
				QueryFilter: &types.QueryFilter{
					Limit:  lo.ToPtr(int(10)),
					Offset: lo.ToPtr(int(0)),
				},
			},
			expectedError: false,
			expectedCount: 2,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetCustomers(s.ctx, tc.filter)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(tc.expectedCount, len(resp.Items))
			}
		})
	}
}

func (s *CustomerServiceSuite) TestGetCustomersStatusFilter() {
	_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
		ID:    "cust-published",
		Name:  "Published Customer",
		Email: "published@example.com",
		BaseModel: types.BaseModel{
			Status: types.StatusPublished,
		},
	})
	_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
		ID:    "cust-archived",
		Name:  "Archived Customer",
		Email: "archived@example.com",
		BaseModel: types.BaseModel{
			Status: types.StatusArchived,
		},
	})

	statusIn := func(values ...string) []*types.FilterCondition {
		return []*types.FilterCondition{
			{
				Field:    lo.ToPtr("status"),
				Operator: lo.ToPtr(types.IN),
				DataType: lo.ToPtr(types.DataTypeArray),
				Value:    &types.Value{Array: values},
			},
		}
	}

	testCases := []struct {
		name          string
		filter        *types.CustomerFilter
		expectedIDs   []string
		expectedCount int
	}{
		{
			name: "default_excludes_archived",
			filter: &types.CustomerFilter{
				QueryFilter: &types.QueryFilter{
					Limit:  lo.ToPtr(10),
					Offset: lo.ToPtr(0),
				},
			},
			expectedIDs:   []string{"cust-published"},
			expectedCount: 1,
		},
		{
			name: "empty_dsl_filters_include_archived",
			filter: &types.CustomerFilter{
				QueryFilter: &types.QueryFilter{
					Limit:  lo.ToPtr(10),
					Offset: lo.ToPtr(0),
				},
				Filters: []*types.FilterCondition{},
			},
			expectedIDs:   []string{"cust-published", "cust-archived"},
			expectedCount: 2,
		},
		{
			name: "dsl_in_published_and_archived_returns_both",
			filter: &types.CustomerFilter{
				QueryFilter: &types.QueryFilter{
					Limit:  lo.ToPtr(10),
					Offset: lo.ToPtr(0),
				},
				Filters: statusIn(string(types.StatusPublished), string(types.StatusArchived)),
			},
			expectedIDs:   []string{"cust-published", "cust-archived"},
			expectedCount: 2,
		},
		{
			name: "dsl_in_archived_only",
			filter: &types.CustomerFilter{
				QueryFilter: &types.QueryFilter{
					Limit:  lo.ToPtr(10),
					Offset: lo.ToPtr(0),
				},
				Filters: statusIn(string(types.StatusArchived)),
			},
			expectedIDs:   []string{"cust-archived"},
			expectedCount: 1,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetCustomers(s.ctx, tc.filter)
			s.NoError(err)
			s.NotNil(resp)
			s.Equal(tc.expectedCount, len(resp.Items))
			s.Equal(tc.expectedCount, resp.Pagination.Total)

			gotIDs := lo.Map(resp.Items, func(item *dto.CustomerResponse, _ int) string {
				return item.Customer.ID
			})
			s.ElementsMatch(tc.expectedIDs, gotIDs)
		})
	}
}

func (s *CustomerServiceSuite) TestUpdateCustomer() {
	// Prepopulate the repository with a customer
	_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
		ID:             "cust-1",
		Name:           "Old Name",
		Email:          "old@example.com",
		AddressCountry: "US",
	})

	testCases := []struct {
		name          string
		id            string
		request       dto.UpdateCustomerRequest
		setup         func()
		expectedError bool
		errorCode     ierr.ErrorCode
		wantPersons   int
		wantGrace     *int
		wantNoSetting bool
		wantSettings  *types.SettingsOverride
	}{
		{
			name: "valid_update",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				Name:              lo.ToPtr("New Name"),
				Email:             lo.ToPtr("new@example.com"),
				AddressCountry:    lo.ToPtr("GB"),
				AddressCity:       lo.ToPtr("London"),
				AddressPostalCode: lo.ToPtr("SW1A 1AA"),
			},
			expectedError: false,
		},
		{
			name: "invalid_country_code",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				AddressCountry: lo.ToPtr("GBR"), // Invalid: should be 2 characters
			},
			setup: func() {
				// Create a customer to update
				s.service.CreateCustomer(s.ctx, dto.CreateCustomerRequest{
					ExternalID:     "cust-1",
					Name:           "Original Name",
					AddressCountry: "US",
				})
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name: "contact_persons_replaced",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				ContactPersons: []*domainCustomer.ContactPerson{
					{IsPrimary: true, FirstName: "Ravi", Email: "ravi@example.com"},
					{FirstName: "Fin", Email: "fin@example.com"},
				},
			},
			wantPersons: 2,
		},
		{
			name:        "contact_persons_kept_when_omitted",
			id:          "cust-1",
			request:     dto.UpdateCustomerRequest{Name: lo.ToPtr("Renamed")},
			wantPersons: 2,
		},
		{
			name: "contact_persons_two_primaries",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				ContactPersons: []*domainCustomer.ContactPerson{
					{IsPrimary: true, FirstName: "A"},
					{IsPrimary: true, FirstName: "B"},
				},
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name:          "contact_persons_missing_first_name",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{ContactPersons: []*domainCustomer.ContactPerson{{Email: "x@example.com"}}},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name:          "contact_persons_null_entry",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{ContactPersons: []*domainCustomer.ContactPerson{nil}},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name: "settings_set",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				Settings: &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(10)}},
			},
			wantGrace: lo.ToPtr(10),
		},
		{
			name:      "settings_kept_when_omitted",
			id:        "cust-1",
			request:   dto.UpdateCustomerRequest{Name: lo.ToPtr("Renamed")},
			wantGrace: lo.ToPtr(10),
		},
		{
			name: "settings_invalid_grace",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				Settings: &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(-1)}},
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name: "settings_zero_grace",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				Settings: &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(0)}},
			},
			wantGrace: lo.ToPtr(0),
		},
		{
			name: "settings_merged",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				Settings: &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{AutoCancellationEnabled: lo.ToPtr(false)}},
			},
			wantGrace: lo.ToPtr(0),
		},
		{
			name:    "settings_providers_added",
			id:      "cust-1",
			request: dto.UpdateCustomerRequest{Settings: invoiceSyncOff(types.SecretProviderStripe)},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(0), AutoCancellationEnabled: lo.ToPtr(false)},
				IntegrationSync:    invoiceSyncOff(types.SecretProviderStripe).IntegrationSync,
			},
		},
		{
			name: "settings_grace_update_keeps_providers",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{
				Settings: &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(5)}},
			},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(5), AutoCancellationEnabled: lo.ToPtr(false)},
				IntegrationSync:    invoiceSyncOff(types.SecretProviderStripe).IntegrationSync,
			},
		},
		{
			name:          "settings_invalid_provider",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: invoiceSyncOff(types.SecretProviderS3)},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name:    "settings_empty_list_clears_providers",
			id:      "cust-1",
			request: dto.UpdateCustomerRequest{Settings: invoiceSyncOff()},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(5), AutoCancellationEnabled: lo.ToPtr(false)},
			},
		},
		{
			name:    "settings_providers_replaced",
			id:      "cust-1",
			request: dto.UpdateCustomerRequest{Settings: invoiceSyncOff(types.SecretProviderRazorpay, types.SecretProviderZohoBooks)},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(5), AutoCancellationEnabled: lo.ToPtr(false)},
				IntegrationSync:    invoiceSyncOff(types.SecretProviderRazorpay, types.SecretProviderZohoBooks).IntegrationSync,
			},
		},
		{
			name:         "settings_key_cleared",
			id:           "cust-1",
			request:      dto.UpdateCustomerRequest{Settings: &types.SettingsOverride{SubscriptionConfig: &types.SubscriptionConfigOverride{}}},
			wantSettings: invoiceSyncOff(types.SecretProviderRazorpay, types.SecretProviderZohoBooks),
		},
		{
			name:          "settings_unknown_key_rejected",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: settingsJSON(`{"integration_syncs": {"invoice": {"disabled_providers": []}}}`)},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name:          "settings_nested_unknown_key_rejected",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: settingsJSON(`{"integration_sync": {"invoices": {"disabled_providers": ["razorpay"]}}}`)},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name:          "settings_misspelt_providers_key_rejected",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: settingsJSON(`{"integration_sync": {"invoice": {"disabled_provider": ["razorpay"]}}}`)},
			expectedError: true,
			errorCode:     ierr.ErrCodeValidation,
		},
		{
			name:         "settings_kept_after_rejected_updates",
			id:           "cust-1",
			request:      dto.UpdateCustomerRequest{Name: lo.ToPtr("Kept")},
			wantSettings: invoiceSyncOff(types.SecretProviderRazorpay, types.SecretProviderZohoBooks),
		},
		{
			name:          "settings_nested_empty_object_clears_it",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: settingsJSON(`{"integration_sync": {"invoice": {}}}`)},
			wantNoSetting: true,
		},
		{
			name: "settings_restored",
			id:   "cust-1",
			request: dto.UpdateCustomerRequest{Settings: settingsJSON(
				`{"subscription_config": {"grace_period_days": 3}, "integration_sync": {"invoice": {"disabled_providers": ["stripe"]}}}`)},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(3)},
				IntegrationSync:    invoiceSyncOff(types.SecretProviderStripe).IntegrationSync,
			},
		},
		{
			name:    "settings_null_key_clears_only_that_key",
			id:      "cust-1",
			request: dto.UpdateCustomerRequest{Settings: settingsJSON(`{"integration_sync": null}`)},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(3)},
			},
		},
		{
			name:    "settings_providers_set_again",
			id:      "cust-1",
			request: dto.UpdateCustomerRequest{Settings: invoiceSyncOff(types.SecretProviderStripe)},
			wantSettings: &types.SettingsOverride{
				SubscriptionConfig: &types.SubscriptionConfigOverride{GracePeriodDays: lo.ToPtr(3)},
				IntegrationSync:    invoiceSyncOff(types.SecretProviderStripe).IntegrationSync,
			},
		},
		{
			name:         "settings_empty_patch_clears_only_subscription_config",
			id:           "cust-1",
			request:      dto.UpdateCustomerRequest{Settings: settingsJSON(`{}`)},
			wantSettings: invoiceSyncOff(types.SecretProviderStripe),
		},
		{
			name:          "settings_cleared",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: settingsJSON(`{"integration_sync": {}}`)},
			wantNoSetting: true,
		},
		{
			name: "customer_not_found",
			id:   "nonexistent-id",
			request: dto.UpdateCustomerRequest{
				Name: lo.ToPtr("New Name"),
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeNotFound,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.UpdateCustomer(s.ctx, tc.id, tc.request)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
				if tc.errorCode == ierr.ErrCodeNotFound {
					s.True(ierr.IsNotFound(err), "Expected not found error")
				} else if tc.errorCode == ierr.ErrCodeValidation {
					s.True(ierr.IsValidation(err), "Expected validation error")
				}
			} else {
				s.NoError(err)
				s.NotNil(resp)
				if tc.request.Name != nil {
					s.Equal(*tc.request.Name, resp.Customer.Name)
				}
				if tc.request.AddressCountry != nil {
					s.Equal(*tc.request.AddressCountry, resp.Customer.AddressCountry)
				}
				if tc.request.AddressCity != nil {
					s.Equal(*tc.request.AddressCity, resp.Customer.AddressCity)
				}
				if tc.wantGrace != nil {
					s.Equal(*tc.wantGrace, *resp.Customer.Settings.SubscriptionConfig.GracePeriodDays)
				}
				if tc.wantNoSetting {
					s.Nil(resp.Customer.Settings)
				}
				if tc.wantSettings != nil {
					s.Equal(tc.wantSettings, resp.Customer.Settings)
				}
				if tc.wantPersons > 0 {
					s.Len(resp.Customer.ContactPersons, tc.wantPersons)
					for _, p := range resp.Customer.ContactPersons {
						s.True(strings.HasPrefix(p.ID, types.UUID_PREFIX_CONTACT_PERSON+"_"), p.ID)
					}
				}
			}
		})
	}
}

func (s *CustomerServiceSuite) TestDeleteCustomer() {
	testCases := []struct {
		name          string
		id            string
		setup         func()
		expectedError bool
		errorCode     ierr.ErrorCode
	}{
		{
			name: "delete_existing_customer",
			id:   "cust-1",
			setup: func() {
				_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
					ID:    "cust-1",
					Name:  "To Be Deleted",
					Email: "delete@example.com",
					BaseModel: types.BaseModel{
						Status: types.StatusPublished,
					},
				})
			},
			expectedError: false,
		},
		{
			name:          "delete_nonexistent_customer",
			id:            "nonexistent-id",
			expectedError: true,
			errorCode:     ierr.ErrCodeNotFound,
		},
		{
			name: "delete_unpublished_customer",
			id:   "cust-unpublished",
			setup: func() {
				_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
					ID:    "cust-unpublished",
					Name:  "Unpublished Customer",
					Email: "unpublished@example.com",
					BaseModel: types.BaseModel{
						Status: types.StatusDeleted,
					},
				})
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeNotFound,
		},
		{
			name: "customer_with_active_subscription",
			id:   "cust-2",
			setup: func() {
				_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
					ID:    "cust-2",
					Name:  "Customer with Subscription",
					Email: "sub@example.com",
					BaseModel: types.BaseModel{
						Status: types.StatusPublished,
					},
				})
				_ = s.GetStores().SubscriptionRepo.Create(s.ctx, &subscription.Subscription{
					ID:                 "sub-1",
					CustomerID:         "cust-2",
					SubscriptionStatus: types.SubscriptionStatusActive,
				})
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeInvalidOperation,
		},
		{
			name: "customer_with_wallets",
			id:   "cust-4",
			setup: func() {
				_ = s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
					ID:    "cust-4",
					Name:  "Customer with Wallet",
					Email: "wallet@example.com",
					BaseModel: types.BaseModel{
						Status: types.StatusPublished,
					},
				})
				_ = s.GetStores().WalletRepo.CreateWallet(s.ctx, &wallet.Wallet{
					ID:         "wallet-1",
					CustomerID: "cust-4",
				})
			},
			expectedError: true,
			errorCode:     ierr.ErrCodeInvalidOperation,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			// Reset repositories for each test case
			s.SetupTest()

			if tc.setup != nil {
				tc.setup()
			}

			err := s.service.DeleteCustomer(s.ctx, tc.id)

			if tc.expectedError {
				s.Error(err)
				if tc.errorCode == ierr.ErrCodeNotFound {
					s.True(ierr.IsNotFound(err), "Expected not found error")
					if tc.name == "delete_unpublished_customer" {
						// Repo allowlist rejects non-readable statuses first
						s.Contains(err.Error(), "customer not found")
					}
				} else if tc.errorCode == ierr.ErrCodeInvalidOperation {
					s.True(ierr.IsInvalidOperation(err), "Expected invalid operation error")
					switch tc.name {
					case "customer_with_active_subscription":
						s.Contains(err.Error(), "customer cannot be deleted due to active subscriptions")
					case "customer_with_invoices":
						s.Contains(err.Error(), "customer cannot be deleted due to active invoices")
					case "customer_with_wallets":
						s.Contains(err.Error(), "customer cannot be deleted due to associated wallets")
					}
				}
			} else {
				s.NoError(err)
				// Verify the customer was deleted
				_, err := s.service.GetCustomer(s.ctx, tc.id)
				s.Error(err)
				s.True(ierr.IsNotFound(err), "Expected not found error after deletion")
			}
		})
	}
}

func (s *CustomerServiceSuite) TestGetCustomersMetadataFilter() {
	s.SetupTest()

	customers := []*domainCustomer.Customer{
		{
			ID:         "cust-meta-1",
			Name:       "Enterprise US",
			ExternalID: "ext-meta-1",
			Metadata:   map[string]string{"plan": "enterprise", "region": "us-east"},
		},
		{
			ID:         "cust-meta-2",
			Name:       "Enterprise EU",
			ExternalID: "ext-meta-2",
			Metadata:   map[string]string{"plan": "enterprise", "region": "eu-west"},
		},
		{
			ID:         "cust-meta-3",
			Name:       "Starter US",
			ExternalID: "ext-meta-3",
			Metadata:   map[string]string{"plan": "starter", "region": "us-east"},
		},
		{
			ID:         "cust-meta-4",
			Name:       "No Metadata",
			ExternalID: "ext-meta-4",
		},
	}
	for _, c := range customers {
		s.Require().NoError(s.GetStores().CustomerRepo.Create(s.ctx, c))
	}

	baseFilter := func(meta map[string]string) *types.CustomerFilter {
		f := &types.CustomerFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
		if len(meta) > 0 {
			f.MetadataFilter = &types.MetadataFilter{Metadata: meta}
		}
		return f
	}

	testCases := []struct {
		name          string
		filter        *types.CustomerFilter
		expectedIDs   []string
		expectedCount int
	}{
		{
			name:          "single_key_match",
			filter:        baseFilter(map[string]string{"plan": "enterprise"}),
			expectedCount: 2,
			expectedIDs:   []string{"cust-meta-1", "cust-meta-2"},
		},
		{
			name:          "multiple_keys_and_semantics",
			filter:        baseFilter(map[string]string{"plan": "enterprise", "region": "us-east"}),
			expectedCount: 1,
			expectedIDs:   []string{"cust-meta-1"},
		},
		{
			name:          "no_match",
			filter:        baseFilter(map[string]string{"plan": "pro"}),
			expectedCount: 0,
			expectedIDs:   []string{},
		},
		{
			name:          "region_only",
			filter:        baseFilter(map[string]string{"region": "us-east"}),
			expectedCount: 2,
			expectedIDs:   []string{"cust-meta-1", "cust-meta-3"},
		},
		{
			name:          "empty_filter_returns_all",
			filter:        baseFilter(nil),
			expectedCount: 4,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetCustomers(s.ctx, tc.filter)
			s.Require().NoError(err)
			s.Require().NotNil(resp)
			s.Equal(tc.expectedCount, len(resp.Items), "unexpected result count")

			if len(tc.expectedIDs) > 0 {
				gotIDs := make([]string, len(resp.Items))
				for i, item := range resp.Items {
					gotIDs[i] = item.ID
				}
				s.ElementsMatch(tc.expectedIDs, gotIDs)
			}
		})
	}
}

func (s *CustomerServiceSuite) TestGetCustomerByLookupKey() {
	customer := &domainCustomer.Customer{
		ID:                "cust-1",
		ExternalID:        "ext-1",
		Name:              "Test Customer",
		Email:             "test@example.com",
		AddressLine1:      "123 Main St",
		AddressLine2:      "Apt 4B",
		AddressCity:       "New York",
		AddressState:      "NY",
		AddressPostalCode: "10001",
		AddressCountry:    "US",
		Metadata: map[string]string{
			"source": "web",
		},
	}
	_ = s.GetStores().CustomerRepo.Create(s.ctx, customer)

	testCases := []struct {
		name             string
		lookupKey        string
		setup            func()
		expectedError    bool
		errorCode        ierr.ErrorCode
		expectedCustomer *domainCustomer.Customer
	}{
		{
			name:          "customer_found",
			lookupKey:     "ext-1",
			expectedError: false,
		},
		{
			name:          "customer_not_found",
			lookupKey:     "nonexistent-key",
			expectedError: true,
			errorCode:     ierr.ErrCodeNotFound,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetCustomerByLookupKey(s.ctx, tc.lookupKey)

			if tc.expectedError {
				s.Error(err)
				s.Nil(resp)
				if tc.errorCode == ierr.ErrCodeNotFound {
					s.True(ierr.IsNotFound(err), "Expected not found error")
				}
			} else {
				s.NoError(err)
				s.NotNil(resp)
				s.Equal(customer.Name, resp.Customer.Name)
				s.Equal(customer.AddressLine1, resp.Customer.AddressLine1)
				s.Equal(customer.AddressCountry, resp.Customer.AddressCountry)
				s.Equal(customer.Metadata["source"], resp.Customer.Metadata["source"])
			}
		})
	}
}

// A linked customer whose tenant does not push customers to Stripe still updates normally.
func (s *CustomerServiceSuite) TestUpdateCustomer_StripePushIsSkippedWithoutOutboundSync() {
	tests := []struct {
		name       string
		connection *types.SyncConfig
		connected  bool
	}{
		{
			name: "no Stripe connection",
		},
		{
			name:      "customer outbound sync off",
			connected: true,
			connection: &types.SyncConfig{
				Customer: &types.EntitySyncConfig{Outbound: false},
			},
		},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()

			if tt.connected {
				conn := &connection.Connection{
					ID:            "conn_stripe",
					Name:          "stripe",
					ProviderType:  types.SecretProviderStripe,
					SyncConfig:    tt.connection,
					EnvironmentID: types.GetEnvironmentID(s.ctx),
					BaseModel:     types.GetDefaultBaseModel(s.ctx),
				}
				conn.Status = types.StatusPublished
				s.NoError(s.GetStores().ConnectionRepo.Create(s.ctx, conn))
			}

			customerID := fmt.Sprintf("cust_stripe_push_%d", i)
			s.NoError(s.GetStores().CustomerRepo.Create(s.ctx, &domainCustomer.Customer{
				ID:        customerID,
				Name:      "Acme",
				Email:     "billing@acme.test",
				Metadata:  map[string]string{"stripe_customer_id": "cus_linked"},
				BaseModel: types.GetDefaultBaseModel(s.ctx),
			}))

			resp, err := s.service.UpdateCustomer(s.ctx, customerID, dto.UpdateCustomerRequest{
				AddressCountry:    lo.ToPtr("US"),
				AddressPostalCode: lo.ToPtr("78701"),
			})

			s.NoError(err)
			s.Equal("US", resp.Customer.AddressCountry)
			s.Equal("78701", resp.Customer.AddressPostalCode)
		})
	}
}

func TestStripeFieldsChanged(t *testing.T) {
	base := domainCustomer.Customer{
		Name:              "Acme",
		Email:             "billing@acme.test",
		AddressLine1:      "1 Main St",
		AddressCountry:    "US",
		AddressPostalCode: "78701",
		Timezone:          "UTC",
	}

	tests := []struct {
		name   string
		change func(c *domainCustomer.Customer)
		want   bool
	}{
		{
			name:   "nothing changed",
			change: func(c *domainCustomer.Customer) {},
			want:   false,
		},
		{
			name:   "only metadata changed, as when the Stripe link itself is saved",
			change: func(c *domainCustomer.Customer) { c.Metadata = map[string]string{"stripe_customer_id": "cus_1"} },
			want:   false,
		},
		{
			name:   "a field Stripe does not mirror changed",
			change: func(c *domainCustomer.Customer) { c.Timezone = "Asia/Kolkata" },
			want:   false,
		},
		{
			name:   "name",
			change: func(c *domainCustomer.Customer) { c.Name = "Acme Inc" },
			want:   true,
		},
		{
			name:   "email",
			change: func(c *domainCustomer.Customer) { c.Email = "ap@acme.test" },
			want:   true,
		},
		{
			name:   "line 1",
			change: func(c *domainCustomer.Customer) { c.AddressLine1 = "2 Main St" },
			want:   true,
		},
		{
			name:   "line 2",
			change: func(c *domainCustomer.Customer) { c.AddressLine2 = "Suite 2" },
			want:   true,
		},
		{
			name:   "city",
			change: func(c *domainCustomer.Customer) { c.AddressCity = "Austin" },
			want:   true,
		},
		{
			name:   "state",
			change: func(c *domainCustomer.Customer) { c.AddressState = "TX" },
			want:   true,
		},
		{
			name:   "postal code",
			change: func(c *domainCustomer.Customer) { c.AddressPostalCode = "78702" },
			want:   true,
		},
		{
			name:   "country",
			change: func(c *domainCustomer.Customer) { c.AddressCountry = "CA" },
			want:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := base
			after := base
			tt.change(&after)

			assert.Equal(t, tt.want, stripeFieldsChanged(&before, &after))
		})
	}
}

func invoiceSyncOff(providers ...types.SecretProvider) *types.SettingsOverride {
	if providers == nil {
		providers = []types.SecretProvider{}
	}
	return &types.SettingsOverride{IntegrationSync: &types.IntegrationSyncOverride{
		Invoice: &types.EntitySyncOverride{DisabledProviders: providers},
	}}
}

func settingsJSON(raw string) *types.SettingsOverride {
	var settings types.SettingsOverride
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		panic(err)
	}
	return &settings
}
