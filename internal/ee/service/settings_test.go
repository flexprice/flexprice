package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/plan"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/api/serviceerror"
)

type SettingsServiceSuite struct {
	testutil.BaseServiceTestSuite
	service SettingsService
}

func TestSettingsService(t *testing.T) {
	suite.Run(t, new(SettingsServiceSuite))
}

func (s *SettingsServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.service = s.newService(s.GetConfig().Auth.SAML.Enabled)
}

func (s *SettingsServiceSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

func (s *SettingsServiceSuite) newService(samlEnabled bool) SettingsService {
	cfg := *s.GetConfig()
	cfg.Auth.SAML.Enabled = samlEnabled
	return NewSettingsService(ServiceParams{
		Logger:       s.GetLogger(),
		Config:       &cfg,
		DB:           s.GetDB(),
		SettingsRepo: s.GetStores().SettingsRepo,
		PlanRepo:     s.GetStores().PlanRepo,
	})
}

func (s *SettingsServiceSuite) update(svc SettingsService, ctx context.Context, key types.SettingKey, value map[string]interface{}) (*dto.SettingResponse, error) {
	return svc.UpdateSettingByKey(ctx, key, &dto.UpdateSettingRequest{Value: value})
}

// partialUpdateCase sends each request in turn, carrying only the fields it
// changes, then checks the resolved value: fields from earlier requests and
// from defaults must survive alongside the ones just sent.
type partialUpdateCase struct {
	key      types.SettingKey
	requests []map[string]interface{}
	want     map[string]string
	nonEmpty []string
}

func partialUpdateCases() []partialUpdateCase {
	return []partialUpdateCase{
		{
			key: types.SettingKeyInvoiceConfig,
			requests: []map[string]interface{}{
				{"prefix": "BILL", "suffix_length": 7},
				{"include_zero_value_line_items": true},
				{"auto_finalize": false},
				{"auto_process": false},
				{"finalization_delay_seconds": 0},
			},
			want: map[string]string{
				"finalization_delay_seconds":    "0",
				"auto_finalize":                 "false",
				"auto_process":                  "false",
				"prefix":                        "BILL",
				"suffix_length":                 "7",
				"include_zero_value_line_items": "true",
				"format":                        string(types.InvoiceNumberFormatYYYYMM),
				"timezone":                      types.DefaultTimezone,
				"start_sequence":                "1",
			},
		},
		{
			key: types.SettingKeySubscriptionConfig,
			requests: []map[string]interface{}{
				{"auto_cancellation_enabled": true},
				{"grace_period_days": 10},
			},
			want: map[string]string{"auto_cancellation_enabled": "true", "grace_period_days": "10"},
		},
		{
			key:      types.SettingKeyInvoicePDFConfig,
			requests: []map[string]interface{}{{"group_by": []string{"feature_name"}}},
			want:     map[string]string{"group_by": "[feature_name]", "template_name": string(types.TemplateInvoiceDefault)},
		},
		{
			key: types.SettingKeyTenantConfig,
			requests: []map[string]interface{}{
				{"max_users": 25},
				{"production": 1},
			},
			want: map[string]string{"max_users": "25", "production": "1", "development": "2"},
		},
		{
			key:      types.SettingKeyCustomerOnboarding,
			requests: []map[string]interface{}{{"actions": []interface{}{}}},
			want:     map[string]string{"workflow_type": "customer_onboarding"},
		},
		{
			key:      types.SettingKeyPrepareProcessedEvents,
			requests: []map[string]interface{}{{"actions": []interface{}{}}},
			want:     map[string]string{"workflow_type": "prepare_processed_events"},
		},
		{
			key:      types.SettingKeyCustomAnalytics,
			requests: []map[string]interface{}{{"rules": []interface{}{}}},
			want:     map[string]string{"rules": "[]"},
		},
		{
			// Enabling alone passes because the default critical threshold is merged in.
			key:      types.SettingKeyWalletBalanceAlertConfig,
			requests: []map[string]interface{}{{"alert_enabled": true}},
			want:     map[string]string{"alert_enabled": "true", "alert_threshold_type": string(types.AlertThresholdTypeAbsolute)},
			nonEmpty: []string{"critical"},
		},
		{
			key:      types.SettingKeySubscriptionAlertConfig,
			requests: []map[string]interface{}{{"alert_enabled": true}},
			want:     map[string]string{"alert_enabled": "true"},
		},
		{
			key:      types.SettingKeyEntitlementAlertConfig,
			requests: []map[string]interface{}{{"alert_enabled": true}},
			want:     map[string]string{"alert_enabled": "true"},
		},
		{
			key:      types.SettingKeyCustomerPortalConfig,
			requests: []map[string]interface{}{{"version": "2.0"}},
			want:     map[string]string{"version": "2.0"},
			nonEmpty: []string{"sections", "plan_change"},
		},
		{
			key: types.SettingKeyEventIngestionFilter,
			requests: []map[string]interface{}{
				{"allowed_external_customer_ids": []string{"cust_1"}},
				{"enabled": true},
			},
			want: map[string]string{"enabled": "true", "allowed_external_customer_ids": "[cust_1]"},
		},
		{
			key: types.SettingKeyPaymentMandateLimits,
			requests: []map[string]interface{}{
				{"mandate_limits": map[string]interface{}{"UPI": map[string]interface{}{"max_amount": "5000", "currency": "INR"}}},
			},
			want: map[string]string{"mandate_limits": "map[UPI:map[currency:INR max_amount:5000]]"},
		},
		{
			// Enabling alone passes because the stored slabs are merged in.
			key: types.SettingKeyBonusCreditsTopupConfig,
			requests: []map[string]interface{}{
				{"slabs": []map[string]interface{}{
					{"threshold": "100", "operator": "gte", "bonus": map[string]interface{}{"type": "flat", "value": "50"}},
				}},
				{"enabled": true},
			},
			want:     map[string]string{"enabled": "true"},
			nonEmpty: []string{"slabs"},
		},
		{
			key:      types.SettingKeyDraftInvoiceRecomputeConfig,
			requests: []map[string]interface{}{{"enabled": true}},
			want:     map[string]string{"enabled": "true"},
		},
		{
			// Both fields are API-immutable, so the request is accepted and ignored.
			key:      types.SettingKeyUsageAlertConfig,
			requests: []map[string]interface{}{{"schedule_delay_seconds": 60}},
			want:     map[string]string{"schedule_delay_seconds": "0", "stale_after_seconds": "0"},
		},
		{
			key:      types.SettingKeyWalletTopupConfig,
			requests: []map[string]interface{}{{"free_credit_limit_per_transaction": "500"}},
			want:     map[string]string{"free_credit_limit_per_transaction": "500", "min_topup_amount_per_currency": "map[USD:1]"},
		},
		{
			key:      types.SettingKeyWalletBalanceConfig,
			requests: []map[string]interface{}{{"exclude_invoiced_overdraft_amount": true}},
			want:     map[string]string{"exclude_invoiced_overdraft_amount": "true"},
		},
		{
			key: types.SettingKeyCustomCurrencyConfig,
			requests: []map[string]interface{}{
				{"default_fiat_currency": "usd"},
				{"custom_currencies": map[string]interface{}{
					"pts": map[string]interface{}{"name": "Points", "symbol": "P", "fiat_conversion_factors": map[string]interface{}{"usd": "0.01"}},
				}},
			},
			want:     map[string]string{"default_fiat_currency": "usd"},
			nonEmpty: []string{"custom_currencies"},
		},
		{
			// Enabling alone passes because the stored provider is merged in.
			key: types.SettingKeyTaxConfig,
			requests: []map[string]interface{}{
				{"provider": string(types.TaxProviderStripe)},
				{"enabled": true},
			},
			want: map[string]string{"enabled": "true", "provider": string(types.TaxProviderStripe)},
		},
		{
			key:      types.SettingKeyRevenueRecognitionConfig,
			requests: []map[string]interface{}{{"enabled": true}},
			want:     map[string]string{"enabled": "true"},
		},
		{
			key:      types.SettingKeyTransactionsConfig,
			requests: []map[string]interface{}{{"enabled": true}},
			want:     map[string]string{"enabled": "true"},
		},
		{
			key:      types.SettingKeyEmailNotificationConfig,
			requests: []map[string]interface{}{{"attach_invoice_pdf": false}},
			want: map[string]string{
				"attach_invoice_pdf": "false",
				"enabled":            "false",
				"auto_send":          "map[enabled:false entities:[invoice]]",
			},
		},
	}
}

func (s *SettingsServiceSuite) TestUpdateSettingByKey_PartialUpdate() {
	for _, tc := range partialUpdateCases() {
		s.Run(string(tc.key), func() {
			for i, value := range tc.requests {
				_, err := s.update(s.service, s.GetContext(), tc.key, value)
				s.Require().NoError(err, "request %d: %v", i+1, value)
			}

			resp, err := s.service.GetSettingByKey(s.GetContext(), tc.key)
			s.Require().NoError(err)

			for field, want := range tc.want {
				s.Equal(want, fmt.Sprint(resp.Value[field]), "field %q", field)
			}
			for _, field := range tc.nonEmpty {
				s.NotEmpty(resp.Value[field], "field %q", field)
			}
		})
	}
}

// Every key the settings API serves must have a partial update case above.
func (s *SettingsServiceSuite) TestUpdateSettingByKey_PartialUpdateCoversEveryKey() {
	covered := map[types.SettingKey]bool{
		types.SettingKeySAMLConfig:          true, // TestUpdateSettingByKey_SAMLPartialUpdate
		types.SettingKeyBillingEntityConfig: true, // TestUpdateSettingByKey_BillingEntityConfigRejected
		types.SettingKeyCollectionsConfig:   true, // TestCollectionsConfig_IsKeptInStepWithEmails
		types.SettingKeyBrandingConfig:      true, // rejected by rejectAPIReadOnlySetting, as billing_entity_config is
		types.SettingKeyARRConfig:           true, // operator-only; rejected by rejectAPIReadOnlySetting
	}
	for _, tc := range partialUpdateCases() {
		covered[tc.key] = true
	}

	defaults, err := domainSettings.GetDefaults()
	s.Require().NoError(err)
	for key := range defaults {
		// Not dispatched by UpdateSettingByKey, so it cannot be written through the settings API.
		if key == types.SettingKeyRevenueAnalyticsConfig {
			continue
		}
		s.True(covered[key], "setting %q has no partial update case", key)
	}
}

func (s *SettingsServiceSuite) TestUpdateSettingByKey_SAMLPartialUpdate() {
	// The real validator lives in the saml package, which imports this one, so a
	// stand-in enforcing one of its rules checks that the merged value reaches it.
	domainSettings.RegisterSAMLConfigValidator(func(value map[string]interface{}) error {
		if value["enabled"] == true && value["idp_sso_url"] == "" {
			return ierr.NewError("idp_sso_url is required when SAML is enabled").Mark(ierr.ErrValidation)
		}
		return nil
	})
	defer domainSettings.RegisterSAMLConfigValidator(nil)

	svc := s.newService(true)
	ctx := context.WithValue(s.GetContext(), types.CtxRoles, []string{types.RoleSuperAdmin.String()})

	_, err := s.update(svc, ctx, types.SettingKeySAMLConfig, map[string]interface{}{"enabled": true})
	s.Require().Error(err, "enabling with no identity provider stored must fail")
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)

	_, err = s.update(svc, ctx, types.SettingKeySAMLConfig, map[string]interface{}{
		"idp_entity_id":   "https://idp.example.com",
		"idp_sso_url":     "https://idp.example.com/sso",
		"idp_certificate": "cert",
	})
	s.Require().NoError(err)

	resp, err := s.update(svc, ctx, types.SettingKeySAMLConfig, map[string]interface{}{"enabled": true})
	s.Require().NoError(err, "enabling alone must pass once the identity provider is stored")
	s.Equal(true, resp.Value["enabled"])
	s.Equal("https://idp.example.com/sso", resp.Value["idp_sso_url"])
	s.Equal(false, resp.Value["active"])
}

