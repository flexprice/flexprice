package settings

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

func decodeAndValidate[T types.SettingConfig](value map[string]interface{}) error {
	config, err := utils.ToStruct[T](value)
	if err != nil {
		return err
	}
	return config.Validate()
}

// ValidateValue validates a setting value against the shape of its key.
func ValidateValue(key types.SettingKey, value map[string]interface{}) error {
	if err := key.Validate(); err != nil {
		return err
	}

	if value == nil {
		return ierr.NewErrorf("value cannot be nil").
			WithHint("Please provide a valid setting value").
			Mark(ierr.ErrValidation)
	}

	validate, ok := validatorsByKey[key]
	if !ok {
		return ierr.NewErrorf("unknown setting key: %s", key).
			WithHintf("Unknown setting key: %s", key).
			Mark(ierr.ErrValidation)
	}
	return validate(value)
}

var validatorsByKey = map[types.SettingKey]func(value map[string]interface{}) error{
	types.SettingKeyInvoiceConfig:               validateInvoiceConfig,
	types.SettingKeySubscriptionConfig:          decodeAndValidate[SubscriptionConfig],
	types.SettingKeyInvoicePDFConfig:            decodeAndValidate[InvoicePDFConfig],
	types.SettingKeyTenantConfig:                decodeAndValidate[TenantConfig],
	types.SettingKeyCustomerOnboarding:          validateWorkflowShape,
	types.SettingKeyWalletBalanceAlertConfig:    validateAlertSettings,
	types.SettingKeySubscriptionAlertConfig:     decodeAndValidate[types.AlertToggleConfig],
	types.SettingKeyEntitlementAlertConfig:      decodeAndValidate[types.AlertToggleConfig],
	types.SettingKeyPrepareProcessedEvents:      decodeAndValidate[PrepareProcessedEventsConfig],
	types.SettingKeyCustomAnalytics:             decodeAndValidate[CustomAnalyticsConfig],
	types.SettingKeyCustomerPortalConfig:        decodeAndValidate[CustomerPortalConfig],
	types.SettingKeyEventIngestionFilter:        decodeAndValidate[EventIngestionFilterConfig],
	types.SettingKeyBonusCreditsTopupConfig:     decodeAndValidate[BonusCreditsTopupConfig],
	types.SettingKeyPaymentMandateLimits:        decodeAndValidate[PaymentMandateLimits],
	types.SettingKeyDraftInvoiceRecomputeConfig: decodeAndValidate[DraftInvoiceRecomputeConfig],
	types.SettingKeyRevenueAnalyticsConfig:      decodeAndValidate[RevenueAnalyticsConfig],
	types.SettingKeyUsageAlertConfig:            decodeAndValidate[UsageAlertConfig],
	// The rules that matter (certificate parses, identity provider is https, role is
	// assignable) live in the SAML package and run against the raw value.
	types.SettingKeySAMLConfig:               validateSAMLConfig,
	types.SettingKeyWalletTopupConfig:        decodeAndValidate[WalletTopupConfig],
	types.SettingKeyWalletBalanceConfig:      decodeAndValidate[WalletBalanceConfig],
	types.SettingKeyCustomCurrencyConfig:     acceptPartialValue,
	types.SettingKeyTaxConfig:                decodeAndValidate[types.TaxConfig],
	types.SettingKeyRevenueRecognitionConfig: decodeAndValidate[RevenueRecognitionConfig],
	types.SettingKeyBillingEntityConfig:      decodeAndValidate[BillingEntityConfig],
	types.SettingKeyEmailNotificationConfig:  acceptPartialValue,
	types.SettingKeyCollectionsConfig:        decodeAndValidate[CollectionsConfig],
	types.SettingKeyTransactionsConfig:       decodeAndValidate[TransactionsConfig],
	types.SettingKeyARRConfig:                decodeAndValidate[types.FeatureConfig],
	types.SettingKeyBrandingConfig:           decodeAndValidate[types.BrandingConfig],
}

func validateInvoiceConfig(value map[string]interface{}) error {
	if delay, ok := value["finalization_delay_seconds"]; ok && delay == nil {
		return ierr.NewError("finalization_delay_seconds cannot be null").
			WithHint("Send a number of seconds; 0 finalizes invoices immediately").
			Mark(ierr.ErrValidation)
	}
	return decodeAndValidate[types.InvoiceConfig](value)
}

// validateWorkflowShape checks only the structure; WorkflowConfig is validated in the service layer.
func validateWorkflowShape(value map[string]interface{}) error {
	if _, ok := value["workflow_type"]; !ok {
		return ierr.NewError("workflow_type is required").
			WithHint("Please provide a workflow_type").
			Mark(ierr.ErrValidation)
	}
	if _, ok := value["actions"]; !ok {
		return ierr.NewError("actions field is required").
			WithHint("Please provide an actions array").
			Mark(ierr.ErrValidation)
	}
	return nil
}

func validateAlertSettings(value map[string]interface{}) error {
	config, err := utils.ToStruct[types.AlertSettings](value)
	if err != nil {
		return err
	}
	return config.Validate()
}

// acceptPartialValue is lenient: a partial update fragment may omit required fields the merged result already has.
func acceptPartialValue(map[string]interface{}) error {
	return nil
}

// samlConfigValidator holds the SAML package's validation function. The checks need
// the SAML implementation in internal/ee, which the open core cannot import, so the
// SAML package registers it instead.
var samlConfigValidator func(value map[string]interface{}) error

// RegisterSAMLConfigValidator installs the SAML package's validator. Called from
// that package's init, so importing it anywhere in the binary is enough.
func RegisterSAMLConfigValidator(fn func(value map[string]interface{}) error) {
	samlConfigValidator = fn
}

// validateSAMLConfig runs the registered validator against a raw settings value.
// Without one the SAML package is not linked into this binary, and refusing keeps an
// unchecked certificate or http identity provider from being stored.
func validateSAMLConfig(value map[string]interface{}) error {
	if samlConfigValidator == nil {
		return ierr.NewError("saml is not available in this build").
			WithHint("SAML single sign-on is not available on this deployment").
			Mark(ierr.ErrNotFound)
	}
	return samlConfigValidator(value)
}
