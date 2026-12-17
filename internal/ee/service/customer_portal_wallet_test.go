package service

import (
	"context"
	"encoding/json"
	"testing"

	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type PortalWalletSuite struct {
	testutil.BaseServiceTestSuite
	svc      CustomerPortalService
	ctx      context.Context
	walletID string
}

func TestPortalWalletSuite(t *testing.T) {
	suite.Run(t, new(PortalWalletSuite))
}

func (s *PortalWalletSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.ClearStores()

	params := s.buildParams()
	s.svc = NewCustomerPortalService(params, NewCustomerService(params), nil)
	s.ctx = types.SetCustomerID(s.GetContext(), "cust_portal")
	s.walletID = "wallet_portal"

	// Invoice creation reads the customer to resolve tax rates and exemption, so the
	// row has to exist even for tests that only care about the wallet.
	s.NoError(s.GetStores().CustomerRepo.Create(s.ctx, &customer.Customer{
		ID:         "cust_portal",
		ExternalID: "ext_cust_portal",
		Name:       "Portal Customer",
		Email:      "portal@example.com",
		BaseModel:  types.GetDefaultBaseModel(s.ctx),
	}))

	w := &wallet.Wallet{
		ID:                  s.walletID,
		CustomerID:          "cust_portal",
		Currency:            "usd",
		Balance:             decimal.NewFromInt(10),
		CreditBalance:       decimal.NewFromInt(10),
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		WalletStatus:        types.WalletStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(s.ctx, w))
}

func (s *PortalWalletSuite) TearDownTest() {
	s.GetIntegrationFactory().SetCheckoutProvider(nil)
	s.GetIntegrationFactory().SetPaymentMethodProvider(nil)
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *PortalWalletSuite) buildParams() ServiceParams {
	stores := s.GetStores()
	return ServiceParams{
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		SubRepo:                      stores.SubscriptionRepo,
		SubscriptionLineItemRepo:     stores.SubscriptionLineItemRepo,
		PlanRepo:                     stores.PlanRepo,
		PriceRepo:                    stores.PriceRepo,
		PriceUnitRepo:                stores.PriceUnitRepo,
		EventRepo:                    stores.EventRepo,
		MeterRepo:                    stores.MeterRepo,
		CustomerRepo:                 stores.CustomerRepo,
		InvoiceRepo:                  stores.InvoiceRepo,
		HostedInvoiceTokenRepo:       stores.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:          stores.InvoiceLineItemRepo,
		EnvironmentRepo:              stores.EnvironmentRepo,
		TenantRepo:                   stores.TenantRepo,
		WalletRepo:                   stores.WalletRepo,
		PaymentRepo:                  stores.PaymentRepo,
		CreditGrantRepo:              stores.CreditGrantRepo,
		CreditGrantApplicationRepo:   stores.CreditGrantApplicationRepo,
		CouponRepo:                   stores.CouponRepo,
		CouponAssociationRepo:        stores.CouponAssociationRepo,
		CouponApplicationRepo:        stores.CouponApplicationRepo,
		ConnectionRepo:               stores.ConnectionRepo,
		SettingsRepo:                 stores.SettingsRepo,
		TaxAssociationRepo:           stores.TaxAssociationRepo,
		TaxRateRepo:                  stores.TaxRateRepo,
		TaxAppliedRepo:               stores.TaxAppliedRepo,
		AlertLogsRepo:                stores.AlertLogsRepo,
		CheckoutSessionRepo:          stores.CheckoutSessionRepo,
		EntityIntegrationMappingRepo: stores.EntityIntegrationMappingRepo,
		EventPublisher:               s.GetPublisher(),
		WebhookPublisher:             s.GetWebhookPublisher(),
		ProrationCalculator:          s.GetCalculator(),
		IntegrationFactory:           s.GetIntegrationFactory(),
		WalletBalanceAlertPubSub:     types.WalletBalanceAlertPubSub{PubSub: testutil.NewInMemoryPubSub()},
	}
}

func (s *PortalWalletSuite) setWalletAlertConfig(cfg types.AlertSettings) {
	value, err := utils.ToMap(cfg)
	s.NoError(err)
	s.NoError(s.GetStores().SettingsRepo.Create(s.ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeyWalletBalanceAlertConfig,
		Value:         value,
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}))
}