// billing_entity_config is read-only through the settings API, partial or not.
func (s *SettingsServiceSuite) TestUpdateSettingByKey_BillingEntityConfigRejected() {
	_, err := s.update(s.service, s.GetContext(), types.SettingKeyBillingEntityConfig, map[string]interface{}{"mode": "single"})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}

// Validation still applies to the merged value: an invalid field sent on its
// own is rejected.
func (s *SettingsServiceSuite) TestUpdateSettingByKey_InvalidFieldRejected() {
	_, err := s.update(s.service, s.GetContext(), types.SettingKeyInvoiceConfig, map[string]interface{}{"format": "MMYYYY"})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}

func (s *SettingsServiceSuite) TestFeatureFlags_Resolution() {
	tests := []struct {
		name        string
		flag        types.FeatureFlag
		defaultOn   bool
		stored      map[string]interface{}
		fetchFails  bool
		wantEnabled bool
		wantErr     bool
	}{
		{name: "default off, no override", flag: types.FeatureFlagDunning, wantEnabled: false},
		{name: "default off, override on", flag: types.FeatureFlagDunning, stored: map[string]interface{}{"enabled": true}, wantEnabled: true},
		{name: "default on, no override", flag: types.FeatureFlagDunning, defaultOn: true, wantEnabled: true},
		{name: "default on, override off", flag: types.FeatureFlagDunning, defaultOn: true, stored: map[string]interface{}{"enabled": false}, wantEnabled: false},
		{name: "default on, override on", flag: types.FeatureFlagDunning, defaultOn: true, stored: map[string]interface{}{"enabled": true}, wantEnabled: true},
		{name: "default off, override off", flag: types.FeatureFlagDunning, stored: map[string]interface{}{"enabled": false}, wantEnabled: false},
		{name: "fetch fails", flag: types.FeatureFlagDunning, defaultOn: true, fetchFails: true, wantErr: true},
		{name: "default on, stored row without enabled", flag: types.FeatureFlagDunning, defaultOn: true, stored: map[string]interface{}{}, wantEnabled: true},
		{name: "revrec default on, override off", flag: types.FeatureFlagRevRec, defaultOn: true, stored: map[string]interface{}{"enabled": false}, wantEnabled: false},
		{name: "revrec default on, no override", flag: types.FeatureFlagRevRec, defaultOn: true, wantEnabled: true},
		{name: "revrec default off, override on", flag: types.FeatureFlagRevRec, stored: map[string]interface{}{"enabled": true}, wantEnabled: true},
		{name: "transactions default off, no override", flag: types.FeatureFlagTransactions, wantEnabled: false},
		{name: "transactions default on, no override", flag: types.FeatureFlagTransactions, defaultOn: true, wantEnabled: true},
		{name: "transactions default on, override off", flag: types.FeatureFlagTransactions, defaultOn: true, stored: map[string]interface{}{"enabled": false}, wantEnabled: false},
		{name: "arr default off, no override", flag: types.FeatureFlagARR, wantEnabled: false},
		{name: "arr default on, no override", flag: types.FeatureFlagARR, defaultOn: true, wantEnabled: true},
		{name: "arr default on, override off", flag: types.FeatureFlagARR, defaultOn: true, stored: map[string]interface{}{"enabled": false}, wantEnabled: false},
		{name: "arr default off, override on", flag: types.FeatureFlagARR, stored: map[string]interface{}{"enabled": true}, wantEnabled: true},
	}
	for i, tc := range tests {
		s.Run(tc.name, func() {
			ctx := types.SetEnvironmentID(s.GetContext(), fmt.Sprintf("env_resolution_%d", i))
			if tc.stored != nil {
				s.storeSetting(ctx, tc.flag.SettingKey(), tc.stored)
			}

			cfg := *s.GetConfig()
			cfg.FeatureConfigs = config.FeatureConfigs{tc.flag: {Enabled: tc.defaultOn}}
			var repo domainSettings.Repository = s.GetStores().SettingsRepo
			if tc.fetchFails {
				repo = failingSettingsRepo{Repository: repo}
			}
			svc := NewSettingsService(ServiceParams{Logger: s.GetLogger(), Config: &cfg, DB: s.GetDB(), SettingsRepo: repo})

			enabled, err := svc.IsFeatureEnabled(ctx, tc.flag)
			if tc.wantErr {
				s.Require().Error(err)
				return
			}
			s.Require().NoError(err)
			s.Equal(tc.wantEnabled, enabled)

			resp, err := svc.GetSettingByKey(ctx, types.SettingKeyFeatureConfigs)
			s.Require().NoError(err)
			s.Equal(types.SettingKeyFeatureConfigs, resp.Key)
			s.Equal(types.FeatureConfig{Enabled: tc.wantEnabled}, resp.Value[string(tc.flag)])
		})
	}
}

