package types

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// SettingConfig defines the interface for setting configuration validation
type SettingConfig interface {
	Validate() error
}

type SettingKey string

const (
	SettingKeyInvoiceConfig               SettingKey = "invoice_config"
	SettingKeySubscriptionConfig          SettingKey = "subscription_config"
	SettingKeyInvoicePDFConfig            SettingKey = "invoice_pdf_config"
	SettingKeyTenantConfig                SettingKey = "tenant_config"
	SettingKeyCustomerOnboarding          SettingKey = "customer_onboarding"
	SettingKeyWalletBalanceAlertConfig    SettingKey = "wallet_balance_alert_config"
	SettingKeySubscriptionAlertConfig     SettingKey = "subscription_alert_config"
	SettingKeyEntitlementAlertConfig      SettingKey = "entitlement_alert_config"
	SettingKeyPrepareProcessedEvents      SettingKey = "prepare_processed_events_config"
	SettingKeyCustomAnalytics             SettingKey = "custom_analytics_config"
	SettingKeyCustomerPortalConfig        SettingKey = "customer_portal_config"
	SettingKeyEventIngestionFilter        SettingKey = "event_ingestion_filter"
	SettingKeyBonusCreditsTopupConfig     SettingKey = "bonus_credits_topup_config"
	SettingKeyPaymentMandateLimits        SettingKey = "payment_mandate_limits"
	SettingKeyDraftInvoiceRecomputeConfig SettingKey = "draft_invoice_recompute_config"
	SettingKeySAMLConfig                  SettingKey = "saml_config"
	SettingKeyWalletTopupConfig           SettingKey = "wallet_topup_config"
	SettingKeyWalletBalanceConfig         SettingKey = "wallet_balance_config"
	SettingKeyCustomCurrencyConfig        SettingKey = "custom_currency_config"
	SettingKeyRevenueAnalyticsConfig      SettingKey = "revenue_analytics_config"
	SettingKeyUsageAlertConfig            SettingKey = "usage_alert_config"
	SettingKeyTaxConfig                   SettingKey = "tax_config"
	SettingKeyRevenueRecognitionConfig    SettingKey = "revenue_recognition_config"
	SettingKeyBillingEntityConfig         SettingKey = "billing_entity_config"
	SettingKeyEmailNotificationConfig     SettingKey = "email_notification_config"
	SettingKeyCollectionsConfig           SettingKey = "collections_config"
	SettingKeyTransactionsConfig          SettingKey = "transactions_config"
	SettingKeyARRConfig                   SettingKey = "arr_config"
	SettingKeyFeatureConfigs              SettingKey = "feature_configs"
	SettingKeyBrandingConfig              SettingKey = "branding_config"
)

// IsTenantLevel reports whether the setting applies across all environments.
// SAML must be available before login, when the context has no environment.
func (s SettingKey) IsTenantLevel() bool {
	return s == SettingKeyTenantConfig || s == SettingKeySAMLConfig
}

