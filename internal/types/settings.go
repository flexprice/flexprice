package types

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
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
	SettingKeyUIFeatureFlags              SettingKey = "ui_feature_flags"
)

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
		SettingKeyUIFeatureFlags,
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

// DefaultSettingValue represents a default setting configuration
type DefaultSettingValue struct {
	Key          SettingKey             `json:"key"`
	DefaultValue map[string]interface{} `json:"default_value"`
	Description  string                 `json:"description"`
}

// SubscriptionConfig represents the configuration for subscription auto-cancellation
type SubscriptionConfig struct {
	GracePeriodDays         int  `json:"grace_period_days" validate:"required,min=1"`
	AutoCancellationEnabled bool `json:"auto_cancellation_enabled"`
	// PauseGracePeriodDays cancels a paused subscription not resumed within these days, capped at the period end. Unset cancels at the period end.
	PauseGracePeriodDays *int `json:"pause_grace_period_days,omitempty" validate:"omitempty,min=1"`
}

// SettingsOverride holds the environment settings a customer or subscription overrides; unset fields inherit.
type SettingsOverride struct {
	SubscriptionConfig *SubscriptionConfigOverride `json:"subscription_config,omitempty"`
}

// SubscriptionConfigOverride is the overridable subset of SubscriptionConfig.
type SubscriptionConfigOverride struct {
	GracePeriodDays         *int  `json:"grace_period_days,omitempty" validate:"omitempty,min=0"`
	AutoCancellationEnabled *bool `json:"auto_cancellation_enabled,omitempty"`
}

// Validate implements SettingConfig interface
func (c SubscriptionConfig) Validate() error {
	return validator.ValidateRequest(c)
}

// InvoicePDFConfig represents configuration for invoice PDF generation
type InvoicePDFConfig struct {
	TemplateName TemplateName `json:"template_name" validate:"required"`
	GroupBy      []string     `json:"group_by" validate:"omitempty,dive,required"`
}

// Validate implements SettingConfig interface
func (c InvoicePDFConfig) Validate() error {
	if err := validator.ValidateRequest(c); err != nil {
		return err
	}
	// Additional validation for TemplateName enum
	return c.TemplateName.Validate()
}

// TenantConfig represents environment creation limits and user limit configuration
type TenantConfig struct {
	Production  int `json:"production" validate:"omitempty,min=0"`
	Development int `json:"development" validate:"omitempty,min=0"`
	MaxUsers    int `json:"max_users" validate:"omitempty,min=1"`
}

// Validate implements SettingConfig interface
func (c TenantConfig) Validate() error {
	return validator.ValidateRequest(c)
}

// TenantEnvironment identifies one tenant and environment pair.
type TenantEnvironment struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// TenantEnvConfig represents a generic configuration for a specific tenant and environment
type TenantEnvConfig struct {
	TenantID      string                 `json:"tenant_id"`
	EnvironmentID string                 `json:"environment_id"`
	Config        map[string]interface{} `json:"config"`
}

// TenantSubscriptionConfig represents subscription configuration for a specific tenant and environment
type TenantEnvSubscriptionConfig struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	*SubscriptionConfig
}

// PrepareProcessedEventsConfig is DEPRECATED - settings now use WorkflowConfig
// This struct is kept only for backward compatibility in ValidateSettingValue
// The RolloutSubscriptions field is removed - use rollout_to_subscriptions action instead
type PrepareProcessedEventsConfig struct {
	FeatureType FeatureType                       `json:"feature_type,omitempty"`
	Meter       PrepareProcessedEventsMeterConfig `json:"meter"`
	Price       PrepareProcessedEventsPriceConfig `json:"price"`
	PlanID      string                            `json:"plan_id,omitempty"`
}

type PrepareProcessedEventsMeterConfig struct {
	AggregationType  AggregationType `json:"aggregation_type,omitempty"`
	AggregationField string          `json:"aggregation_field,omitempty"`
	ResetUsage       ResetUsage      `json:"reset_usage,omitempty"`
}

type PrepareProcessedEventsPriceConfig struct {
	BillingCadence     BillingCadence  `json:"billing_cadence,omitempty"`
	BillingPeriod      BillingPeriod   `json:"billing_period,omitempty"`
	BillingModel       BillingModel    `json:"billing_model,omitempty"`
	Currency           string          `json:"currency,omitempty"`
	EntityType         PriceEntityType `json:"entity_type,omitempty"`
	InvoiceCadence     InvoiceCadence  `json:"invoice_cadence,omitempty"`
	PriceUnitType      PriceUnitType   `json:"price_unit_type,omitempty"`
	Type               PriceType       `json:"type,omitempty"`
	Amount             decimal.Decimal `json:"amount,omitempty"`
	BillingPeriodCount int             `json:"billing_period_count,omitempty"`
}