func (s *SettingsServiceSuite) TestFeatureConfigs_ListsEveryFeatureForTheEnvironment() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_feature_configs")
	s.storeSetting(ctx, types.SettingKeyCollectionsConfig, map[string]interface{}{"enabled": false})
	s.storeSetting(ctx, types.SettingKeyInvoiceConfig, map[string]interface{}{"enabled": true})
	s.storeSetting(types.SetEnvironmentID(ctx, "env_feature_configs_other"), types.SettingKeyTransactionsConfig, map[string]interface{}{"enabled": true})

	cfg := *s.GetConfig()
	cfg.FeatureConfigs = config.FeatureConfigs{
		types.FeatureFlagDunning: {Enabled: true},
		types.FeatureFlagRevRec:  {Enabled: true},
	}
	svc := NewSettingsService(ServiceParams{Logger: s.GetLogger(), Config: &cfg, DB: s.GetDB(), SettingsRepo: s.GetStores().SettingsRepo})

	resp, err := svc.GetSettingByKey(ctx, types.SettingKeyFeatureConfigs)
	s.Require().NoError(err)
	s.Equal(map[string]interface{}{
		string(types.FeatureFlagDunning):      types.FeatureConfig{Enabled: false},
		string(types.FeatureFlagRevRec):       types.FeatureConfig{Enabled: true},
		string(types.FeatureFlagTransactions): types.FeatureConfig{Enabled: false},
		string(types.FeatureFlagARR):          types.FeatureConfig{Enabled: false},
	}, resp.Value)
}