func (s *PortalWalletSuite) TestGetWallets_SetsBalanceAlertStatus() {
	s.setWalletAlertConfig(types.AlertSettings{
		AlertEnabled: lo.ToPtr(true),
		Warning:      &types.AlertThreshold{Threshold: decimal.NewFromInt(100), Condition: types.AlertConditionBelow},
		Critical:     &types.AlertThreshold{Threshold: decimal.Zero, Condition: types.AlertConditionBelow},
	})

	wallets, err := s.svc.GetWallets(s.ctx)
	s.NoError(err)
	s.Require().Len(wallets, 1)
	s.Require().NotNil(wallets[0].BalanceAlertStatus)
	s.Equal(types.AlertStateWarning, *wallets[0].BalanceAlertStatus)
}

func (s *PortalWalletSuite) TestGetWallets_OmitsStatusWhenNothingToEvaluate() {
	s.setWalletAlertConfig(types.AlertSettings{
		AlertEnabled:       lo.ToPtr(true),
		AlertThresholdType: types.AlertThresholdTypePercentage,
		Warning:            &types.AlertThreshold{Threshold: decimal.NewFromInt(25), Condition: types.AlertConditionBelow},
	})

	wallets, err := s.svc.GetWallets(s.ctx)
	s.NoError(err)
	s.Require().Len(wallets, 1)
	s.Nil(wallets[0].BalanceAlertStatus)
}

func (s *PortalWalletSuite) connect(providers ...types.SecretProvider) {
	for _, p := range providers {
		conn := &connection.Connection{
			ID:            "conn_" + string(p),
			Name:          string(p),
			ProviderType:  p,
			EnvironmentID: types.GetEnvironmentID(s.ctx),
			BaseModel:     types.GetDefaultBaseModel(s.ctx),
		}
		conn.Status = types.StatusPublished
		s.NoError(s.GetStores().ConnectionRepo.Create(s.ctx, conn))
	}
}

// The Phase 2 stub demanded payment_provider from the customer. With one capable
// provider configured the resolver supplies it and the request need not name one.
func (s *PortalWalletSuite) TestTopUpResolvesProviderWhenUnnamed() {
	s.connect(types.SecretProviderChargebee)

	provider, err := s.svc.(*customerPortalService).
		resolveCheckoutProvider(s.ctx, "cust_portal", nil)

	s.NoError(err)
	s.Equal(types.CheckoutPaymentProviderChargebee, provider)
}

// Two checkout-capable providers and no choice from the caller: refuse rather than
// pick, so the customer is never silently billed through the wrong gateway.
func (s *PortalWalletSuite) TestTopUpAmbiguousProviderIsRejected() {
	s.connect(types.SecretProviderChargebee, types.SecretProviderRazorpay)

	_, err := s.svc.(*customerPortalService).
		resolveCheckoutProvider(s.ctx, "cust_portal", nil)

	s.Error(err)
	s.True(ierr.IsValidation(err))
}

func (s *PortalWalletSuite) TestTopUpHonoursNamedProvider() {
	s.connect(types.SecretProviderChargebee, types.SecretProviderRazorpay)

	provider, err := s.svc.(*customerPortalService).
		resolveCheckoutProvider(s.ctx, "cust_portal", lo.ToPtr(types.PaymentGatewayTypeRazorpay))

	s.NoError(err)
	s.Equal(types.CheckoutPaymentProviderRazorpay, provider)
}