// Validate implements SettingConfig interface
func (c PrepareProcessedEventsConfig) Validate() error {
	// Follow existing settings pattern:
	// - Defaults are provided by GetDefaultSettings()
	// - Validate() only validates provided fields (no mutation, no required plan_id here)

	if c.FeatureType != "" {
		if err := c.FeatureType.Validate(); err != nil {
			return err
		}
	}

	// Meter validation (only when fields are provided)
	if c.Meter.AggregationType != "" {
		if !c.Meter.AggregationType.Validate() {
			return ierr.NewError("invalid aggregation type").
				WithHint("Provide a valid aggregation type for meter").
				WithReportableDetails(map[string]any{"aggregation_type": c.Meter.AggregationType}).
				Mark(ierr.ErrValidation)
		}
		if c.Meter.AggregationType.RequiresField() && strings.TrimSpace(c.Meter.AggregationField) == "" {
			return ierr.NewError("aggregation_field is required for the configured aggregation type").
				WithHint("Provide aggregation_field (e.g. \"value\")").
				WithReportableDetails(map[string]any{"aggregation_type": c.Meter.AggregationType}).
				Mark(ierr.ErrValidation)
		}
	}
	if c.Meter.ResetUsage != "" {
		if err := c.Meter.ResetUsage.Validate(); err != nil {
			return err
		}
	}

	// Price validation (only when fields are provided)
	if c.Price.BillingCadence != "" {
		if err := c.Price.BillingCadence.Validate(); err != nil {
			return err
		}
	}
	if c.Price.BillingPeriod != "" {
		if err := c.Price.BillingPeriod.Validate(); err != nil {
			return err
		}
	}
	if c.Price.BillingModel != "" {
		if err := c.Price.BillingModel.Validate(); err != nil {
			return err
		}
	}
	if strings.TrimSpace(c.Price.Currency) != "" && len(strings.TrimSpace(c.Price.Currency)) != 3 {
		return ierr.NewError("currency must be a 3-letter code").
			WithHint("Provide a valid 3-letter currency code (e.g. USD)").
			WithReportableDetails(map[string]any{"currency": c.Price.Currency}).
			Mark(ierr.ErrValidation)
	}
	if c.Price.EntityType != "" {
		if err := c.Price.EntityType.Validate(); err != nil {
			return err
		}
		// This workflow only supports PLAN-scoped prices
		if c.Price.EntityType != PRICE_ENTITY_TYPE_PLAN {
			return ierr.NewError("entity_type must be PLAN for prepare_processed_events_config").
				WithHint("Set entity_type to PLAN").
				WithReportableDetails(map[string]any{"entity_type": c.Price.EntityType}).
				Mark(ierr.ErrValidation)
		}
	}
	if c.Price.InvoiceCadence != "" {
		if err := c.Price.InvoiceCadence.Validate(); err != nil {
			return err
		}
	}
	if c.Price.PriceUnitType != "" {
		if err := c.Price.PriceUnitType.Validate(); err != nil {
			return err
		}
	}
	if c.Price.Type != "" {
		if err := c.Price.Type.Validate(); err != nil {
			return err
		}
	}
	if c.Price.Amount.IsNegative() {
		return ierr.NewError("amount cannot be negative").
			WithHint("Provide a non-negative amount").
			WithReportableDetails(map[string]any{"amount": c.Price.Amount.String()}).
			Mark(ierr.ErrValidation)
	}
	if c.Price.BillingPeriodCount < 0 {
		return ierr.NewError("billing_period_count cannot be negative").
			WithHint("Provide a billing_period_count >= 1").
			WithReportableDetails(map[string]any{"billing_period_count": c.Price.BillingPeriodCount}).
			Mark(ierr.ErrValidation)
	}
	if c.Price.BillingPeriodCount > 0 && c.Price.BillingPeriodCount < 1 {
		return ierr.NewError("billing_period_count must be greater than 0").
			WithHint("Set billing_period_count to 1 or more").
			WithReportableDetails(map[string]any{"billing_period_count": c.Price.BillingPeriodCount}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// CustomAnalyticsRuleID represents the type of calculation to perform
type CustomAnalyticsRuleID string

const (
	// CustomAnalyticsRuleRevenuePerMinute calculates revenue per minute from millisecond usage
	// Formula: total_cost / (total_usage / 60000)
	// Can be applied to any feature that tracks usage in milliseconds
	CustomAnalyticsRuleRevenuePerMinute CustomAnalyticsRuleID = "revenue-per-minute"
)

// CustomAnalyticsConfig represents configuration for custom analytics calculations
type CustomAnalyticsConfig struct {
	Rules []CustomAnalyticsRule `json:"rules" validate:"dive"`
}

// CustomAnalyticsRule represents a single custom analytics rule
type CustomAnalyticsRule struct {
	ID         string `json:"id" validate:"required"`
	TargetType string `json:"target_type" validate:"required,oneof=feature meter event_name"`
	TargetID   string `json:"target_id" validate:"required"`
}

// Validate implements SettingConfig interface
func (c CustomAnalyticsConfig) Validate() error {
	return validator.ValidateRequest(c)
}

// CustomerPortalConfig is the top-level configuration for the customer self-service portal.
// It controls branding, section layout, and per-tab behaviour.
type CustomerPortalConfig struct {
	// Version is a user-managed schema version string (e.g. "1.0")
	Version string `json:"version,omitempty"`

	// Theme holds the visual branding colours for the portal
	Theme CustomerPortalTheme `json:"theme,omitempty"`

	// Sections defines the ordered list of navigation sections shown in the portal
	Sections []CustomerPortalSection `json:"sections,omitempty" validate:"omitempty,dive"`

	AnalyticsConfig *CustomerPortalAnalyticsConfig `json:"analytics_config,omitempty"`
}

// Validate implements SettingConfig interface
func (c CustomerPortalConfig) Validate() error {
	return validator.ValidateRequest(c)
}

// CustomerPortalAnalyticsConfig holds analytics settings for the portal
type CustomerPortalAnalyticsConfig struct {
	UsageProperties *CustomerPortalUsageProperties `json:"usage_properties,omitempty"`
}

// CustomerPortalUsageProperties controls which event property keys portal users can group and filter by.
// Off unless Enabled. When AllowedKeys is set, only those keys are visible; HiddenKeys are always hidden.
type CustomerPortalUsageProperties struct {
	Enabled     bool     `json:"enabled"`
	AllowedKeys []string `json:"allowed_keys,omitempty"`
	HiddenKeys  []string `json:"hidden_keys,omitempty"`
}

// CustomerPortalTheme holds brand colour tokens used by the portal UI
type CustomerPortalTheme struct {
	PrimaryColor   string `json:"primary_color,omitempty"`
	SecondaryColor string `json:"secondary_color,omitempty"`
	TertiaryColor  string `json:"tertiary_color,omitempty"`
}

// CustomerPortalSection represents a top-level navigation section in the portal
type CustomerPortalSection struct {
	ID      string              `json:"id" validate:"required"`
	Label   string              `json:"label,omitempty"`
	Enabled bool                `json:"enabled"`
	Order   int                 `json:"order,omitempty"`
	Tabs    []CustomerPortalTab `json:"tabs,omitempty" validate:"omitempty,dive"`
}

// CustomerPortalTab represents a single tab within a portal section
type CustomerPortalTab struct {
	ID          string                     `json:"id" validate:"required"`
	Type        string                     `json:"type" validate:"required"`
	Enabled     bool                       `json:"enabled"`
	Order       int                        `json:"order,omitempty"`
	UsageGraph  *CustomerPortalUsageGraph  `json:"usage_graph,omitempty"`
	MetricCards *CustomerPortalMetricCards `json:"metric_cards,omitempty"`
}

// CustomerPortalUsageGraph holds configuration for usage_graph tab types
type CustomerPortalUsageGraph struct {
	DatePresets          []string `json:"date_presets,omitempty"`
	DefaultPreset        string   `json:"default_preset,omitempty"`
	AllowCustomDateRange bool     `json:"allow_custom_date_range"`
	FeatureFilterMode    string   `json:"feature_filter_mode,omitempty"`
}

// CustomerPortalMetricCards holds configuration for metric_cards tab types
type CustomerPortalMetricCards struct {
	ShowCostMetrics   bool `json:"show_cost_metrics"`
	ShowCustomMetrics bool `json:"show_custom_metrics"`
	ShowRevenueMetric bool `json:"show_revenue_metric"`
}

// EventIngestionFilterConfig controls which external customer IDs are allowed through
// the raw-event → events transformation pipeline. When Enabled is true, only events
// whose ExternalCustomerID appears in AllowedExternalCustomerIDs are forwarded; all
// others are stored in raw_events but silently dropped at the enqueue step.
// This is useful for large-volume pilots where only a subset of customers need live
// billing (e.g. 400 out of 60 000 VAPI orgs).
type EventIngestionFilterConfig struct {
	Enabled                    bool     `json:"enabled"`
	AllowedExternalCustomerIDs []string `json:"allowed_external_customer_ids"`
}

// Validate implements SettingConfig interface.
// It rejects the combination of Enabled=true with an empty allowlist because
// that would silently drop every event — an almost certainly unintentional
// configuration. Use Enabled=false to disable filtering entirely.
func (c EventIngestionFilterConfig) Validate() error {
	if c.Enabled && len(c.AllowedExternalCustomerIDs) == 0 {
		return ierr.NewError("event_ingestion_filter: enabled is true but allowed_external_customer_ids is empty — this would block all events; set enabled=false to disable filtering").
			Mark(ierr.ErrValidation)
	}
	return validator.ValidateRequest(c)
}

// BonusValueType controls whether a slab's bonus is a fixed credit amount or a percentage of
// the credits being purchased.
type BonusValueType string

const (
	BonusValueTypeFlat       BonusValueType = "flat"
	BonusValueTypePercentage BonusValueType = "percentage"
)

// BonusValue is the bonus a matched slab grants.
type BonusValue struct {
	Type  BonusValueType  `json:"type" validate:"required"`
	Value decimal.Decimal `json:"value" validate:"required"`
}

// BonusCreditsSlab: if credits_to_add <Operator> Threshold, grant Bonus. Slabs are evaluated in
// list order and the FIRST match wins, so they must be stored sorted DESCENDING by Threshold —
// the highest bracket a purchase clears is the one that applies.
//
// Operator reuses the existing FilterOperatorType instead of minting a new type. Only
// GREATER_THAN_EQUAL is accepted for now, enforced in BonusCreditsTopupConfig.Validate against
// the actual constant (not a duplicated string literal in a struct tag).
type BonusCreditsSlab struct {
	Threshold decimal.Decimal    `json:"threshold" validate:"required"`
	Operator  FilterOperatorType `json:"operator" validate:"required"`
	Bonus     BonusValue         `json:"bonus" validate:"required"`
	// ExpirationDuration + ExpirationDurationUnit optionally set the bonus tx expiry when this
	// slab resolves the bonus (expiry = now + duration). Both must be set together, or neither.
	// Skipped if the caller passes bonus_credits_expiry_date_utc explicitly on the top-up request.
	ExpirationDuration     *int                           `json:"expiration_duration,omitempty"`
	ExpirationDurationUnit *CreditGrantExpiryDurationUnit `json:"expiration_duration_unit,omitempty"`
}

// BonusCreditsTopupConfig defines slab-based bonus-credit rules applied to a purchased wallet top-up.
type BonusCreditsTopupConfig struct {
	Enabled bool               `json:"enabled"`
	Slabs   []BonusCreditsSlab `json:"slabs" validate:"omitempty,dive"`
}

// Validate implements SettingConfig interface.
func (c BonusCreditsTopupConfig) Validate() error {
	if c.Enabled && len(c.Slabs) == 0 {
		return ierr.NewError("bonus_credits_topup_config: enabled is true but slabs is empty").
			WithHint("Add at least one slab, or set enabled=false").
			Mark(ierr.ErrValidation)
	}
	for i, slab := range c.Slabs {
		if slab.Operator != GREATER_THAN_EQUAL {
			return ierr.NewErrorf("bonus_credits_topup_config: slab operator must be %s", GREATER_THAN_EQUAL).
				WithHint("Only the gte operator is supported for bonus credit slabs").
				WithReportableDetails(map[string]any{
					"operator": slab.Operator,
				}).
				Mark(ierr.ErrValidation)
		}
		if slab.Threshold.LessThan(decimal.Zero) {
			return ierr.NewError("bonus_credits_topup_config: slab threshold cannot be negative").
				WithHint("Threshold must be zero or positive").
				WithReportableDetails(map[string]any{
					"threshold": slab.Threshold,
				}).
				Mark(ierr.ErrValidation)
		}
		if slab.Bonus.Type != BonusValueTypeFlat && slab.Bonus.Type != BonusValueTypePercentage {
			return ierr.NewErrorf("bonus_credits_topup_config: bonus type must be %s or %s", BonusValueTypeFlat, BonusValueTypePercentage).
				WithHint("Only flat or percentage bonus types are supported").
				WithReportableDetails(map[string]any{
					"bonus_type": slab.Bonus.Type,
				}).
				Mark(ierr.ErrValidation)
		}
		if slab.Bonus.Value.LessThan(decimal.Zero) {
			return ierr.NewError("bonus_credits_topup_config: bonus value cannot be negative").
				WithHint("Bonus value must be zero or positive").
				WithReportableDetails(map[string]any{
					"bonus_value": slab.Bonus.Value,
				}).
				Mark(ierr.ErrValidation)
		}
		if (slab.ExpirationDuration == nil) != (slab.ExpirationDurationUnit == nil) {
			return ierr.NewError("bonus_credits_topup_config: expiration_duration and expiration_duration_unit must be set together").
				WithHint("Provide both fields, or neither (bonus never expires)").
				Mark(ierr.ErrValidation)
		}
		if slab.ExpirationDuration != nil {
			if *slab.ExpirationDuration <= 0 {
				return ierr.NewError("bonus_credits_topup_config: expiration_duration must be greater than 0").
					WithHint("Duration must be a positive integer").
					Mark(ierr.ErrValidation)
			}
			if err := slab.ExpirationDurationUnit.Validate(); err != nil {
				return err
			}
		}
		if i > 0 && !c.Slabs[i-1].Threshold.GreaterThan(slab.Threshold) {
			return ierr.NewError("bonus_credits_topup_config: slabs must be sorted descending by threshold").
				WithHint("Slabs must be sorted in strictly descending order by threshold, the highest bracket first").
				WithReportableDetails(map[string]any{
					"index":     i,
					"threshold": slab.Threshold,
				}).
				Mark(ierr.ErrValidation)
		}
	}
	return validator.ValidateRequest(c)
}

// PaymentMandateLimits holds per-rail auto-charge ceilings (keyed by PaymentMethodType).
// This is a safety ceiling, not the auto-charge opt-in — that lives in the checkout request.
type PaymentMandateLimits struct {
	MandateLimits map[PaymentMethodType]MandateLimit `json:"mandate_limits"`
}

type MandateLimit struct {
	MaxAmount decimal.Decimal `json:"max_amount" swaggertype:"string"`
	Currency  string          `json:"currency,omitempty"`
}

// Validate implements SettingConfig interface
func (c PaymentMandateLimits) Validate() error {
	for rail, limit := range c.MandateLimits {
		if limit.MaxAmount.IsNegative() {
			return ierr.NewErrorf("max_amount for rail %q must not be negative", rail).
				Mark(ierr.ErrValidation)
		}
		if strings.TrimSpace(limit.Currency) != "" && len(strings.TrimSpace(limit.Currency)) != 3 {
			return ierr.NewErrorf("currency for rail %q must be a 3-letter code", rail).
				WithHint("Provide a valid 3-letter currency code (e.g. INR)").
				WithReportableDetails(map[string]any{"rail": rail, "currency": limit.Currency}).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

const (
	UsageAlertConfigFieldScheduleDelaySeconds = "schedule_delay_seconds"
	UsageAlertConfigFieldStaleAfterSeconds    = "stale_after_seconds"
)

// UsageAlertConfig overrides the usage alert workflow timing per environment; 0 keeps the deployment default.
type UsageAlertConfig struct {
	ScheduleDelaySeconds int `json:"schedule_delay_seconds" validate:"omitempty,min=30,max=3600"`
	StaleAfterSeconds    int `json:"stale_after_seconds" validate:"omitempty,min=60,max=86400"`
}

// Validate implements SettingConfig.
func (c UsageAlertConfig) Validate() error {
	return validator.ValidateRequest(c)
}

// DraftInvoiceRecomputeConfig enables daily draft invoice recomputation.
type DraftInvoiceRecomputeConfig struct {
	Enabled bool `json:"enabled"`
}

// Validate implements SettingConfig.
func (c DraftInvoiceRecomputeConfig) Validate() error {
	return nil
}

// RevenueAnalyticsConfig gates the revenue_facts rollup per tenant/environment.
type RevenueAnalyticsConfig struct {
	Enabled bool `json:"enabled"`
}

// Validate implements SettingConfig.
func (c RevenueAnalyticsConfig) Validate() error {
	return nil
}

// WalletTopupConfig holds guard rails for wallet top-up operations.
type WalletTopupConfig struct {
	// FreeCreditLimitPerTransaction is the maximum currency amount allowed for a single
	// FREE_CREDIT_GRANT transaction. Zero means no limit is enforced.
	FreeCreditLimitPerTransaction decimal.Decimal `json:"free_credit_limit_per_transaction" swaggertype:"string"`

	// MinTopupAmountPerCurrency is the minimum currency amount accepted for a paid
	// top-up, keyed by upper-case currency code. Absent currency = no minimum.
	MinTopupAmountPerCurrency map[string]decimal.Decimal `json:"min_topup_amount_per_currency,omitempty" swaggertype:"object"`
}

// MinTopupAmount returns the configured minimum for a currency, or zero if unset.
func (c WalletTopupConfig) MinTopupAmount(currency string) decimal.Decimal {
	if len(c.MinTopupAmountPerCurrency) == 0 {
		return decimal.Zero
	}
	if v, ok := c.MinTopupAmountPerCurrency[strings.ToUpper(currency)]; ok {
		return v
	}

	return decimal.Zero
}

// Validate implements SettingConfig.
func (c WalletTopupConfig) Validate() error {
	for cur, amt := range c.MinTopupAmountPerCurrency {
		if amt.IsNegative() {
			return ierr.NewError("min_topup_amount_per_currency cannot be negative").
				WithHint("Provide a non-negative minimum per currency").
				WithReportableDetails(map[string]any{"currency": cur}).
				Mark(ierr.ErrValidation)
		}
	}
	if c.FreeCreditLimitPerTransaction.IsNegative() {
		return ierr.NewError("free_credit_limit_per_transaction cannot be negative").
			WithHint("Set to zero to disable the limit, or provide a positive value").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WalletBalanceConfig governs how the real-time balance reads for every wallet
// in the environment.
type WalletBalanceConfig struct {
	// ExcludeInvoicedOverdraftAmount drops unpaid invoice amounts from the
	// real-time balance; live usage still counts and the amount stays in the response.
	ExcludeInvoicedOverdraftAmount bool `json:"exclude_invoiced_overdraft_amount"`
}

// Validate implements SettingConfig.
func (c WalletBalanceConfig) Validate() error {
	return nil
}

// GetDefaultSettings returns the default settings configuration for all setting keys
// Uses typed structs and converts them to maps using ToMap utility from conversion.go
func GetDefaultSettings() (map[SettingKey]DefaultSettingValue, error) {
	// Define defaults as typed structs
	defaultInvoiceConfig := InvoiceConfig{
		InvoiceNumberPrefix:                    "INV",
		InvoiceNumberFormat:                    InvoiceNumberFormatYYYYMM,
		InvoiceNumberStartSequence:             1,
		InvoiceNumberTimezone:                  DefaultTimezone,
		InvoiceNumberSeparator:                 "-",
		InvoiceNumberSuffixLength:              5,
		DueDateDays:                            lo.ToPtr(1),
		AutoCompletePurchasedCreditTransaction: false,
		FinalizationDelaySeconds:               7200, // 2 hours
		AutoFinalize:                           true,
		IncludeZeroValueLineItems:              false,
		AutoProcess:                            true,
	}

	defaultSubscriptionConfig := SubscriptionConfig{
		GracePeriodDays:         3,
		AutoCancellationEnabled: false,
	}

	defaultInvoicePDFConfig := InvoicePDFConfig{
		TemplateName: TemplateInvoiceDefault,
		GroupBy:      []string{},
	}

	defaultTenantConfig := TenantConfig{
		Production:  0,
		Development: 2,
		MaxUsers:    10,
	}

	// Note: WorkflowConfig is now defined in service package to avoid import cycles
	// We'll use a map for the default config to avoid importing service package here
	defaultCustomerOnboardingConfig := map[string]interface{}{
		"workflow_type": "customer_onboarding",
		"actions":       []interface{}{},
	}

	defaultWalletBalanceAlertConfig := AlertSettings{
		Critical: &AlertThreshold{
			Threshold: decimal.NewFromFloat(0.0),
			Condition: AlertConditionBelow,
		},
		AlertEnabled: lo.ToPtr(false), // Disabled by default, users must explicitly enable
		// Stated explicitly: this default is the base map that stored tenant values are
		// overlaid onto, so omitting it leaves the resolved config with no threshold type.
		AlertThresholdType: AlertThresholdTypeAbsolute,
	}

	// Defaults for prepare_processed_events_config (plan_id intentionally omitted from action)
	// Use map like customer_onboarding to avoid import cycles
	defaultPrepareProcessedEventsConfig := map[string]interface{}{
		"workflow_type": "prepare_processed_events",
		"actions":       []interface{}{},
	}

	// Convert typed structs to maps using centralized utility
	invoiceConfigMap, err := utils.ToMap(defaultInvoiceConfig)
	if err != nil {
		return nil, err
	}
	subscriptionConfigMap, err := utils.ToMap(defaultSubscriptionConfig)
	if err != nil {
		return nil, err
	}
	invoicePDFConfigMap, err := utils.ToMap(defaultInvoicePDFConfig)
	if err != nil {
		return nil, err
	}
	tenantConfigMap, err := utils.ToMap(defaultTenantConfig)
	if err != nil {
		return nil, err
	}
	// Already a map, no conversion needed
	customerOnboardingConfigMap := defaultCustomerOnboardingConfig

	defaultWalletBalanceAlertConfigMap, err := utils.ToMap(defaultWalletBalanceAlertConfig)
	if err != nil {
		return nil, err
	}

	// Subscription and entitlement alert toggles: pure on/off — thresholds live
	// per-row in alert_settings (subscription) and per-grant (entitlement).
	defaultSubscriptionAlertConfig := AlertToggleConfig{AlertEnabled: lo.ToPtr(false)}
	defaultSubscriptionAlertConfigMap, err := utils.ToMap(defaultSubscriptionAlertConfig)
	if err != nil {
		return nil, err
	}
	defaultEntitlementAlertConfig := AlertToggleConfig{AlertEnabled: lo.ToPtr(false)}
	defaultEntitlementAlertConfigMap, err := utils.ToMap(defaultEntitlementAlertConfig)
	if err != nil {
		return nil, err
	}

	// Already a map, no conversion needed
	defaultPrepareProcessedEventsConfigMap := defaultPrepareProcessedEventsConfig

	defaultCustomerPortalConfig := CustomerPortalConfig{
		Version: "1.0",
		Theme:   CustomerPortalTheme{},
		Sections: []CustomerPortalSection{
			{
				ID: "usage", Label: "Usage", Enabled: true, Order: 1,
				Tabs: []CustomerPortalTab{
					{
						ID: "1", Type: "metric_cards", Order: 1, Enabled: true,
						MetricCards: &CustomerPortalMetricCards{
							ShowCostMetrics:   false,
							ShowCustomMetrics: true,
							ShowRevenueMetric: true,
						},
					},
					{
						ID: "2", Type: "usage_graph", Order: 2, Enabled: true,
						UsageGraph: &CustomerPortalUsageGraph{
							DatePresets:          []string{"today", "last_7_days", "last_30_days", "current_month", "last_month"},
							DefaultPreset:        "last_7_days",
							FeatureFilterMode:    "inc",
							AllowCustomDateRange: true,
						},
					},
					{ID: "4", Type: "current_usage", Order: 3, Enabled: true},
					{ID: "3", Type: "usage_breakdown", Order: 4, Enabled: true},
				},
			},
			{
				ID: "credits", Label: "Credits", Enabled: true, Order: 2,
				Tabs: []CustomerPortalTab{
					{ID: "6", Type: "wallet_balance", Order: 1, Enabled: true},
					{ID: "7", Type: "wallet_transactions", Order: 2, Enabled: true},
				},
			},
			{
				ID: "invoices", Label: "Invoices", Enabled: true, Order: 3,
				Tabs: []CustomerPortalTab{
					{ID: "8", Type: "invoices", Order: 1, Enabled: true},
				},
			},
			{
				ID: "overview", Label: "Overview", Enabled: true, Order: 4,
				Tabs: []CustomerPortalTab{
					{ID: "9", Type: "wallet_balance", Order: 1, Enabled: true},
					{ID: "10", Type: "subscriptions", Order: 2, Enabled: true},
					{
						ID: "11", Type: "usage_graph", Order: 3, Enabled: true,
						UsageGraph: &CustomerPortalUsageGraph{
							DatePresets:          []string{"last_7_days", "last_30_days"},
							DefaultPreset:        "last_7_days",
							FeatureFilterMode:    "all",
							AllowCustomDateRange: true,
						},
					},
				},
			},
		},
	}
	defaultCustomerPortalConfigMap, err := utils.ToMap(defaultCustomerPortalConfig)
	if err != nil {
		return nil, err
	}

	defaultEventIngestionFilterConfig := EventIngestionFilterConfig{
		Enabled:                    false,
		AllowedExternalCustomerIDs: []string{},
	}
	defaultEventIngestionFilterConfigMap, err := utils.ToMap(defaultEventIngestionFilterConfig)
	if err != nil {
		return nil, err
	}

	defaultBonusCreditsTopupConfig := BonusCreditsTopupConfig{
		Enabled: false,
		Slabs:   []BonusCreditsSlab{},
	}
	defaultBonusCreditsTopupConfigMap, err := utils.ToMap(defaultBonusCreditsTopupConfig)
	if err != nil {
		return nil, err
	}

	defaultPaymentMandateLimits := PaymentMandateLimits{
		MandateLimits: map[PaymentMethodType]MandateLimit{
			PaymentMethodTypeUPI: {MaxAmount: decimal.NewFromInt(100000), Currency: "INR"},
		},
	}
	defaultPaymentMandateLimitsMap, err := utils.ToMap(defaultPaymentMandateLimits)
	if err != nil {
		return nil, err
	}

	defaultDraftInvoiceRecomputeConfig := DraftInvoiceRecomputeConfig{
		Enabled: false,
	}
	defaultDraftInvoiceRecomputeConfigMap, err := utils.ToMap(defaultDraftInvoiceRecomputeConfig)
	if err != nil {
		return nil, err
	}

	defaultRevenueAnalyticsConfig := RevenueAnalyticsConfig{
		Enabled: false,
	}
	defaultRevenueAnalyticsConfigMap, err := utils.ToMap(defaultRevenueAnalyticsConfig)
	if err != nil {
		return nil, err
	}

	defaultUsageAlertConfigMap, err := utils.ToMap(UsageAlertConfig{})
	if err != nil {
		return nil, err
	}

	defaultWalletTopupConfig := WalletTopupConfig{
		FreeCreditLimitPerTransaction: decimal.Zero,
		MinTopupAmountPerCurrency: map[string]decimal.Decimal{
			"USD": decimal.NewFromInt(1),
		},
	}
	defaultWalletTopupConfigMap, err := utils.ToMap(defaultWalletTopupConfig)
	if err != nil {
		return nil, err
	}

	defaultWalletBalanceConfigMap, err := utils.ToMap(WalletBalanceConfig{})
	if err != nil {
		return nil, err
	}

	return map[SettingKey]DefaultSettingValue{
		SettingKeyInvoiceConfig: {
			Key:          SettingKeyInvoiceConfig,
			DefaultValue: invoiceConfigMap,
			Description:  "Default configuration for invoice generation and management",
		},
		SettingKeySubscriptionConfig: {
			Key:          SettingKeySubscriptionConfig,
			DefaultValue: subscriptionConfigMap,
			Description:  "Default configuration for subscription auto-cancellation (grace period and enabled flag)",
		},
		SettingKeyInvoicePDFConfig: {
			Key:          SettingKeyInvoicePDFConfig,
			DefaultValue: invoicePDFConfigMap,
			Description:  "Default configuration for invoice PDF generation",
		},
		SettingKeyTenantConfig: {
			Key:          SettingKeyTenantConfig,
			DefaultValue: tenantConfigMap,
			Description:  "Default configuration for tenant (environment creation limits, production and sandbox)",
		},
		SettingKeyCustomerOnboarding: {
			Key:          SettingKeyCustomerOnboarding,
			DefaultValue: customerOnboardingConfigMap,
			Description:  "Default configuration for customer onboarding workflow",
		},
		SettingKeyWalletBalanceAlertConfig: {
			Key:          SettingKeyWalletBalanceAlertConfig,
			DefaultValue: defaultWalletBalanceAlertConfigMap,
			Description:  "Default configuration for wallet balance alert configuration",
		},
		SettingKeySubscriptionAlertConfig: {
			Key:          SettingKeySubscriptionAlertConfig,
			DefaultValue: defaultSubscriptionAlertConfigMap,
			Description:  "Tenant-wide toggle for subscription spend alert evaluation (per-row thresholds live in alert_settings)",
		},
		SettingKeyEntitlementAlertConfig: {
			Key:          SettingKeyEntitlementAlertConfig,
			DefaultValue: defaultEntitlementAlertConfigMap,
			Description:  "Tenant-wide toggle for entitlement grant alert evaluation (threshold/exhaustion)",
		},
		SettingKeyPrepareProcessedEvents: {
			Key:          SettingKeyPrepareProcessedEvents,
			DefaultValue: defaultPrepareProcessedEventsConfigMap,
			Description:  "Configuration for preparing processed events (auto-create missing feature/meter/price and optional subscription rollout)",
		},
		SettingKeyCustomAnalytics: {
			Key: SettingKeyCustomAnalytics,
			DefaultValue: map[string]interface{}{
				"rules": []interface{}{},
			},
			Description: "Configuration for custom analytics calculations (e.g., revenue per minute)",
		},
		SettingKeyCustomerPortalConfig: {
			Key:          SettingKeyCustomerPortalConfig,
			DefaultValue: defaultCustomerPortalConfigMap,
			Description:  "Configuration for the customer self-service portal (branding, allowed sections, permissions)",
		},
		SettingKeyEventIngestionFilter: {
			Key:          SettingKeyEventIngestionFilter,
			DefaultValue: defaultEventIngestionFilterConfigMap,
			Description:  "Controls which external customer IDs are forwarded from raw events to the events pipeline (pilot allowlist)",
		},
		SettingKeyBonusCreditsTopupConfig: {
			Key:          SettingKeyBonusCreditsTopupConfig,
			DefaultValue: defaultBonusCreditsTopupConfigMap,
			Description:  "Slab-based bonus credit rules applied automatically to purchased wallet top-ups",
		},
		SettingKeyPaymentMandateLimits: {
			Key:          SettingKeyPaymentMandateLimits,
			DefaultValue: defaultPaymentMandateLimitsMap,
			Description:  "Per-rail auto-charge ceilings (e.g. UPI Autopay) used to cap mandate amounts; not an opt-in switch",
		},
		SettingKeySAMLConfig: {
			Key: SettingKeySAMLConfig,
			DefaultValue: map[string]interface{}{
				"enabled":         false,
				"active":          false,
				"enforce_sso":     false,
				"idp_entity_id":   "",
				"idp_sso_url":     "",
				"idp_certificate": "",
				"email_attribute": "",
				"default_role":    string(RoleAllReader),
			},
			Description: "SAML 2.0 identity provider configuration for dashboard single sign-on",
		},
		SettingKeyDraftInvoiceRecomputeConfig: {
			Key:          SettingKeyDraftInvoiceRecomputeConfig,
			DefaultValue: defaultDraftInvoiceRecomputeConfigMap,
			Description:  "Gates the daily draft-and-compute job: when enabled, every active subscription's current-period draft invoice is created if missing and recomputed once per day (never finalized)",
		},
		SettingKeyRevenueAnalyticsConfig: {
			Key:          SettingKeyRevenueAnalyticsConfig,
			DefaultValue: defaultRevenueAnalyticsConfigMap,
			Description:  "Gates the revenue_facts rollup for this tenant/environment: when enabled, the scheduled dirty-scan decomposes its active subscriptions into provisional revenue facts",
		},
		SettingKeyUsageAlertConfig: {
			Key:          SettingKeyUsageAlertConfig,
			DefaultValue: defaultUsageAlertConfigMap,
			Description:  "Flexprice-managed tuning of the usage alert workflow (debounce delay, staleness bound); zero uses the deployment default",
		},
		SettingKeyWalletTopupConfig: {
			Key:          SettingKeyWalletTopupConfig,
			DefaultValue: defaultWalletTopupConfigMap,
			Description:  "Guard rails for wallet top-up operations (e.g. free credit limit per transaction)",
		},
		SettingKeyWalletBalanceConfig: {
			Key:          SettingKeyWalletBalanceConfig,
			DefaultValue: defaultWalletBalanceConfigMap,
			Description:  "How the real-time balance computes for every wallet in the environment; today only whether unpaid invoice amounts count against it",
		},
		SettingKeyCustomCurrencyConfig: {
			Key: SettingKeyCustomCurrencyConfig,
			DefaultValue: map[string]interface{}{
				"custom_currencies":     map[string]interface{}{},
				"default_fiat_currency": "",
			},
			Description: "Tenant-defined custom currencies and their fiat conversion factors. Empty means no enforcement",
		},
		SettingKeyTaxConfig: {
			Key: SettingKeyTaxConfig,
			// Empty, so the zero value decides: no external engine, and tax is calculated
			// natively exactly as it is for a tenant that has never held this setting.
			DefaultValue: map[string]interface{}{},
			Description:  "Which external tax engine calculates tax, if any. Absent or disabled means the native engine",
		},
		SettingKeyRevenueRecognitionConfig: {
			Key:          SettingKeyRevenueRecognitionConfig,
			DefaultValue: map[string]interface{}{"enabled": false},
			Description:  "Enable revenue recognition",
		},
		SettingKeyBillingEntityConfig: {
			Key:          SettingKeyBillingEntityConfig,
			DefaultValue: map[string]interface{}{"mode": string(BillingEntityModeOff)},
			Description:  "Billing entities mode of the environment; set only by enabling billing entities",
		},
		SettingKeyEmailNotificationConfig: {
			Key: SettingKeyEmailNotificationConfig,
			DefaultValue: map[string]interface{}{
				"enabled":            false,
				"attach_invoice_pdf": true,
				"auto_send":          map[string]interface{}{"enabled": false, "entities": []string{string(SystemEntityTypeInvoice)}},
			},
			Description: "How Flexprice emails customers in this environment",
		},
		SettingKeyCollectionsConfig: {
			Key:          SettingKeyCollectionsConfig,
			DefaultValue: map[string]interface{}{"enabled": false},
			Description:  "Enable Collections (the board and payment reminders); needs emails to be enabled",
		},
		SettingKeyUIFeatureFlags: {
			Key:          SettingKeyUIFeatureFlags,
			DefaultValue: map[string]interface{}{"flags": []interface{}{}},
			Description:  "Feature flag overrides of this environment; a flag without one uses the deployment default",
		},
	}, nil
}

// IsValidSettingKey checks if a setting key is valid
func IsValidSettingKey(key string) bool {
	defaults, err := GetDefaultSettings()
	if err != nil {
		return false
	}
	_, exists := defaults[SettingKey(key)]
	return exists
}

// ValidateSettingValue validates a setting value based on its key
// Uses centralized conversion (inline to avoid import cycle)
func ValidateSettingValue(key SettingKey, value map[string]interface{}) error {
	if err := key.Validate(); err != nil {
		return err
	}

	if value == nil {
		return ierr.NewErrorf("value cannot be nil").
			WithHint("Please provide a valid setting value").
			Mark(ierr.ErrValidation)
	}

	// Use ToStruct from conversion.go (same package, no import cycle)
	switch key {
	case SettingKeyInvoiceConfig:
		config, err := utils.ToStruct[InvoiceConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeySubscriptionConfig:
		config, err := utils.ToStruct[SubscriptionConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyInvoicePDFConfig:
		config, err := utils.ToStruct[InvoicePDFConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyTenantConfig:
		config, err := utils.ToStruct[TenantConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyCustomerOnboarding:
		// WorkflowConfig validation is handled in the service layer
		// Here we just do basic structure validation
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

	case SettingKeyWalletBalanceAlertConfig:
		config, err := utils.ToStruct[AlertSettings](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeySubscriptionAlertConfig, SettingKeyEntitlementAlertConfig:
		config, err := utils.ToStruct[AlertToggleConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyPrepareProcessedEvents:
		config, err := utils.ToStruct[PrepareProcessedEventsConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyCustomAnalytics:
		config, err := utils.ToStruct[CustomAnalyticsConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyCustomerPortalConfig:
		config, err := utils.ToStruct[CustomerPortalConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyEventIngestionFilter:
		config, err := utils.ToStruct[EventIngestionFilterConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyBonusCreditsTopupConfig:
		config, err := utils.ToStruct[BonusCreditsTopupConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyPaymentMandateLimits:
		config, err := utils.ToStruct[PaymentMandateLimits](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyDraftInvoiceRecomputeConfig:
		config, err := utils.ToStruct[DraftInvoiceRecomputeConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyRevenueAnalyticsConfig:
		config, err := utils.ToStruct[RevenueAnalyticsConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyUsageAlertConfig:
		config, err := utils.ToStruct[UsageAlertConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeySAMLConfig:
		// Validated against the raw value rather than the decoded struct: the
		// rules that matter (certificate parses, identity provider is https,
		// role is one a user may actually hold) live in the SAML package.
		return validateSAMLConfig(value)

	case SettingKeyWalletTopupConfig:
		config, err := utils.ToStruct[WalletTopupConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyWalletBalanceConfig:
		config, err := utils.ToStruct[WalletBalanceConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyCustomCurrencyConfig:
		// Lenient here: a partial update fragment may omit required fields the merged result already has.
		return nil

	case SettingKeyTaxConfig:
		config, err := utils.ToStruct[TaxConfig](value)
		if err != nil {
			return err
		}
		return config.Validate()

	case SettingKeyRevenueRecognitionConfig:
		cfg, err := utils.ToStruct[RevenueRecognitionConfig](value)
		if err != nil {
			return err
		}
		return cfg.Validate()

	case SettingKeyBillingEntityConfig:
		cfg, err := utils.ToStruct[BillingEntityConfig](value)
		if err != nil {
			return err
		}
		return cfg.Validate()

	case SettingKeyEmailNotificationConfig:
		// Lenient here: a partial update fragment may omit fields the merged result already has.
		return nil

	case SettingKeyCollectionsConfig:
		cfg, err := utils.ToStruct[CollectionsConfig](value)
		if err != nil {
			return err
		}
		return cfg.Validate()

	case SettingKeyUIFeatureFlags:
		cfg, err := utils.ToStruct[FeatureFlagOverrides](value)
		if err != nil {
			return err
		}
		return cfg.Validate()

	default:
		return ierr.NewErrorf("unknown setting key: %s", key).
			WithHintf("Unknown setting key: %s", key).
			Mark(ierr.ErrValidation)
	}
}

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

// SAMLConfig is a tenant's SAML identity provider configuration.
//
// Stored as a tenant-level setting rather than its own table: an identity
// provider is per-organisation, and tenant-level settings are readable without
// an environment in context, which the pre-login SSO endpoints require.
//
// Only the identity provider's public signing certificate is held here, so
// plain JSONB storage is appropriate.
type SAMLConfig struct {
	// Enabled is the tenant's own switch, set through the settings API.
	Enabled bool `json:"enabled"`

	// Active is Flexprice's approval that this tenant may serve SSO. It is not
	// settable through the API (see apiImmutableSettingFields) and is flipped
	// directly in the database once the tenant's claim to its identity provider
	// has been checked. Both flags must be on before a login is served.
	Active bool `json:"active"`

	// EnforceSSO refuses password login for this tenant's users, super admins
	// excepted so an identity provider outage is recoverable.
	EnforceSSO bool `json:"enforce_sso"`

	// IDPEntityID identifies the identity provider; it must match the Issuer of
	// every assertion we accept.
	IDPEntityID string `json:"idp_entity_id"`
	// IDPSSOUrl is where a user is redirected to authenticate.
	IDPSSOUrl string `json:"idp_sso_url"`
	// IDPCertificate is the PEM-encoded X.509 certificate whose key signs
	// assertions. Assertions signed by anything else are rejected.
	IDPCertificate string `json:"idp_certificate"`

	// EmailAttribute names the assertion attribute carrying the user's email.
	// Empty means use the NameID.
	EmailAttribute string `json:"email_attribute"`

	// DefaultRole is granted to just-in-time provisioned users.
	DefaultRole string `json:"default_role"`
}

// samlConfigValidator holds the SAML package's validation function.
//
// The real checks — certificate parsing, the https rule, the assignable-role
// rule — need the SAML implementation, which this package cannot import: the
// SAML package already imports types, so a direct call would be a cycle.
// Registration runs the other way instead, exactly as the auth provider does.
var samlConfigValidator func(value map[string]interface{}) error

// RegisterSAMLConfigValidator installs the SAML package's validator. Called from
// that package's init, so importing it anywhere in the binary is enough.
func RegisterSAMLConfigValidator(fn func(value map[string]interface{}) error) {
	samlConfigValidator = fn
}

// validateSAMLConfig runs the registered validator against a raw settings value.
//
// A missing validator means the SAML package is not linked into this binary, so
// the key cannot be configured here. Refusing is the safe direction: accepting
// the write would store a configuration nothing had checked, which is precisely
// how an unvalidated certificate or an http identity provider would get in.
func validateSAMLConfig(value map[string]interface{}) error {
	if samlConfigValidator == nil {
		return ierr.NewError("saml is not available in this build").
			WithHint("SAML single sign-on is not available on this deployment").
			Mark(ierr.ErrNotFound)
	}
	return samlConfigValidator(value)
}

// Validate implements SettingConfig.
//
// It is deliberately empty: this type is the decoded shape, and the substantive
// checks run through validateSAMLConfig against the raw value, which is what the
// settings path calls. Putting rules here as well would mean two places to keep
// in step.
func (c SAMLConfig) Validate() error { return nil }

// RevenueRecognitionConfig gates every revenue recognition write per environment.
type RevenueRecognitionConfig struct {
	Enabled            bool               `json:"enabled"`
	AmortizationMethod AmortizationMethod `json:"amortization_method,omitempty"`
}

func (c RevenueRecognitionConfig) EffectiveAmortizationMethod() AmortizationMethod {
	if c.AmortizationMethod == "" {
		return AmortizationPeriodEvenProrated
	}
	return c.AmortizationMethod
}

func (c RevenueRecognitionConfig) Validate() error {
	if c.AmortizationMethod == "" {
		return nil
	}
	return validateEnum("amortization_method", c.AmortizationMethod, []AmortizationMethod{
		AmortizationDaily,
		AmortizationPeriodEven,
		AmortizationPeriodEvenProrated,
	})
}

// CollectionsConfig turns Collections on for an environment. Turning it on needs emails to be enabled there,
// which the settings service checks because it needs the email setting.
type CollectionsConfig struct {
	Enabled bool `json:"enabled"`
}

func (c CollectionsConfig) Validate() error {
	return nil
}

// FeatureFlag names an optional product area an environment can turn on.
type FeatureFlag string

const (
	// FeatureFlagDunning shows the dunning area.
	FeatureFlagDunning FeatureFlag = "dunning"
	// FeatureFlagTransactions shows the transactions area.
	FeatureFlagTransactions FeatureFlag = "transactions"
)

// AllFeatureFlags lists every feature flag, in the order they are returned.
func AllFeatureFlags() []FeatureFlag {
	return []FeatureFlag{
		FeatureFlagDunning,
		FeatureFlagTransactions,
	}
}

// FeatureFlagSource says whether a flag's state comes from the deployment default or the environment's override.
type FeatureFlagSource string

const (
	FeatureFlagSourceDefault  FeatureFlagSource = "default"
	FeatureFlagSourceOverride FeatureFlagSource = "override"
)

// FeatureFlagOverride is an environment's stored override of one flag; a nil IsEnabled inherits the default.
type FeatureFlagOverride struct {
	Key       FeatureFlag `json:"key"`
	IsEnabled *bool       `json:"is_enabled,omitempty"`
	Value     string      `json:"value,omitempty"`
}

// FeatureFlagOverrides is the stored ui_feature_flags value: only the flags an environment overrides.
type FeatureFlagOverrides struct {
	Flags []FeatureFlagOverride `json:"flags"`
}

func (o FeatureFlagOverrides) Validate() error {
	keys := make([]FeatureFlag, 0, len(o.Flags))
	for _, flag := range o.Flags {
		keys = append(keys, flag.Key)
	}
	return ValidateFeatureFlagKeys(keys)
}

// IsEnabled reports whether the flag is on: its override when one is stored, otherwise the default.
func (o FeatureFlagOverrides) IsEnabled(key FeatureFlag, defaults map[FeatureFlag]bool) bool {
	for _, flag := range o.Flags {
		if flag.Key == key && flag.IsEnabled != nil {
			return *flag.IsEnabled
		}
	}
	return defaults[key]
}

// Resolve returns every known flag's effective state in order; retired flags are dropped.
func (o FeatureFlagOverrides) Resolve(defaults map[FeatureFlag]bool) FeatureFlagStates {
	stored := o.byKey()

	states := make([]FeatureFlagState, 0, len(AllFeatureFlags()))
	for _, key := range AllFeatureFlags() {
		state := FeatureFlagState{
			Key:       key,
			IsEnabled: defaults[key],
			Source:    FeatureFlagSourceDefault,
		}

		override := stored[key]
		state.Value = override.Value
		if override.IsEnabled != nil {
			state.IsEnabled = *override.IsEnabled
			state.Source = FeatureFlagSourceOverride
		}

		states = append(states, state)
	}
	return FeatureFlagStates{Flags: states}
}

// Apply returns the overrides with the patch applied. Flags the patch leaves out keep their override,
// and inherit removes a flag's override.
func (o FeatureFlagOverrides) Apply(patch FeatureFlagsPatch) FeatureFlagOverrides {
	stored := o.byKey()

	for _, change := range patch.Flags {
		if change.Inherit {
			delete(stored, change.Key)
			continue
		}

		override := stored[change.Key]
		override.Key = change.Key
		if change.IsEnabled != nil {
			override.IsEnabled = change.IsEnabled
		}
		if change.Value != nil {
			override.Value = *change.Value
		}
		stored[change.Key] = override
	}

	applied := make([]FeatureFlagOverride, 0, len(stored))
	for _, key := range AllFeatureFlags() {
		override, ok := stored[key]
		if !ok || override.isEmpty() {
			continue
		}
		applied = append(applied, override)
	}
	return FeatureFlagOverrides{Flags: applied}
}

// byKey indexes the stored overrides of known flags.
func (o FeatureFlagOverrides) byKey() map[FeatureFlag]FeatureFlagOverride {
	stored := make(map[FeatureFlag]FeatureFlagOverride, len(o.Flags))
	for _, flag := range o.Flags {
		if lo.Contains(AllFeatureFlags(), flag.Key) {
			stored[flag.Key] = flag
		}
	}
	return stored
}

func (o FeatureFlagOverride) isEmpty() bool {
	return o.IsEnabled == nil && o.Value == ""
}

// FeatureFlagState is one flag's effective state in an environment.
type FeatureFlagState struct {
	Key       FeatureFlag       `json:"key"`
	IsEnabled bool              `json:"is_enabled"`
	Value     string            `json:"value"`
	Source    FeatureFlagSource `json:"source"`
}

// FeatureFlagStates is every known flag's effective state, as the settings API returns it.
type FeatureFlagStates struct {
	Flags []FeatureFlagState `json:"flags"`
}

// FeatureFlagPatch changes one flag. A nil field keeps the stored value; Inherit removes the override.
type FeatureFlagPatch struct {
	Key       FeatureFlag `json:"key"`
	IsEnabled *bool       `json:"is_enabled,omitempty"`
	Value     *string     `json:"value,omitempty"`
	Inherit   bool        `json:"inherit,omitempty"`
}

// FeatureFlagsPatch is a feature flags update carrying only the flags and fields it changes.
type FeatureFlagsPatch struct {
	Flags []FeatureFlagPatch `json:"flags"`
}

func (p FeatureFlagsPatch) Validate() error {
	if len(p.Flags) == 0 {
		return ierr.NewError("no feature flags to update").
			WithHint("Send flags as a list of {key, is_enabled, value} or {key, inherit: true}").
			Mark(ierr.ErrValidation)
	}

	keys := make([]FeatureFlag, 0, len(p.Flags))
	for _, change := range p.Flags {
		if change.Inherit && (change.IsEnabled != nil || change.Value != nil) {
			return ierr.NewErrorf("feature flag %q sets inherit with other fields", change.Key).
				WithHint("Send inherit on its own to remove a flag's override").
				Mark(ierr.ErrValidation)
		}
		keys = append(keys, change.Key)
	}
	return ValidateFeatureFlagKeys(keys)
}

// ValidateFeatureFlagKeys checks that every key names a known flag, at most once.
func ValidateFeatureFlagKeys(keys []FeatureFlag) error {
	allowed := AllFeatureFlags()
	seen := make(map[FeatureFlag]bool, len(allowed))
	for _, key := range keys {
		if !lo.Contains(allowed, key) {
			return ierr.NewErrorf("unknown feature flag %q", key).
				WithHintf("Feature flag must be one of %v", allowed).
				Mark(ierr.ErrValidation)
		}
		if seen[key] {
			return ierr.NewErrorf("feature flag %q is listed more than once", key).
				WithHint("List each feature flag at most once").
				Mark(ierr.ErrValidation)
		}
		seen[key] = true
	}
	return nil
}

// BillingEntityConfig holds the environment's billing entities mode.
type BillingEntityConfig struct {
	Mode BillingEntityMode `json:"mode"`
}

func (c BillingEntityConfig) Validate() error {
	return c.Mode.Normalize().Validate()
}

// EmailNotificationConfig is how Flexprice emails customers in an environment.
type EmailNotificationConfig struct {
	// Enabled lets this environment email customers; every send needs it.
	Enabled bool `json:"enabled"`
	// AttachInvoicePDF attaches the invoice PDF to invoice emails.
	AttachInvoicePDF bool `json:"attach_invoice_pdf"`
	// AutoSend emails the customer when a document of a listed type is finalized.
	AutoSend EmailAutoSendConfig `json:"auto_send"`
}

type EmailAutoSendConfig struct {
	Enabled  bool               `json:"enabled"`
	Entities []SystemEntityType `json:"entities"`
}

func (c EmailNotificationConfig) Validate() error {
	if !c.AutoSend.Enabled {
		return nil
	}
	if !c.Enabled {
		return ierr.NewError("auto-send needs emails to be enabled").
			WithHint("Turn on emails before auto-send, and turn off auto-send before emails").
			Mark(ierr.ErrValidation)
	}
	if len(c.AutoSend.Entities) == 0 {
		return ierr.NewError("auto-send has no document types").
			WithHint("Choose at least one document type to email automatically").
			Mark(ierr.ErrValidation)
	}
	for _, e := range c.AutoSend.Entities {
		if e == "" {
			return ierr.NewError("empty auto-send document type").
				WithHint("Document types to email automatically cannot be empty").
				Mark(ierr.ErrValidation)
		}
		if err := validateEnum("auto_send.entities", e, []SystemEntityType{SystemEntityTypeInvoice}); err != nil {
			return err
		}
	}
	return nil
}

// AutoSends reports whether finalizing a document of this type emails the customer.
func (c EmailNotificationConfig) AutoSends(entity SystemEntityType) bool {
	return c.Enabled && c.AutoSend.Enabled && lo.Contains(c.AutoSend.Entities, entity)
}