func (s *SettingsServiceSuite) TestFeatureConfigs_ReadOnly() {
	_, err := s.update(s.service, s.GetContext(), types.SettingKeyFeatureConfigs, map[string]interface{}{"dunning": map[string]interface{}{"enabled": true}})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)

	err = s.service.DeleteSettingByKey(s.GetContext(), types.SettingKeyFeatureConfigs)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}

// e.g. the global switch is on and an environment stores only a method: it stays on, and the update starts its rebuild.
func (s *SettingsServiceSuite) TestRevenueRecognitionConfig_UpdateStartsBackfill() {
	temporalSvc := &arrStubTemporalService{}
	orig := arrTemporalService
	arrTemporalService = func() temporalservice.TemporalService { return temporalSvc }
	defer func() { arrTemporalService = orig }()

	method := map[string]interface{}{"amortization_method": string(types.AmortizationDaily)}
	tests := []struct {
		name       string
		globalOn   bool
		value      map[string]interface{}
		startErr   error
		wantStarts int
	}{
		{name: "enabled by the setting", value: map[string]interface{}{"enabled": true}, wantStarts: 1},
		{name: "only a method, global switch on", globalOn: true, value: method, wantStarts: 1},
		{name: "only a method, global switch off", value: method},
		{name: "disabled by the setting, global switch on", globalOn: true, value: map[string]interface{}{"enabled": false}},
		{name: "a rebuild already running does not fail the update", value: map[string]interface{}{"enabled": true},
			startErr: serviceerror.NewWorkflowExecutionAlreadyStarted("already running", "", "run_1"), wantStarts: 1},
	}
	for i, tc := range tests {
		s.Run(tc.name, func() {
			ctx := types.SetEnvironmentID(s.GetContext(), fmt.Sprintf("env_revrec_%d", i))
			cfg := *s.GetConfig()
			cfg.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagRevRec: {Enabled: tc.globalOn}}
			svc := NewSettingsService(ServiceParams{Logger: s.GetLogger(), Config: &cfg, DB: s.GetDB(), SettingsRepo: s.GetStores().SettingsRepo})
			temporalSvc.calls, temporalSvc.startErr = nil, tc.startErr

			_, err := s.update(svc, ctx, types.SettingKeyRevenueRecognitionConfig, tc.value)

			s.Require().NoError(err)
			s.Require().Len(temporalSvc.calls, tc.wantStarts)
			if tc.wantStarts > 0 {
				s.Equal("revenue-recognition-backfill-"+types.GetEnvironmentID(ctx), temporalSvc.calls[0].opts.ID)
				s.Equal(types.TemporalRevenueRecognitionBackfillWorkflow, temporalSvc.calls[0].wfType)
			}
		})
	}

}