// Stripe is connected but has no checkout adapter, so it must not be resolved to.
func (s *PortalWalletSuite) TestTopUpIgnoresProvidersWithoutCheckout() {
	s.connect(types.SecretProviderNomod)

	_, err := s.svc.(*customerPortalService).
		resolveCheckoutProvider(s.ctx, "cust_portal", nil)

	s.Error(err)
	s.True(ierr.IsNotFound(err))
}

// An abandoned session locks the wallet until it expires; the customer gets the
// in-flight session back instead of a conflict they cannot act on.
func (s *PortalWalletSuite) TestTopUpReportsAlreadyExistsWhenSessionInFlight() {
	s.connect(types.SecretProviderChargebee)
	s.seedPendingSession("cs_inflight")

	resp, err := s.svc.TopUpWallet(s.ctx, s.walletID, &dto.PortalTopUpWalletRequest{
		CreditsToAdd:   decimal.NewFromInt(5),
		IdempotencyKey: lo.ToPtr("idem_1"),
		Checkout:       &dto.PortalCheckoutParams{},
	})

	s.Require().NoError(err, "an in-flight session is reported on the response, not as an error")
	s.Require().NotNil(resp.CheckoutSession)
	s.Equal("cs_inflight", resp.CheckoutSession.ID)
	s.Require().NotNil(resp.CheckoutSession.EntityCreationResult)
	s.Equal(types.EntityCreationStatusFailedAlreadyExists, resp.CheckoutSession.EntityCreationResult.Status)
}

func (s *PortalWalletSuite) TestTopUpSupersedesSessionInFlight() {
	s.connect(types.SecretProviderChargebee)
	s.seedPendingSession("cs_inflight")

	// The provider call cannot succeed here, so this asserts the supersede itself:
	// the in-flight session is retired before the replacement is attempted.
	_, _ = s.svc.TopUpWallet(s.ctx, s.walletID, &dto.PortalTopUpWalletRequest{
		CreditsToAdd:   decimal.NewFromInt(5),
		IdempotencyKey: lo.ToPtr("idem_1"),
		Checkout: &dto.PortalCheckoutParams{
			EntityCreationOptions: &dto.EntityCreationOptions{
				EntityCreationConflictPolicies: &dto.EntityCreationConflictPolicies{
					OnExistingEntity: types.OnExistingEntityPolicySupersede,
				},
			},
		},
	})

	superseded, err := s.GetStores().CheckoutSessionRepo.Get(s.ctx, "cs_inflight")
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusExpired, superseded.CheckoutStatus)
}

func (s *PortalWalletSuite) TestTopUpUseSavedMethodValidation() {
	s.connect(types.SecretProviderRazorpay, types.SecretProviderChargebee)

	tests := []struct {
		name           string
		provider       types.PaymentGatewayType
		useSavedMethod bool
		wantErr        bool
		errCheck       func(error) bool
	}{
		{
			name:           "saved method with razorpay fails validation as mandates cannot be charged instantly",
			provider:       types.PaymentGatewayTypeRazorpay,
			useSavedMethod: true,
			wantErr:        true,
			errCheck:       ierr.IsValidation,
		},
		{
			name:           "saved method with chargebee fails validation when customer has no saved card",
			provider:       types.PaymentGatewayTypeChargebee,
			useSavedMethod: true,
			wantErr:        true,
			errCheck:       ierr.IsValidation,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			req := &dto.PortalTopUpWalletRequest{
				CreditsToAdd: decimal.NewFromInt(5),
				Checkout: &dto.PortalCheckoutParams{
					PaymentProvider: lo.ToPtr(tt.provider),
					UseSavedMethod:  tt.useSavedMethod,
				},
			}

			resp, err := s.svc.TopUpWallet(s.ctx, s.walletID, req)
			if tt.wantErr {
				s.Error(err)
				if tt.errCheck != nil {
					s.True(tt.errCheck(err))
				}
				s.Nil(resp)
			} else {
				s.NoError(err)
				s.NotNil(resp)
			}
		})
	}
}

