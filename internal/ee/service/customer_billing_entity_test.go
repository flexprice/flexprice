package service

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxassociation"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type CustomerBillingEntitySuite struct {
	testutil.BaseServiceTestSuite
	params  ServiceParams
	service CustomerService
}

func TestCustomerBillingEntity(t *testing.T) {
	suite.Run(t, new(CustomerBillingEntitySuite))
}

func (s *CustomerBillingEntitySuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.WithEnvironment("env_test")
	stores := s.GetStores()
	s.params = ServiceParams{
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
	s.service = NewCustomerService(s.params)
}

func (s *CustomerBillingEntitySuite) setup(mode types.BillingEntityMode) {
	s.ClearStores()
	ctx := s.GetContext()
	_ = s.GetStores().TenantRepo.Create(ctx, &tenant.Tenant{ID: types.GetTenantID(ctx), Name: "Acme", Status: types.StatusPublished})
	_ = s.GetStores().EnvironmentRepo.Create(ctx, &environment.Environment{ID: types.GetEnvironmentID(ctx), Name: "Test", Type: types.EnvironmentDevelopment})
	s.Require().NoError(NewBillingEntityService(s.params).(*billingEntityService).setMode(ctx, mode))
	for _, e := range []struct {
		id, prefix string
		isDefault  bool
	}{{"be_us", "US", true}, {"be_eu", "EU", false}} {
		s.Require().NoError(s.GetStores().BillingEntityRepo.Create(ctx, &billingentity.BillingEntity{
			ID: e.id, Name: e.id, IsDefault: e.isDefault, InvoiceNumberPrefix: e.prefix,
			EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
}

func (s *CustomerBillingEntitySuite) addCustomer(id, entityID string) {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID: id, ExternalID: id, BillingEntityID: lo.ToPtr(entityID),
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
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

func (s *CustomerBillingEntitySuite) change(customerID, entityID string) (*dto.CustomerResponse, error) {
	return s.service.ChangeBillingEntity(s.GetContext(), customerID, dto.ChangeCustomerBillingEntityRequest{BillingEntityID: entityID})
}

func (s *CustomerBillingEntitySuite) entityOf(invoiceID string) string {
	inv, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), invoiceID)
	s.Require().NoError(err)
	return lo.FromPtr(inv.BillingEntityID)
}

func (s *CustomerBillingEntitySuite) TestMovesCustomerAndDraftsOnly() {
	s.setup(types.BillingEntityModeEnabled)
	s.addCustomer("c1", "be_us")
	s.addInvoice("inv_draft", "c1", types.InvoiceStatusDraft, nil)
	s.addInvoice("inv_final", "c1", types.InvoiceStatusFinalized, lo.ToPtr("US-1"))
	s.addInvoice("inv_void", "c1", types.InvoiceStatusVoided, lo.ToPtr("US-2"))

	resp, err := s.change("c1", "be_eu")
	s.Require().NoError(err)
	s.Equal("be_eu", lo.FromPtr(resp.BillingEntityID))

	stored, err := s.GetStores().CustomerRepo.Get(s.GetContext(), "c1")
	s.Require().NoError(err)
	s.Equal("be_eu", lo.FromPtr(stored.BillingEntityID))

	s.Equal("be_eu", s.entityOf("inv_draft"))
	s.Equal("be_us", s.entityOf("inv_final"))
	s.Equal("be_us", s.entityOf("inv_void"))

	final, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), "inv_final")
	s.Require().NoError(err)
	s.Equal("be_us", final.BillingEntity.BillingEntityID)
	s.Equal("US-1", lo.FromPtr(final.InvoiceNumber))
}

func (s *CustomerBillingEntitySuite) TestSameEntityIsNoOp() {
	s.setup(types.BillingEntityModeEnabled)
	s.addCustomer("c1", "be_us")
	s.addInvoice("inv_draft", "c1", types.InvoiceStatusDraft, nil)
	before := len(s.GetPublishedWebhooks())

	resp, err := s.change("c1", "be_us")
	s.Require().NoError(err)
	s.Equal("be_us", lo.FromPtr(resp.BillingEntityID))
	s.Equal("be_us", s.entityOf("inv_draft"))
	s.Len(s.GetPublishedWebhooks(), before)
}

func (s *CustomerBillingEntitySuite) TestRejections() {
	tests := []struct {
		name    string
		mode    types.BillingEntityMode
		arrange func()
		target  string
	}{
		{name: "billing_entities_off", mode: types.BillingEntityModeOff, target: "be_eu"},
		{name: "billing_entities_enabling", mode: types.BillingEntityModeEnabling, target: "be_eu"},
		{name: "unknown_entity", mode: types.BillingEntityModeEnabled, target: "be_missing"},
		{name: "empty_entity", mode: types.BillingEntityModeEnabled, target: ""},
		{
			name: "invoiced_by_customer_in_old_entity", mode: types.BillingEntityModeEnabled, target: "be_eu",
			arrange: func() {
				ctx := s.GetContext()
				s.addCustomer("c_parent", "be_us")
				s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &subscription.Subscription{
					ID: "sub_child", CustomerID: "c1", InvoicingCustomerID: lo.ToPtr("c_parent"),
					SubscriptionStatus: types.SubscriptionStatusActive,
					EnvironmentID:      types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			},
		},
		{
			name: "invoices_customer_in_old_entity", mode: types.BillingEntityModeEnabled, target: "be_eu",
			arrange: func() {
				ctx := s.GetContext()
				s.addCustomer("c_child", "be_us")
				s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &subscription.Subscription{
					ID: "sub_child", CustomerID: "c_child", InvoicingCustomerID: lo.ToPtr("c1"),
					SubscriptionStatus: types.SubscriptionStatusActive,
					EnvironmentID:      types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			},
		},
		{
			name: "grouped_under_parent_in_old_entity", mode: types.BillingEntityModeEnabled, target: "be_eu",
			arrange: func() {
				ctx := s.GetContext()
				s.addCustomer("c_parent", "be_us")
				for _, sub := range []*subscription.Subscription{
					{ID: "sub_parent", CustomerID: "c_parent"},
					{ID: "sub_child", CustomerID: "c1", ParentSubscriptionID: lo.ToPtr("sub_parent")},
				} {
					sub.SubscriptionStatus = types.SubscriptionStatusActive
					sub.EnvironmentID = types.GetEnvironmentID(ctx)
					sub.BaseModel = types.GetDefaultBaseModel(ctx)
					s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
				}
			},
		},
		{
			name: "groups_child_in_old_entity", mode: types.BillingEntityModeEnabled, target: "be_eu",
			arrange: func() {
				ctx := s.GetContext()
				s.addCustomer("c_child", "be_us")
				for _, sub := range []*subscription.Subscription{
					{ID: "sub_parent", CustomerID: "c1"},
					{ID: "sub_child", CustomerID: "c_child", ParentSubscriptionID: lo.ToPtr("sub_parent")},
				} {
					sub.SubscriptionStatus = types.SubscriptionStatusActive
					sub.EnvironmentID = types.GetEnvironmentID(ctx)
					sub.BaseModel = types.GetDefaultBaseModel(ctx)
					s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
				}
			},
		},
		{
			name: "open_checkout_session", mode: types.BillingEntityModeEnabled, target: "be_eu",
			arrange: func() {
				ctx := s.GetContext()
				s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, &checkout.CheckoutSession{
					ID: "cs_1", CustomerID: "c1", CheckoutStatus: types.CheckoutStatusPending,
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			},
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.setup(tc.mode)
			s.addCustomer("c1", "be_us")
			s.addInvoice("inv_draft", "c1", types.InvoiceStatusDraft, nil)
			if tc.arrange != nil {
				tc.arrange()
			}

			_, err := s.change("c1", tc.target)
			s.Require().Error(err)
			s.True(ierr.IsValidation(err), "want validation error, got %v", err)

			stored, err := s.GetStores().CustomerRepo.Get(s.GetContext(), "c1")
			s.Require().NoError(err)
			s.Equal("be_us", lo.FromPtr(stored.BillingEntityID))
			s.Equal("be_us", s.entityOf("inv_draft"))
		})
	}
}

func (s *CustomerBillingEntitySuite) TestClearsGatewayCustomerIDs() {
	s.setup(types.BillingEntityModeEnabled)
	ctx := s.GetContext()
	s.addCustomer("c1", "be_us")
	cust, err := s.GetStores().CustomerRepo.Get(ctx, "c1")
	s.Require().NoError(err)
	cust.Metadata = map[string]string{"stripe_customer_id": "cus_old", "razorpay_customer_id": "cust_old", "crm": "keep"}
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, cust))

	_, err = s.change("c1", "be_eu")
	s.Require().NoError(err)

	stored, err := s.GetStores().CustomerRepo.Get(ctx, "c1")
	s.Require().NoError(err)
	s.Equal(map[string]string{"crm": "keep"}, stored.Metadata)
}

func (s *CustomerBillingEntitySuite) TestStaleCustomerUpdateKeepsNewEntity() {
	s.setup(types.BillingEntityModeEnabled)
	ctx := s.GetContext()
	s.addCustomer("c1", "be_us")
	stale, err := s.GetStores().CustomerRepo.Get(ctx, "c1")
	s.Require().NoError(err)

	_, err = s.change("c1", "be_eu")
	s.Require().NoError(err)

	stale.Name = "Renamed"
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, stale))
	stored, err := s.GetStores().CustomerRepo.Get(ctx, "c1")
	s.Require().NoError(err)
	s.Equal("Renamed", stored.Name)
	s.Equal("be_eu", lo.FromPtr(stored.BillingEntityID))
}

func (s *CustomerBillingEntitySuite) TestAllowsLinkedCustomerAlreadyInTarget() {
	s.setup(types.BillingEntityModeEnabled)
	ctx := s.GetContext()
	s.addCustomer("c1", "be_us")
	s.addCustomer("c_parent", "be_eu")
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &subscription.Subscription{
		ID: "sub_child", CustomerID: "c1", InvoicingCustomerID: lo.ToPtr("c_parent"),
		SubscriptionStatus: types.SubscriptionStatusActive,
		EnvironmentID:      types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	_, err := s.change("c1", "be_eu")
	s.Require().NoError(err)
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