func (s *SettingsServiceSuite) TestFeatureFlags_Isolation() {
	overriddenCtx := s.GetContext()
	s.storeSetting(overriddenCtx, types.SettingKeyRevenueRecognitionConfig, map[string]interface{}{"enabled": true})

	tests := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{name: "overridden environment", ctx: overriddenCtx, want: true},
		{name: "other environment of the same tenant", ctx: types.SetEnvironmentID(overriddenCtx, "env_other"), want: false},
		{name: "same environment id under another tenant", ctx: types.SetTenantID(overriddenCtx, "tenant_other"), want: false},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			enabled, err := s.service.IsFeatureEnabled(tc.ctx, types.FeatureFlagRevRec)
			s.Require().NoError(err)
			s.Equal(tc.want, enabled)
		})
	}
}

func (s *SettingsServiceSuite) TestFeatureFlags_UnknownFlagRejected() {
	_, err := s.service.IsFeatureEnabled(s.GetContext(), "billing")
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}

func (s *SettingsServiceSuite) storeSetting(ctx context.Context, key types.SettingKey, value map[string]interface{}) {
	err := s.GetStores().SettingsRepo.Create(ctx, &domainSettings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		BaseModel:     types.GetDefaultBaseModel(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		Key:           key,
		Value:         value,
	})
	s.Require().NoError(err)
}

