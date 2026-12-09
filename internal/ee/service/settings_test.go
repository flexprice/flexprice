package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"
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
			},
			want: map[string]string{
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
			nonEmpty: []string{"sections"},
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
			key:      types.SettingKeyEmailNotificationConfig,
			requests: []map[string]interface{}{{"attach_invoice_pdf": false}},
			want: map[string]string{
				"attach_invoice_pdf": "false",
				"enabled":            "false",
				"auto_send":          "map[enabled:false entities:[invoice]]",
			},
		},
		{
			key: types.SettingKeyUIFeatureFlags,
			requests: []map[string]interface{}{
				{"flags": []map[string]interface{}{{"key": "dunning", "is_enabled": true, "value": "v1"}}},
				{"flags": []map[string]interface{}{{"key": "transactions", "is_enabled": true}}},
				{"flags": []map[string]interface{}{{"key": "dunning", "is_enabled": false}}},
				{"flags": []map[string]interface{}{{"key": "transactions", "value": "beta"}}},
			},
			want: map[string]string{
				"flags": "[map[is_enabled:false key:dunning source:override value:v1] map[is_enabled:true key:transactions source:override value:beta]]",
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
	}
	for _, tc := range partialUpdateCases() {
		covered[tc.key] = true
	}

	defaults, err := types.GetDefaultSettings()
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
	types.RegisterSAMLConfigValidator(func(value map[string]interface{}) error {
		if value["enabled"] == true && value["idp_sso_url"] == "" {
			return ierr.NewError("idp_sso_url is required when SAML is enabled").Mark(ierr.ErrValidation)
		}
		return nil
	})
	defer types.RegisterSAMLConfigValidator(nil)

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
	tests := []struct {
		name  string
		key   types.SettingKey
		value map[string]interface{}
	}{
		{name: "invoice format", key: types.SettingKeyInvoiceConfig, value: map[string]interface{}{"format": "MMYYYY"}},
		{name: "unknown feature flag", key: types.SettingKeyUIFeatureFlags, value: featureFlagsValue(map[string]interface{}{"key": "billing", "is_enabled": true})},
		{name: "empty feature flag key", key: types.SettingKeyUIFeatureFlags, value: featureFlagsValue(map[string]interface{}{"key": "", "is_enabled": true})},
		{name: "non-boolean is_enabled", key: types.SettingKeyUIFeatureFlags, value: featureFlagsValue(map[string]interface{}{"key": "dunning", "is_enabled": "yes"})},
		{name: "non-string value", key: types.SettingKeyUIFeatureFlags, value: featureFlagsValue(map[string]interface{}{"key": "dunning", "value": 5})},
		{name: "duplicate feature flag", key: types.SettingKeyUIFeatureFlags, value: featureFlagsValue(map[string]interface{}{"key": "dunning"}, map[string]interface{}{"key": "dunning"})},
		{name: "no feature flags", key: types.SettingKeyUIFeatureFlags, value: map[string]interface{}{"dunning": true}},
		{name: "inherit with other fields", key: types.SettingKeyUIFeatureFlags, value: featureFlagsValue(map[string]interface{}{"key": "dunning", "inherit": true, "is_enabled": true})},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			_, err := s.update(s.service, s.GetContext(), tc.key, tc.value)
			s.Require().Error(err)
			s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
		})
	}
}

func featureFlagsValue(flags ...map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"flags": flags}
}

// flagState is one flag's expected entry in a feature flags response.
type flagState struct {
	enabled bool
	value   string
	source  types.FeatureFlagSource
}

func featureFlagsResponse(dunning, transactions flagState) map[string]interface{} {
	entry := func(key types.FeatureFlag, state flagState) map[string]interface{} {
		return map[string]interface{}{"key": string(key), "is_enabled": state.enabled, "value": state.value, "source": string(state.source)}
	}
	return map[string]interface{}{"flags": []interface{}{
		entry(types.FeatureFlagDunning, dunning),
		entry(types.FeatureFlagTransactions, transactions),
	}}
}

var (
	defaultOff  = flagState{source: types.FeatureFlagSourceDefault}
	overrideOn  = flagState{enabled: true, source: types.FeatureFlagSourceOverride}
	overrideOff = flagState{source: types.FeatureFlagSourceOverride}
)