func (s *SettingKey) Validate() error {

	allowedKeys := []SettingKey{
		SettingKeyInvoiceConfig,
		SettingKeySubscriptionConfig,
		SettingKeyInvoicePDFConfig,
		SettingKeyTenantConfig,
		SettingKeyCustomerOnboarding,
		SettingKeyWalletBalanceAlertConfig,
		SettingKeySubscriptionAlertConfig,
		SettingKeyEntitlementAlertConfig,
		SettingKeyPrepareProcessedEvents,
		SettingKeyCustomAnalytics,
		SettingKeyCustomerPortalConfig,
		SettingKeyEventIngestionFilter,
		SettingKeyBonusCreditsTopupConfig,
		SettingKeyPaymentMandateLimits,
		SettingKeyDraftInvoiceRecomputeConfig,
		SettingKeySAMLConfig,
		SettingKeyWalletTopupConfig,
		SettingKeyWalletBalanceConfig,
		SettingKeyCustomCurrencyConfig,
		SettingKeyRevenueAnalyticsConfig,
		SettingKeyUsageAlertConfig,
		SettingKeyTaxConfig,
		SettingKeyRevenueRecognitionConfig,
		SettingKeyBillingEntityConfig,
		SettingKeyEmailNotificationConfig,
		SettingKeyCollectionsConfig,
		SettingKeyTransactionsConfig,
		SettingKeyARRConfig,
		SettingKeyFeatureConfigs,
		SettingKeyBrandingConfig,
	}

	if !lo.Contains(allowedKeys, *s) {
		return ierr.NewErrorf("invalid setting key: %s", *s).
			WithHint("Please provide a valid setting key").
			WithReportableDetails(map[string]any{
				"allowed": allowedKeys,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SettingsOverride holds the environment settings a customer, subscription or billing entity overrides; unset fields inherit.
type SettingsOverride struct {
	SubscriptionConfig *SubscriptionConfigOverride `json:"subscription_config,omitempty"`
	// BrandingConfig is set only on billing entities, through their branding endpoints.
	BrandingConfig *BrandingConfig `json:"branding_config,omitempty" swaggerignore:"true"`
}

// SubscriptionConfigOverride is the overridable subset of SubscriptionConfig.
type SubscriptionConfigOverride struct {
	GracePeriodDays         *int  `json:"grace_period_days,omitempty" validate:"omitempty,min=0"`
	AutoCancellationEnabled *bool `json:"auto_cancellation_enabled,omitempty"`
}

// TenantEnvironment identifies one tenant and environment pair.
type TenantEnvironment struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// CustomAnalyticsRuleID represents the type of calculation to perform
type CustomAnalyticsRuleID string

const (
	// CustomAnalyticsRuleRevenuePerMinute calculates revenue per minute from millisecond usage
	// Formula: total_cost / (total_usage / 60000)
	// Can be applied to any feature that tracks usage in milliseconds
	CustomAnalyticsRuleRevenuePerMinute CustomAnalyticsRuleID = "revenue-per-minute"
)

// BonusValueType controls whether a slab's bonus is a fixed credit amount or a percentage of
// the credits being purchased.
type BonusValueType string

const (
	BonusValueTypeFlat       BonusValueType = "flat"
	BonusValueTypePercentage BonusValueType = "percentage"
)

// DefaultTimezone is the fallback IANA timezone used when a customer has no
// timezone set. All billing-period math and reset-window math degrade to UTC
// when the timezone is empty or equal to this value.
const DefaultTimezone = "UTC"

// timezoneAbbreviationMap maps common three-letter timezone abbreviations to IANA timezone identifiers
var timezoneAbbreviationMap = map[string]string{
	// Indian Standard Time
	"IST": "Asia/Kolkata",

	// US Timezones
	"EST":  "America/New_York",    // Eastern Standard Time
	"CST":  "America/Chicago",     // Central Standard Time
	"MST":  "America/Denver",      // Mountain Standard Time
	"PST":  "America/Los_Angeles", // Pacific Standard Time
	"HST":  "Pacific/Honolulu",    // Hawaii Standard Time
	"AKST": "America/Anchorage",   // Alaska Standard Time

	// European Timezones
	"GMT": "Europe/London", // Greenwich Mean Time
	"CET": "Europe/Berlin", // Central European Time
	"EET": "Europe/Athens", // Eastern European Time
	"WET": "Europe/Lisbon", // Western European Time
	"BST": "Europe/London", // British Summer Time

	// Asia Pacific
	"JST":  "Asia/Tokyo",       // Japan Standard Time
	"KST":  "Asia/Seoul",       // Korea Standard Time
	"CCT":  "Asia/Shanghai",    // China Coast Time (avoiding CST conflict)
	"AEST": "Australia/Sydney", // Australian Eastern Standard Time
	"AWST": "Australia/Perth",  // Australian Western Standard Time

	// Others
	"MSK": "Europe/Moscow",  // Moscow Standard Time
	"CAT": "Africa/Harare",  // Central Africa Time
	"EAT": "Africa/Nairobi", // East Africa Time
	"WAT": "Africa/Lagos",   // West Africa Time
}

// ResolveTimezone converts timezone abbreviation to IANA identifier or returns the input if it's already valid
func ResolveTimezone(timezone string) string {
	// First check if it's a known abbreviation
	if ianaName, exists := timezoneAbbreviationMap[strings.ToUpper(timezone)]; exists {
		return ianaName
	}

	// If not an abbreviation, return as-is (might be IANA name already)
	return timezone
}

// ValidateTimezone validates a timezone by converting abbreviations and checking with time.LoadLocation
func ValidateTimezone(timezone string) error {
	resolvedTimezone := ResolveTimezone(timezone)
	_, err := time.LoadLocation(resolvedTimezone)
	return err
}

type FeatureFlag string

const (
	FeatureFlagDunning      FeatureFlag = "dunning"
	FeatureFlagRevRec       FeatureFlag = "revrec"
	FeatureFlagTransactions FeatureFlag = "transactions"
	FeatureFlagARR          FeatureFlag = "arr"
)

func AllFeatureFlags() []FeatureFlag {
	return []FeatureFlag{
		FeatureFlagDunning,
		FeatureFlagRevRec,
		FeatureFlagTransactions,
		FeatureFlagARR,
	}
}

var featureFlagSettings = map[FeatureFlag]SettingKey{
	FeatureFlagDunning:      SettingKeyCollectionsConfig,
	FeatureFlagRevRec:       SettingKeyRevenueRecognitionConfig,
	FeatureFlagTransactions: SettingKeyTransactionsConfig,
	FeatureFlagARR:          SettingKeyARRConfig,
}

func (f FeatureFlag) SettingKey() SettingKey {
	return featureFlagSettings[f]
}

func FeatureFlagForSetting(key SettingKey) (FeatureFlag, bool) {
	for flag, settingKey := range featureFlagSettings {
		if settingKey == key {
			return flag, true
		}
	}
	return "", false
}

type FeatureConfig struct {
	Enabled bool `json:"enabled" mapstructure:"enabled"`
}

func (c FeatureConfig) Validate() error {
	return nil
}

func (f FeatureFlag) Validate() error {
	if _, ok := featureFlagSettings[f]; !ok {
		return ierr.NewErrorf("unknown feature flag %q", f).
			WithHintf("Feature flag must be one of %v", AllFeatureFlags()).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BrandingConfig holds the environment's branding image keys; nil means not uploaded.
type BrandingConfig struct {
	LogoKey *string `json:"logo_key,omitempty"`
	IconKey *string `json:"icon_key,omitempty"`
}

func (c BrandingConfig) Validate() error {
	return nil
}

// SetKey sets the image key of one asset; nil clears it.
func (c *BrandingConfig) SetKey(asset BrandingAsset, key *string) {
	if asset == BrandingAssetLogo {
		c.LogoKey = key
		return
	}
	c.IconKey = key
}

// BrandingAsset names one of the two branding images an environment or billing entity can carry.
type BrandingAsset string

const (
	BrandingAssetLogo BrandingAsset = "logo"
	BrandingAssetIcon BrandingAsset = "icon"
)

// Validate requires the asset to be logo or icon.
func (a BrandingAsset) Validate() error {
	if a == "" {
		return ierr.NewError("asset is required").
			WithHint("Asset must be logo or icon").
			Mark(ierr.ErrValidation)
	}
	return validateEnum("asset", a, []BrandingAsset{
		BrandingAssetLogo,
		BrandingAssetIcon,
	})
}
