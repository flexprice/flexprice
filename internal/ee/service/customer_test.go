// Test code for the customer service
package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/connection"
	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxassociation"
	"github.com/flexprice/flexprice/internal/domain/tenant"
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
		name    string
		request dto.CreateCustomerRequest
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
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {

			resp, err := s.service.CreateCustomer(s.ctx, tc.request)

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
		expectedError bool
		errorCode     ierr.ErrorCode
		wantPersons   int
		wantGrace     *int
		wantNoSetting bool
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
			name:          "settings_cleared",
			id:            "cust-1",
			request:       dto.UpdateCustomerRequest{Settings: &types.SettingsOverride{}},
			wantNoSetting: true,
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
		name      string
		lookupKey string
	}{
		{
			name:      "customer_found",
			lookupKey: "ext-1",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			resp, err := s.service.GetCustomerByLookupKey(s.ctx, tc.lookupKey)

			s.NoError(err)
			s.NotNil(resp)
			s.Equal(customer.Name, resp.Customer.Name)
			s.Equal(customer.AddressLine1, resp.Customer.AddressLine1)
			s.Equal(customer.AddressCountry, resp.Customer.AddressCountry)
			s.Equal(customer.Metadata["source"], resp.Customer.Metadata["source"])
		})
	}
}

// A linked customer whose tenant does not push customers to Stripe still updates normally.
func (s *CustomerServiceSuite) TestUpdateCustomer_StripePushIsSkippedWithoutOutboundSync() {
	tests := []struct {
		name       string
		connection *types.SyncConfig
	}{
		{
			name: "customer outbound sync off",
			connection: &types.SyncConfig{
				Customer: &types.EntitySyncConfig{Outbound: false},
			},
		},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()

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

type CustomerBillingEntitySuite struct {
	testutil.BaseServiceTestSuite
	service CustomerService
}

func TestCustomerBillingEntity(t *testing.T) {
	suite.Run(t, new(CustomerBillingEntitySuite))
}

func (s *CustomerBillingEntitySuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.WithEnvironment("env_test")
}

func (s *CustomerBillingEntitySuite) setup(mode types.BillingEntityMode) {
	s.ClearStores()
	ctx := s.GetContext()
	stores := s.GetStores()
	params := ServiceParams{
		Logger:              s.GetLogger(),
		Config:              s.GetConfig(),
		DB:                  s.GetDB(),
		TenantRepo:          stores.TenantRepo,
		EnvironmentRepo:     stores.EnvironmentRepo,
		CustomerRepo:        stores.CustomerRepo,
		InvoiceRepo:         stores.InvoiceRepo,
		SubRepo:             stores.SubscriptionRepo,
		BillingEntityRepo:   stores.BillingEntityRepo,
		SettingsRepo:        stores.SettingsRepo,
		TaxRateRepo:         stores.TaxRateRepo,
		TaxAssociationRepo:  stores.TaxAssociationRepo,
		TaxAppliedRepo:      stores.TaxAppliedRepo,
		ConnectionRepo:      stores.ConnectionRepo,
		CheckoutSessionRepo: stores.CheckoutSessionRepo,
		EventPublisher:      s.GetPublisher(),
		WebhookPublisher:    s.GetWebhookPublisher(),
		IntegrationFactory:  s.GetIntegrationFactory(),
	}
	s.service = NewCustomerService(params)
	_ = stores.TenantRepo.Create(ctx, &tenant.Tenant{ID: types.GetTenantID(ctx), Name: "Acme", Status: types.StatusPublished})
	_ = stores.EnvironmentRepo.Create(ctx, &environment.Environment{ID: types.GetEnvironmentID(ctx), Name: "Test", Type: types.EnvironmentDevelopment})
	s.Require().NoError(NewBillingEntityService(params).(*billingEntityService).setMode(ctx, mode))
	for _, e := range []struct {
		id, prefix string
		isDefault  bool
	}{{"be_us", "US", true}, {"be_eu", "EU", false}} {
		s.Require().NoError(stores.BillingEntityRepo.Create(ctx, &billingentity.BillingEntity{
			ID: e.id, Name: e.id, IsDefault: e.isDefault, InvoiceNumberPrefix: e.prefix,
			EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
}

func (s *CustomerBillingEntitySuite) addCustomer(id, entityID string) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &domainCustomer.Customer{
		ID: id, ExternalID: id, BillingEntityID: lo.ToPtr(entityID),
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
}

func (s *CustomerBillingEntitySuite) addSub(id, customerID string, parentSubID, invoicingCustomerID *string) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &subscription.Subscription{
		ID: id, CustomerID: customerID, ParentSubscriptionID: parentSubID, InvoicingCustomerID: invoicingCustomerID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		EnvironmentID:      types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
}

func (s *CustomerBillingEntitySuite) addInvoice(id, customerID string, status types.InvoiceStatus, number *string) {
	ctx := s.GetContext()
	inv := &invoice.Invoice{
		ID: id, CustomerID: customerID, InvoiceStatus: status, InvoiceNumber: number,
		BillingEntityID: lo.ToPtr("be_us"), InvoiceType: types.InvoiceTypeOneOff, Currency: "usd",
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	if status != types.InvoiceStatusDraft {
		inv.BillingEntity = &types.InvoiceBillingEntity{BillingEntityID: "be_us", Name: "be_us"}
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))
}

func (s *CustomerBillingEntitySuite) change(customerID, entityID string) (*dto.ChangeCustomerBillingEntityResponse, error) {
	return s.service.ChangeBillingEntity(s.GetContext(), customerID, dto.ChangeCustomerBillingEntityRequest{BillingEntityID: entityID})
}

func (s *CustomerBillingEntitySuite) customerEntity(id string) string {
	c, err := s.GetStores().CustomerRepo.Get(s.GetContext(), id)
	s.Require().NoError(err)
	return lo.FromPtr(c.BillingEntityID)
}

func (s *CustomerBillingEntitySuite) invoiceEntity(id string) string {
	inv, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), id)
	s.Require().NoError(err)
	return lo.FromPtr(inv.BillingEntityID)
}

func (s *CustomerBillingEntitySuite) TestMovesCustomerAndDraftsOnly() {
	s.setup(types.BillingEntityModeEnabled)
	ctx := s.GetContext()
	s.addCustomer("c1", "be_us")
	cust, err := s.GetStores().CustomerRepo.Get(ctx, "c1")
	s.Require().NoError(err)
	cust.Metadata = map[string]string{"stripe_customer_id": "cus_old", "crm": "keep"}
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, cust))
	s.addInvoice("inv_draft", "c1", types.InvoiceStatusDraft, lo.ToPtr(""))
	s.addInvoice("inv_final", "c1", types.InvoiceStatusFinalized, lo.ToPtr("US-1"))
	s.addInvoice("inv_void", "c1", types.InvoiceStatusVoided, lo.ToPtr("US-2"))

	resp, err := s.change("c1", "be_eu")
	s.Require().NoError(err)
	s.True(resp.Changed)
	s.Equal(1, resp.MovedDraftInvoiceCount)

	stored, err := s.GetStores().CustomerRepo.Get(ctx, "c1")
	s.Require().NoError(err)
	s.Equal("be_eu", lo.FromPtr(stored.BillingEntityID))
	s.Equal(map[string]string{"crm": "keep"}, stored.Metadata)
	s.Equal("be_eu", s.invoiceEntity("inv_draft"))
	s.Equal("be_us", s.invoiceEntity("inv_final"))
	s.Equal("be_us", s.invoiceEntity("inv_void"))

	final, err := s.GetStores().InvoiceRepo.Get(ctx, "inv_final")
	s.Require().NoError(err)
	s.Equal("be_us", final.BillingEntity.BillingEntityID)
	s.Equal("US-1", lo.FromPtr(final.InvoiceNumber))
}

func (s *CustomerBillingEntitySuite) TestSameEntityIsNoOp() {
	s.setup(types.BillingEntityModeEnabled)
	s.addCustomer("c1", "be_us")
	s.addInvoice("inv_draft", "c1", types.InvoiceStatusDraft, lo.ToPtr(""))
	before := len(s.GetPublishedWebhooks())

	resp, err := s.change("c1", "be_us")
	s.Require().NoError(err)
	s.False(resp.Changed)
	s.Equal("be_us", s.invoiceEntity("inv_draft"))
	s.Len(s.GetPublishedWebhooks(), before)
}

func (s *CustomerBillingEntitySuite) TestMovesChildrenWithParent() {
	s.setup(types.BillingEntityModeEnabled)
	s.addCustomer("c1", "be_us")
	s.addCustomer("c_grouped", "be_us")
	s.addCustomer("c_invoiced", "be_us")
	s.addSub("sub_parent", "c1", nil, nil)
	s.addSub("sub_grouped", "c_grouped", lo.ToPtr("sub_parent"), nil)
	s.addSub("sub_invoiced", "c_invoiced", nil, lo.ToPtr("c1"))
	s.addInvoice("inv_parent", "c1", types.InvoiceStatusDraft, lo.ToPtr(""))
	s.addInvoice("inv_child", "c_grouped", types.InvoiceStatusDraft, lo.ToPtr(""))
	s.addCustomer("c_inheriting", "be_us")
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(s.GetContext(), &subscription.Subscription{
		ID: "sub_inherited", CustomerID: "c_inheriting", ParentSubscriptionID: lo.ToPtr("sub_parent"),
		SubscriptionType: types.SubscriptionTypeInherited, SubscriptionStatus: types.SubscriptionStatusActive,
		EnvironmentID: types.GetEnvironmentID(s.GetContext()), BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}))

	resp, err := s.change("c1", "be_eu")
	s.Require().NoError(err)
	s.True(resp.Changed)
	s.ElementsMatch([]string{"c_grouped", "c_invoiced"}, resp.ChildCustomerIDs)
	s.Equal(2, resp.MovedDraftInvoiceCount)
	s.NotEmpty(resp.Warnings)

	for _, id := range []string{"c1", "c_grouped", "c_invoiced"} {
		s.Equal("be_eu", s.customerEntity(id), id)
	}
	s.Equal("be_eu", s.invoiceEntity("inv_child"))
	s.Equal("be_us", s.customerEntity("c_inheriting"))
}

func (s *CustomerBillingEntitySuite) TestRejections() {
	tests := []struct {
		name    string
		mode    types.BillingEntityMode
		arrange func()
	}{
		{name: "billing_entities_not_enabled", mode: types.BillingEntityModeEnabling},
		{
			name: "billed_through_parent_in_old_entity", mode: types.BillingEntityModeEnabled,
			arrange: func() {
				s.addCustomer("c_parent", "be_us")
				s.addSub("sub_parent", "c_parent", nil, nil)
				s.addSub("sub_child", "c1", lo.ToPtr("sub_parent"), nil)
			},
		},
		{
			name: "child_also_billed_through_parent_staying_behind", mode: types.BillingEntityModeEnabled,
			arrange: func() {
				s.addCustomer("c_child", "be_us")
				s.addCustomer("c_other", "be_us")
				s.addSub("sub_parent", "c1", nil, nil)
				s.addSub("sub_other", "c_other", nil, nil)
				s.addSub("sub_child_a", "c_child", lo.ToPtr("sub_parent"), nil)
				s.addSub("sub_child_b", "c_child", lo.ToPtr("sub_other"), nil)
			},
		},
		{
			name: "child_has_open_checkout", mode: types.BillingEntityModeEnabled,
			arrange: func() {
				ctx := s.GetContext()
				s.addCustomer("c_child", "be_us")
				s.addSub("sub_child", "c_child", nil, lo.ToPtr("c1"))
				s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, &checkout.CheckoutSession{
					ID: "cs_1", CustomerID: "c_child", CheckoutStatus: types.CheckoutStatusPending,
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			},
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.setup(tc.mode)
			s.addCustomer("c1", "be_us")
			s.addInvoice("inv_draft", "c1", types.InvoiceStatusDraft, lo.ToPtr(""))
			if tc.arrange != nil {
				tc.arrange()
			}

			_, err := s.change("c1", "be_eu")
			s.Require().Error(err)
			s.True(ierr.IsValidation(err), "want validation error, got %v", err)
			s.Equal("be_us", s.customerEntity("c1"))
			s.Equal("be_us", s.invoiceEntity("inv_draft"))
		})
	}
}

func (s *CustomerBillingEntitySuite) TestTaxRatesKeptUnlessReassigned() {
	for _, reassign := range []bool{false, true} {
		s.Run(lo.Ternary(reassign, "reassign", "keep"), func() {
			s.setup(types.BillingEntityModeEnabled)
			ctx := s.GetContext()
			s.addCustomer("c1", "be_us")
			s.Require().NoError(s.GetStores().TaxAssociationRepo.Create(ctx, &taxassociation.TaxAssociation{
				ID: "ta_us", TaxRateID: "tax_us", EntityType: types.TaxRateEntityTypeCustomer, EntityID: "c1",
				AutoApply: true, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
			}))

			_, err := s.service.ChangeBillingEntity(ctx, "c1", dto.ChangeCustomerBillingEntityRequest{
				BillingEntityID: "be_eu", ReassignTaxRates: reassign,
			})
			s.Require().NoError(err)

			filter := types.NewNoLimitTaxAssociationFilter()
			filter.EntityType = types.TaxRateEntityTypeCustomer
			filter.EntityID = "c1"
			links, err := s.GetStores().TaxAssociationRepo.List(ctx, filter)
			s.Require().NoError(err)
			s.Len(links, lo.Ternary(reassign, 0, 1))
		})
	}
}