func (s *SettingsServiceSuite) TestCustomerPortalConfig_PlanChangeOffersOnlyExistingPlans() {
	ctx := s.GetContext()
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{
		ID:            "plan_pro",
		Name:          "Pro",
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	tests := []struct {
		name     string
		planIDs  []string
		disabled bool
		wantErr  bool
	}{
		{name: "existing plan", planIDs: []string{"plan_pro"}},
		{name: "unknown plan", planIDs: []string{"plan_pro", "plan_missing"}, wantErr: true},
		{name: "disabling needs neither rules nor published plans", planIDs: []string{"plan_pro", "plan_missing"}, disabled: true},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			plans := make([]map[string]interface{}, 0, len(tt.planIDs))
			for _, planID := range tt.planIDs {
				plans = append(plans, map[string]interface{}{"plan_id": planID, "tier": 1})
			}
			planChange, err := utils.ToMap(domainSettings.DefaultCustomerPortalPlanChange())
			s.Require().NoError(err)
			planChange["enabled"] = true
			planChange["plans"] = plans
			if tt.disabled {
				planChange = map[string]interface{}{"enabled": false, "plans": plans}
			}

			_, err = s.update(s.service, ctx, types.SettingKeyCustomerPortalConfig, map[string]interface{}{"plan_change": planChange})
			if tt.wantErr {
				s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
				return
			}
			s.Require().NoError(err)

			stored, err := s.service.GetSettingByKey(ctx, types.SettingKeyCustomerPortalConfig)
			s.Require().NoError(err)
			cfg, err := utils.ToStruct[domainSettings.CustomerPortalConfig](stored.Value)
			s.Require().NoError(err)
			s.Equal(!tt.disabled, lo.FromPtr(cfg.PlanChange.Enabled))
			s.Equal(tt.planIDs, cfg.PlanChange.PlanIDs())
		})
	}
}

func (s *SettingsServiceSuite) TestUpdateSettingByKey_NilValueRejected() {
	_, err := s.update(s.service, s.GetContext(), types.SettingKeyInvoiceConfig, nil)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}

func (s *SettingsServiceSuite) TestARRConfig_InvalidValueRejected() {
	_, err := s.service.UpdateSettingByKeyUnchecked(s.GetContext(), types.SettingKeyARRConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"enabled": "yes"}})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)

	_, err = s.update(s.service, s.GetContext(), types.SettingKeyARRConfig, map[string]interface{}{"enabled": true})
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected public settings API update of arr_config to be rejected, got %v", err)
}

func (s *SettingsServiceSuite) TestARRConfig_CalcVersionOnlyUpdatePreservesGlobalEnabled() {
	ctx := s.GetContext()
	cfg := *s.GetConfig()
	cfg.FeatureConfigs = config.FeatureConfigs{
		types.FeatureFlagARR: {Enabled: true},
	}
	svc := NewSettingsService(ServiceParams{
		Logger:       s.GetLogger(),
		Config:       &cfg,
		DB:           s.GetDB(),
		SettingsRepo: s.GetStores().SettingsRepo,
	})

	_, err := svc.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"calc_version": 2}})
	s.Require().NoError(err)

	enabled, err := svc.IsFeatureEnabled(ctx, types.FeatureFlagARR)
	s.Require().NoError(err)
	s.True(enabled, "version-only update must not overwrite inherited global enabled=true")

	_, err = svc.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{Value: map[string]interface{}{"enabled": false}})
	s.Require().NoError(err)
	enabled, err = svc.IsFeatureEnabled(ctx, types.FeatureFlagARR)
	s.Require().NoError(err)
	s.False(enabled)
}