// Feature flags inherit the config defaults and are kept apart per tenant and environment.
func (s *SettingsServiceSuite) TestFeatureFlags_DefaultsAndIsolation() {
	key := types.SettingKeyUIFeatureFlags
	enabledCtx := s.GetContext()
	otherEnvCtx := types.SetEnvironmentID(enabledCtx, "env_other")
	otherTenantCtx := types.SetTenantID(enabledCtx, "tenant_other")

	allDefault := featureFlagsResponse(defaultOff, defaultOff)

	resp, err := s.service.GetSettingByKey(enabledCtx, key)
	s.Require().NoError(err)
	s.Equal(allDefault, resp.Value, "an environment with no stored row returns every flag at its default")
	s.Empty(resp.ID, "defaults are not persisted")

	_, err = s.update(s.service, enabledCtx, key, featureFlagsValue(map[string]interface{}{"key": "dunning", "is_enabled": true}))
	s.Require().NoError(err)

	tests := []struct {
		name string
		ctx  context.Context
		want map[string]interface{}
	}{
		{name: "updated environment", ctx: enabledCtx, want: featureFlagsResponse(overrideOn, defaultOff)},
		{name: "other environment of the same tenant", ctx: otherEnvCtx, want: allDefault},
		{name: "same environment id under another tenant", ctx: otherTenantCtx, want: allDefault},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			resp, err := s.service.GetSettingByKey(tc.ctx, key)
			s.Require().NoError(err)
			s.Equal(tc.want, resp.Value)

			enabled, err := s.service.IsFeatureEnabled(tc.ctx, types.FeatureFlagDunning)
			s.Require().NoError(err)
			s.Equal(tc.want["flags"].([]interface{})[0].(map[string]interface{})["is_enabled"], enabled)
		})
	}
}

// The environment's override wins over the config default; with no override, or after inherit, the default applies.
func (s *SettingsServiceSuite) TestFeatureFlags_Resolution() {
	tests := []struct {
		name        string
		defaultOn   bool
		override    map[string]interface{}
		inherit     bool
		wantEnabled bool
		wantSource  types.FeatureFlagSource
	}{
		{name: "default on, override on", defaultOn: true, override: map[string]interface{}{"is_enabled": true}, wantEnabled: true, wantSource: types.FeatureFlagSourceOverride},
		{name: "default on, override off", defaultOn: true, override: map[string]interface{}{"is_enabled": false}, wantEnabled: false, wantSource: types.FeatureFlagSourceOverride},
		{name: "default on, no override", defaultOn: true, wantEnabled: true, wantSource: types.FeatureFlagSourceDefault},
		{name: "default off, override on", override: map[string]interface{}{"is_enabled": true}, wantEnabled: true, wantSource: types.FeatureFlagSourceOverride},
		{name: "default off, override off", override: map[string]interface{}{"is_enabled": false}, wantEnabled: false, wantSource: types.FeatureFlagSourceOverride},
		{name: "default off, no override", wantEnabled: false, wantSource: types.FeatureFlagSourceDefault},
		{name: "default on, override off then inherit", defaultOn: true, override: map[string]interface{}{"is_enabled": false}, inherit: true, wantEnabled: true, wantSource: types.FeatureFlagSourceDefault},
	}
	for i, tc := range tests {
		s.Run(tc.name, func() {
			cfg := *s.GetConfig()
			cfg.FeatureFlags.Defaults = map[types.FeatureFlag]bool{types.FeatureFlagDunning: tc.defaultOn}
			svc := NewSettingsService(ServiceParams{
				Logger:       s.GetLogger(),
				Config:       &cfg,
				DB:           s.GetDB(),
				SettingsRepo: s.GetStores().SettingsRepo,
			})
			ctx := types.SetEnvironmentID(s.GetContext(), fmt.Sprintf("env_resolution_%d", i))

			if tc.override != nil {
				change := map[string]interface{}{"key": "dunning"}
				for k, v := range tc.override {
					change[k] = v
				}
				_, err := s.update(svc, ctx, types.SettingKeyUIFeatureFlags, featureFlagsValue(change))
				s.Require().NoError(err)
			}
			if tc.inherit {
				_, err := s.update(svc, ctx, types.SettingKeyUIFeatureFlags, featureFlagsValue(map[string]interface{}{"key": "dunning", "inherit": true}))
				s.Require().NoError(err)
			}

			resp, err := svc.GetSettingByKey(ctx, types.SettingKeyUIFeatureFlags)
			s.Require().NoError(err)
			s.Equal(featureFlagsResponse(flagState{enabled: tc.wantEnabled, source: tc.wantSource}, defaultOff), resp.Value)

			enabled, err := svc.IsFeatureEnabled(ctx, types.FeatureFlagDunning)
			s.Require().NoError(err)
			s.Equal(tc.wantEnabled, enabled)
		})
	}
}