type stubPaymentMethodProvider struct {
	methods        []interfaces.ProviderPaymentMethod
	err            error
	attemptDetails *types.PaymentAttemptDetails
	hangDetails    bool
}

func (p *stubPaymentMethodProvider) ListSavedMethods(_ context.Context, _ string) ([]interfaces.ProviderPaymentMethod, error) {
	return p.methods, p.err
}

func (p *stubPaymentMethodProvider) DeleteSavedMethod(_ context.Context, _ string, _ string) error {
	return nil
}

func (p *stubPaymentMethodProvider) SetDefaultSavedMethod(_ context.Context, _ string, _ string) error {
	return nil
}

func (p *stubPaymentMethodProvider) CreateSetupLink(_ context.Context, _ interfaces.SetupLinkRequest) (*interfaces.SetupLinkResponse, error) {
	return nil, nil
}

func (p *stubPaymentMethodProvider) GetAttemptDetails(ctx context.Context, _ string) (*types.PaymentAttemptDetails, error) {
	if p.hangDetails {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return p.attemptDetails, nil
}

func (s *PortalWalletSuite) TestValidateSavedMethodForTopUp_ActiveSavedCard_Success() {
	s.connect(types.SecretProviderChargebee)

	pmProvider := &stubPaymentMethodProvider{
		methods: []interfaces.ProviderPaymentMethod{
			{
				GatewayMethodID:     "pm_chargebee_valid",
				Method:              types.PaymentMethodTypeCard,
				Active:              true,
				InstantlyChargeable: true,
			},
		},
	}
	s.GetIntegrationFactory().SetPaymentMethodProvider(pmProvider)

	portal := s.svc.(*customerPortalService)
	err := portal.validateSavedMethodForTopUp(s.ctx, "cust_portal", types.PaymentGatewayTypeChargebee)
	s.NoError(err, "validateSavedMethodForTopUp should pass when an active saved method exists")
}

func (s *PortalWalletSuite) TestValidateSavedMethodForTopUp_MandateNotInstant() {
	s.connect(types.SecretProviderRazorpay)

	s.GetIntegrationFactory().SetPaymentMethodProvider(&stubPaymentMethodProvider{
		methods: []interfaces.ProviderPaymentMethod{{
			GatewayMethodID: "token_live",
			Method:          types.PaymentMethodTypeUPI,
			Active:          true,
			Recurring:       &interfaces.ProviderRecurringPaymentDetails{Status: types.RecurringPaymentStatusActive},
		}},
	})

	portal := s.svc.(*customerPortalService)
	err := portal.validateSavedMethodForTopUp(s.ctx, "cust_portal", types.PaymentGatewayTypeRazorpay)
	s.Error(err)
	s.True(ierr.IsValidation(err))
}

func (s *PortalWalletSuite) seedPendingSession(id string) {
	session := &domainCheckout.CheckoutSession{
		ID:              id,
		EnvironmentID:   types.GetEnvironmentID(s.ctx),
		CustomerID:      "cust_portal",
		Action:          types.CheckoutActionWalletTopup,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderChargebee,
		Configuration: domainCheckout.JSONBCheckoutConfiguration{
			WalletTopupParams: &types.WalletTopupParams{WalletID: s.walletID},
		},
		ExpiresAt: time.Now().UTC().Add(30 * time.Minute),
		BaseModel: types.GetDefaultBaseModel(s.ctx),
	}
	s.NoError(s.GetStores().CheckoutSessionRepo.Create(s.ctx, session))
}

func (s *PortalWalletSuite) TestAutoTopupRequiresAmountAndThreshold() {
	s.connect(types.SecretProviderChargebee)

	_, err := s.svc.UpdateAutoTopup(s.ctx, s.walletID, &dto.PortalUpdateAutoTopupRequest{
		Enabled: true,
	})
	s.Error(err)
	s.True(ierr.IsValidation(err))
}

// Enabling is gated on a chargeable method: storing a preference that can never be
// honoured would leave the wallet silently never topping up.
func (s *PortalWalletSuite) TestAutoTopupEnableRequiresChargeableMethod() {
	s.connect(types.SecretProviderChargebee)

	_, err := s.svc.UpdateAutoTopup(s.ctx, s.walletID, &dto.PortalUpdateAutoTopupRequest{
		Enabled:   true,
		Threshold: lo.ToPtr(decimal.NewFromInt(5)),
		Amount:    lo.ToPtr(decimal.NewFromInt(20)),
	})
	s.Error(err)
	s.False(ierr.IsValidation(err), "a missing card is a state conflict, not a bad request")
}

func (s *PortalWalletSuite) TestAutoTopupEnableRequiresChargeableMethodRazorpay() {
	s.connect(types.SecretProviderRazorpay)

	_, err := s.svc.UpdateAutoTopup(s.ctx, s.walletID, &dto.PortalUpdateAutoTopupRequest{
		Enabled:   true,
		Threshold: lo.ToPtr(decimal.NewFromInt(5)),
		Amount:    lo.ToPtr(decimal.NewFromInt(20)),
	})
	s.Error(err)
	s.False(ierr.IsValidation(err), "a missing mandate is a state conflict, not a bad request")
}

// Disabling must never be gated on a card: a customer with no usable method still
// has to be able to turn auto top-up off.
func (s *PortalWalletSuite) TestAutoTopupDisableIsNotGated() {
	s.connect(types.SecretProviderChargebee)

	resp, err := s.svc.UpdateAutoTopup(s.ctx, s.walletID, &dto.PortalUpdateAutoTopupRequest{
		Enabled: false,
	})

	s.NoError(err)
	s.Require().NotNil(resp.AutoTopup)
	s.False(lo.FromPtr(resp.AutoTopup.Enabled))
	s.True(lo.FromPtr(resp.AutoTopup.Invoicing), "Invoicing is pinned true, never taken from the request")
}

func (s *PortalWalletSuite) TestAutoTopupRequiresWalletOwnership() {
	s.connect(types.SecretProviderChargebee)
	other := types.SetCustomerID(s.GetContext(), "cust_other")

	_, err := s.svc.UpdateAutoTopup(other, s.walletID, &dto.PortalUpdateAutoTopupRequest{})
	s.Error(err)
	s.True(ierr.IsNotFound(err))
}

// A customer-initiated top-up must never grant credits before the invoice is paid,
// even on a tenant that has auto-complete switched on for its own admin top-ups.
func (s *PortalWalletSuite) TestTopUpNeverAutoCompletesForPortalCustomers() {
	s.enableAutoCompletePurchasedCredit()

	resp, err := s.svc.TopUpWallet(s.ctx, s.walletID, &dto.PortalTopUpWalletRequest{
		CreditsToAdd:   decimal.NewFromInt(5),
		IdempotencyKey: lo.ToPtr("idem_no_autocomplete"),
	})

	s.NoError(err)
	s.Require().NotNil(resp.WalletTransaction)
	s.Equal(types.TransactionStatusPending, resp.WalletTransaction.TxStatus,
		"portal top-up must stay pending until the invoice is paid")

	w, err := s.GetStores().WalletRepo.GetWalletByID(s.ctx, s.walletID)
	s.NoError(err)
	s.True(w.CreditBalance.Equal(decimal.NewFromInt(10)),
		"credits must not land before payment, got %s", w.CreditBalance)
}

func (s *PortalWalletSuite) enableAutoCompletePurchasedCredit() {
	s.setSetting(types.SettingKeyInvoiceConfig, "setting_invoice_config", types.InvoiceConfig{
		AutoCompletePurchasedCreditTransaction: true,
	})
}

func (s *PortalWalletSuite) setSetting(key types.SettingKey, id string, cfg any) {
	raw, err := utils.ToMap(cfg)
	s.Require().NoError(err)

	setting := &settings.Setting{
		ID:            id,
		Key:           key,
		Value:         raw,
		EnvironmentID: types.GetEnvironmentID(s.ctx),
		BaseModel:     types.GetDefaultBaseModel(s.ctx),
	}
	setting.Status = types.StatusPublished
	s.Require().NoError(s.GetStores().SettingsRepo.Create(s.ctx, setting))
}

type stubRevenueAnalyticsService struct {
	lastReq *dto.GetCostAnalyticsRequest
	resp    *dto.GetDetailedCostAnalyticsResponse
}

func (st *stubRevenueAnalyticsService) GetDetailedCostAnalytics(_ context.Context, req *dto.GetCostAnalyticsRequest) (*dto.GetDetailedCostAnalyticsResponse, error) {
	st.lastReq = req
	return st.resp, nil
}

func (s *PortalWalletSuite) TestGetCostAnalytics_GatingAndProjection() {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)

	tests := []struct {
		name      string
		cfg       *types.CustomerPortalConfig
		wantAllow bool
	}{
		{name: "default missing config denies", cfg: nil, wantAllow: false},
		{
			name: "show_cost_metrics false denies",
			cfg: &types.CustomerPortalConfig{
				Sections: []types.CustomerPortalSection{{
					ID: "usage", Enabled: true,
					Tabs: []types.CustomerPortalTab{{
						ID: "1", Type: "metric_cards", Enabled: true,
						MetricCards: &types.CustomerPortalMetricCards{ShowCostMetrics: false},
					}},
				}},
			},
			wantAllow: false,
		},
		{
			name: "disabled tab denies",
			cfg: &types.CustomerPortalConfig{
				Sections: []types.CustomerPortalSection{{
					ID: "usage", Enabled: true,
					Tabs: []types.CustomerPortalTab{{
						ID: "1", Type: "metric_cards", Enabled: false,
						MetricCards: &types.CustomerPortalMetricCards{ShowCostMetrics: true},
					}},
				}},
			},
			wantAllow: false,
		},
		{
			name: "disabled section denies",
			cfg: &types.CustomerPortalConfig{
				Sections: []types.CustomerPortalSection{{
					ID: "usage", Enabled: false,
					Tabs: []types.CustomerPortalTab{{
						ID: "1", Type: "metric_cards", Enabled: true,
						MetricCards: &types.CustomerPortalMetricCards{ShowCostMetrics: true},
					}},
				}},
			},
			wantAllow: false,
		},
		{
			name: "enabled section and metric_cards tab allows",
			cfg: &types.CustomerPortalConfig{
				Sections: []types.CustomerPortalSection{{
					ID: "usage", Enabled: true,
					Tabs: []types.CustomerPortalTab{{
						ID: "1", Type: "metric_cards", Enabled: true,
						MetricCards: &types.CustomerPortalMetricCards{ShowCostMetrics: true},
					}},
				}},
			},
			wantAllow: true,
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.SetupTest()
			stub := &stubRevenueAnalyticsService{
				resp: &dto.GetDetailedCostAnalyticsResponse{
					TotalRevenue:          decimal.NewFromInt(300),
					TotalCost:             decimal.NewFromInt(10),
					Margin:                decimal.NewFromInt(290),
					MarginPercent:         decimal.NewFromFloat(96.67),
					ROI:                   decimal.NewFromInt(29),
					ROIPercent:            decimal.NewFromInt(2900),
					CostUnavailableReason: "missing price for meter twilio_internal",
					Currency:              "usd",
					StartTime:             start,
					EndTime:               end,
					CostAnalytics: []dto.CostAnalyticItem{{
						MeterID:            "meter_internal",
						MeterName:          "twilio_internal",
						Source:             "vendor_a",
						CustomerID:         "cust_portal",
						ExternalCustomerID: "ext_cust_portal",
						TotalCost:          decimal.NewFromInt(10),
						TotalQuantity:      decimal.NewFromInt(20),
						TotalEvents:        2,
						Currency:           "usd",
						PriceID:            "price_internal",
						CostsheetID:        "cost_internal",
					}},
				},
			}
			params := s.buildParams()
			svc := NewCustomerPortalService(params, NewCustomerService(params), stub)
			if tc.cfg != nil {
				s.setSetting(types.SettingKeyCustomerPortalConfig, "setting_portal_config", *tc.cfg)
			}

			ctx := types.SetExternalCustomerID(s.ctx, "ext_cust_portal")
			resp, err := svc.GetCostAnalytics(ctx, dto.PortalCostAnalyticsRequest{
				StartTime: start,
				EndTime:   end,
				Expand:    []string{"meter", "price"},
			})
			if !tc.wantAllow {
				s.Nil(resp)
				s.True(ierr.IsPermissionDenied(err), "expected permission denied, got %v", err)
				s.Nil(stub.lastReq, "revenue analytics service must not be called when disabled")
				return
			}

			s.Require().NoError(err)
			s.Require().NotNil(resp)
			s.Require().NotNil(stub.lastReq)
			s.Equal("ext_cust_portal", stub.lastReq.ExternalCustomerID)
			s.Empty(stub.lastReq.Expand, "expand must not be forwarded to internal request")
			s.True(resp.TotalRevenue.Equal(decimal.NewFromInt(300)))
			s.True(resp.TotalCost.Equal(decimal.NewFromInt(10)))
			s.Equal("Cost is unavailable.", resp.CostUnavailableReason)
			s.Require().Len(resp.CostAnalytics, 1)
			s.True(resp.CostAnalytics[0].TotalCost.Equal(decimal.NewFromInt(10)))
			s.True(resp.CostAnalytics[0].TotalQuantity.Equal(decimal.NewFromInt(20)))
			s.Equal(int64(2), resp.CostAnalytics[0].TotalEvents)

			raw, err := json.Marshal(resp)
			s.Require().NoError(err)
			body := string(raw)
			for _, forbidden := range []string{
				"margin", "margin_percent", "roi", "roi_percent",
				"costsheet_id", "price_id", "meter_id", "meter_name", "source",
				"twilio_internal", "cost_internal", "price_internal", "meter_internal",
			} {
				s.NotContains(body, forbidden)
			}
		})
	}
}

