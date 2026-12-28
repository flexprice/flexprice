package settings

import (
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// DefaultSettingValue represents a default setting configuration
type DefaultSettingValue struct {
	Key          types.SettingKey       `json:"key"`
	DefaultValue map[string]interface{} `json:"default_value"`
	Description  string                 `json:"description"`
}

func typedDefaults() map[types.SettingKey]any {
	return map[types.SettingKey]any{
		types.SettingKeyInvoiceConfig: types.InvoiceConfig{
			InvoiceNumberPrefix:                    "INV",
			InvoiceNumberFormat:                    types.InvoiceNumberFormatYYYYMM,
			InvoiceNumberStartSequence:             1,
			InvoiceNumberTimezone:                  types.DefaultTimezone,
			InvoiceNumberSeparator:                 "-",
			InvoiceNumberSuffixLength:              5,
			DueDateDays:                            lo.ToPtr(1),
			AutoCompletePurchasedCreditTransaction: false,
			FinalizationDelaySeconds:               7200, // 2 hours
			AutoFinalize:                           true,
			IncludeZeroValueLineItems:              false,
			AutoProcess:                            true,
		},
		types.SettingKeySubscriptionConfig: SubscriptionConfig{
			GracePeriodDays:         3,
			AutoCancellationEnabled: false,
			RenewalInvoiceLeadDays:  0,
		},
		types.SettingKeyInvoicePDFConfig: InvoicePDFConfig{
			TemplateName: types.TemplateInvoiceDefault,
			GroupBy:      []string{},
		},
		types.SettingKeyTenantConfig: TenantConfig{
			Production:  0,
			Development: 2,
			MaxUsers:    10,
		},
		types.SettingKeyWalletBalanceAlertConfig: types.AlertSettings{
			Critical: &types.AlertThreshold{
				Threshold: decimal.NewFromFloat(0.0),
				Condition: types.AlertConditionBelow,
			},
			AlertEnabled: lo.ToPtr(false), // Disabled by default, users must explicitly enable
			// Stated explicitly: this default is the base map that stored tenant values are
			// overlaid onto, so omitting it leaves the resolved config with no threshold type.
			AlertThresholdType: types.AlertThresholdTypeAbsolute,
		},
		// Subscription and entitlement alert toggles: pure on/off — thresholds live
		// per-row in alert_settings (subscription) and per-grant (entitlement).
		types.SettingKeySubscriptionAlertConfig: types.AlertToggleConfig{AlertEnabled: lo.ToPtr(false)},
		types.SettingKeyEntitlementAlertConfig:  types.AlertToggleConfig{AlertEnabled: lo.ToPtr(false)},
		types.SettingKeyCustomerPortalConfig:    DefaultCustomerPortalConfig(),
		types.SettingKeyEventIngestionFilter: EventIngestionFilterConfig{
			Enabled:                    false,
			AllowedExternalCustomerIDs: []string{},
		},
		types.SettingKeyBonusCreditsTopupConfig: BonusCreditsTopupConfig{
			Enabled: false,
			Slabs:   []BonusCreditsSlab{},
		},
		types.SettingKeyPaymentMandateLimits: PaymentMandateLimits{
			MandateLimits: map[types.PaymentMethodType]MandateLimit{
				types.PaymentMethodTypeUPI: {MaxAmount: decimal.NewFromInt(100000), Currency: "INR"},
			},
		},
		types.SettingKeyDraftInvoiceRecomputeConfig: DraftInvoiceRecomputeConfig{Enabled: false},
		types.SettingKeyRevenueAnalyticsConfig:      RevenueAnalyticsConfig{Enabled: false},
		types.SettingKeyUsageAlertConfig:            UsageAlertConfig{},
		types.SettingKeyWalletTopupConfig: WalletTopupConfig{
			FreeCreditLimitPerTransaction: decimal.Zero,
			MinTopupAmountPerCurrency: map[string]decimal.Decimal{
				"USD": decimal.NewFromInt(1),
			},
		},
		types.SettingKeyWalletBalanceConfig: WalletBalanceConfig{},
	}
}

// GetDefaults returns the default settings configuration for all setting keys.
func GetDefaults() (map[types.SettingKey]DefaultSettingValue, error) {
	valuesByKey := make(map[types.SettingKey]map[string]interface{})
	for key, config := range typedDefaults() {
		value, err := utils.ToMap(config)
		if err != nil {
			return nil, err
		}
		valuesByKey[key] = value
	}

	for key, value := range rawDefaults() {
		valuesByKey[key] = value
	}

	defaults := make(map[types.SettingKey]DefaultSettingValue, len(descriptionsByKey))
	for key, description := range descriptionsByKey {
		defaults[key] = DefaultSettingValue{
			Key:          key,
			DefaultValue: valuesByKey[key],
			Description:  description,
		}
	}
	return defaults, nil
}

func rawDefaults() map[types.SettingKey]map[string]interface{} {
	return map[types.SettingKey]map[string]interface{}{
		// WorkflowConfig lives in the service package, so workflow defaults are plain maps.
		types.SettingKeyCustomerOnboarding: {
			"workflow_type": "customer_onboarding",
			"actions":       []interface{}{},
		},
		types.SettingKeyPrepareProcessedEvents: {
			"workflow_type": "prepare_processed_events",
			"actions":       []interface{}{},
		},
		types.SettingKeyCustomAnalytics: {
			"rules": []interface{}{},
		},
		types.SettingKeySAMLConfig: {
			"enabled":         false,
			"active":          false,
			"enforce_sso":     false,
			"idp_entity_id":   "",
			"idp_sso_url":     "",
			"idp_certificate": "",
			"email_attribute": "",
			"default_role":    string(types.RoleAllReader),
		},
		types.SettingKeyCustomCurrencyConfig: {
			"custom_currencies":     map[string]interface{}{},
			"default_fiat_currency": "",
		},
		// Empty, so the zero value decides: no external engine, and tax is calculated
		// natively exactly as it is for a tenant that has never held this setting.
		types.SettingKeyTaxConfig:                {},
		types.SettingKeyRevenueRecognitionConfig: {"enabled": false},
		types.SettingKeyBillingEntityConfig:      {"mode": string(types.BillingEntityModeOff)},
		types.SettingKeyEmailNotificationConfig: {
			"enabled":            false,
			"attach_invoice_pdf": true,
			"auto_send":          map[string]interface{}{"enabled": false, "entities": []string{string(types.SystemEntityTypeInvoice)}},
		},
		types.SettingKeyCollectionsConfig:  {"enabled": false},
		types.SettingKeyTransactionsConfig: {"enabled": false},
		types.SettingKeyARRConfig:          {},
		types.SettingKeyBrandingConfig:     {},
	}
}

var descriptionsByKey = map[types.SettingKey]string{
	types.SettingKeyInvoiceConfig:               "Default configuration for invoice generation and management",
	types.SettingKeySubscriptionConfig:          "Default configuration for subscription auto-cancellation (grace period and enabled flag)",
	types.SettingKeyInvoicePDFConfig:            "Default configuration for invoice PDF generation",
	types.SettingKeyTenantConfig:                "Default configuration for tenant (environment creation limits, production and sandbox)",
	types.SettingKeyCustomerOnboarding:          "Default configuration for customer onboarding workflow",
	types.SettingKeyWalletBalanceAlertConfig:    "Default configuration for wallet balance alert configuration",
	types.SettingKeySubscriptionAlertConfig:     "Tenant-wide toggle for subscription spend alert evaluation (per-row thresholds live in alert_settings)",
	types.SettingKeyEntitlementAlertConfig:      "Tenant-wide toggle for entitlement grant alert evaluation (threshold/exhaustion)",
	types.SettingKeyPrepareProcessedEvents:      "Configuration for preparing processed events (auto-create missing feature/meter/price and optional subscription rollout)",
	types.SettingKeyCustomAnalytics:             "Configuration for custom analytics calculations (e.g., revenue per minute)",
	types.SettingKeyCustomerPortalConfig:        "Configuration for the customer self-service portal (branding, allowed sections, permissions)",
	types.SettingKeyEventIngestionFilter:        "Controls which external customer IDs are forwarded from raw events to the events pipeline (pilot allowlist)",
	types.SettingKeyBonusCreditsTopupConfig:     "Slab-based bonus credit rules applied automatically to purchased wallet top-ups",
	types.SettingKeyPaymentMandateLimits:        "Per-rail auto-charge ceilings (e.g. UPI Autopay) used to cap mandate amounts; not an opt-in switch",
	types.SettingKeySAMLConfig:                  "SAML 2.0 identity provider configuration for dashboard single sign-on",
	types.SettingKeyDraftInvoiceRecomputeConfig: "Gates the daily draft-and-compute job: when enabled, every active subscription's current-period draft invoice is created if missing and recomputed once per day (never finalized)",
	types.SettingKeyRevenueAnalyticsConfig:      "Gates the revenue_facts rollup for this tenant/environment: when enabled, the scheduled dirty-scan decomposes its active subscriptions into provisional revenue facts",
	types.SettingKeyUsageAlertConfig:            "Flexprice-managed tuning of the usage alert workflow (debounce delay, staleness bound); zero uses the deployment default",
	types.SettingKeyWalletTopupConfig:           "Guard rails for wallet top-up operations (e.g. free credit limit per transaction)",
	types.SettingKeyWalletBalanceConfig:         "How the real-time balance computes for every wallet in the environment; today only whether unpaid invoice amounts count against it",
	types.SettingKeyCustomCurrencyConfig:        "Tenant-defined custom currencies and their fiat conversion factors. Empty means no enforcement",
	types.SettingKeyTaxConfig:                   "Which external tax engine calculates tax, if any. Absent or disabled means the native engine",
	types.SettingKeyRevenueRecognitionConfig:    "Enable revenue recognition",
	types.SettingKeyBillingEntityConfig:         "Billing entities mode of the environment; set only by enabling billing entities",
	types.SettingKeyEmailNotificationConfig:     "How Flexprice emails customers in this environment",
	types.SettingKeyCollectionsConfig:           "Enable Collections (the board and payment reminders); needs emails to be enabled",
	types.SettingKeyTransactionsConfig:          "Enable Transactions (payments and reconciliation)",
	types.SettingKeyARRConfig:                   "Enable ARR Waterfall analytics",
	types.SettingKeyBrandingConfig:              "Logo and icon image keys of the environment; set only by the environment branding endpoints",
}