// Only explicit overrides are stored: inherit removes the flag's entry and leaves the other flags' overrides alone.
func (s *SettingsServiceSuite) TestFeatureFlags_StoresOnlyOverrides() {
	ctx := s.GetContext()
	key := types.SettingKeyUIFeatureFlags

	_, err := s.update(s.service, ctx, key, featureFlagsValue(
		map[string]interface{}{"key": "dunning", "is_enabled": true, "value": "v1"},
		map[string]interface{}{"key": "transactions", "is_enabled": false},
	))
	s.Require().NoError(err)

	resp, err := s.update(s.service, ctx, key, featureFlagsValue(map[string]interface{}{"key": "dunning", "inherit": true}))
	s.Require().NoError(err)
	s.Equal(featureFlagsResponse(defaultOff, overrideOff), resp.Value, "the update returns the resolved flags")

	stored, err := s.GetStores().SettingsRepo.GetByKeyUncached(ctx, types.GetEnvironmentID(ctx), key)
	s.Require().NoError(err)
	overrides, err := utils.ToStruct[types.FeatureFlagOverrides](stored.Value)
	s.Require().NoError(err)
	s.Equal([]types.FeatureFlagOverride{{Key: types.FeatureFlagTransactions, IsEnabled: lo.ToPtr(false)}}, overrides.Flags)
}

// Rows stored before overrides were sparse are read as overrides; retired flags are dropped.
func (s *SettingsServiceSuite) TestFeatureFlags_LegacyRowsReadAsOverrides() {
	tests := []struct {
		name   string
		stored map[string]interface{}
		want   map[string]interface{}
	}{
		{
			name: "every flag stored",
			stored: featureFlagsValue(
				map[string]interface{}{"key": "dunning", "is_enabled": false, "value": ""},
				map[string]interface{}{"key": "transactions", "is_enabled": true, "value": "beta"},
			),
			want: featureFlagsResponse(overrideOff, flagState{enabled: true, value: "beta", source: types.FeatureFlagSourceOverride}),
		},
		{
			name: "missing and retired flags",
			stored: featureFlagsValue(
				map[string]interface{}{"key": "transactions", "is_enabled": true, "value": ""},
				map[string]interface{}{"key": "retired", "is_enabled": true, "value": ""},
			),
			want: featureFlagsResponse(defaultOff, overrideOn),
		},
	}
	for i, tc := range tests {
		s.Run(tc.name, func() {
			ctx := types.SetEnvironmentID(s.GetContext(), fmt.Sprintf("env_legacy_%d", i))
			err := s.GetStores().SettingsRepo.Create(ctx, &domainSettings.Setting{
				ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
				BaseModel:     types.GetDefaultBaseModel(ctx),
				EnvironmentID: types.GetEnvironmentID(ctx),
				Key:           types.SettingKeyUIFeatureFlags,
				Value:         tc.stored,
			})
			s.Require().NoError(err)

			resp, err := s.service.GetSettingByKey(ctx, types.SettingKeyUIFeatureFlags)
			s.Require().NoError(err)
			s.Equal(tc.want, resp.Value)
		})
	}
}

func (s *SettingsServiceSuite) TestUpdateSettingByKey_NilValueRejected() {
	_, err := s.update(s.service, s.GetContext(), types.SettingKeyInvoiceConfig, nil)
	s.Require().Error(err)
	s.True(ierr.IsValidation(err), "expected a validation error, got %v", err)
}