func (s *PortalWalletSuite) TestUpdateCustomerIgnoresSettings() {
	var req dto.PortalUpdateCustomerRequest
	s.Require().NoError(json.Unmarshal([]byte(`{"name":"Renamed","settings":{"subscription_config":{"grace_period_days":90}}}`), &req))
	resp, err := s.svc.UpdateCustomer(s.ctx, req)
	s.Require().NoError(err)
	s.Equal("Renamed", resp.Customer.Name)
	s.Nil(resp.Customer.Settings)
}

func (s *PortalWalletSuite) TestWalletReadsAuthorizeBeforeCompute() {
	other := &wallet.Wallet{
		ID:                  "wallet_other",
		CustomerID:          "cust_other",
		Currency:            "usd",
		Balance:             decimal.NewFromInt(5),
		CreditBalance:       decimal.NewFromInt(5),
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		WalletStatus:        types.WalletStatusActive,
		BaseModel:           types.GetDefaultBaseModel(s.ctx),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(s.ctx, other))

	tests := []struct {
		name     string
		walletID string
		wantErr  bool
	}{
		{"own wallet", s.walletID, false},
		{"other customer's wallet", "wallet_other", true},
		{"missing wallet", "wallet_missing", true},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			bal, err := s.svc.GetWallet(s.ctx, tc.walletID)
			txs, txErr := s.svc.GetWalletTransactions(s.ctx, tc.walletID, types.NewWalletTransactionFilter())
			if tc.wantErr {
				s.True(ierr.IsNotFound(err), "got %v", err)
				s.Nil(bal)
				s.True(ierr.IsNotFound(txErr), "got %v", txErr)
				s.Nil(txs)
				return
			}
			s.NoError(err)
			s.NoError(txErr)
		})
	}
}
