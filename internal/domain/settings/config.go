package settings

import (
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// SubscriptionConfig represents the configuration for subscription auto-cancellation
type SubscriptionConfig struct {
	GracePeriodDays         int  `json:"grace_period_days" validate:"required,min=1"`
	AutoCancellationEnabled bool `json:"auto_cancellation_enabled"`
	// PauseGracePeriodDays cancels a paused subscription not resumed within these days, capped at the period end. Unset cancels at the period end.
	PauseGracePeriodDays *int `json:"pause_grace_period_days,omitempty" validate:"omitempty,min=1"`
	// RenewalInvoiceLeadDays bills the cycle invoice this many days before the period ends, for standalone and parent
	// subscriptions with no usage charges, including grouped children's. Zero bills at period end.
	RenewalInvoiceLeadDays int `json:"renewal_invoice_lead_days" validate:"min=0"`
}

// Validate implements SettingConfig interface
func (c SubscriptionConfig) Validate() error {
	return validator.ValidateRequest(c)
}

// InvoicePDFConfig represents configuration for invoice PDF generation
type InvoicePDFConfig struct {
	TemplateName types.TemplateName `json:"template_name" validate:"required"`
	GroupBy      []string           `json:"group_by" validate:"omitempty,dive,required"`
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
// This struct is kept only for backward compatibility in ValidateValue
// The RolloutSubscriptions field is removed - use rollout_to_subscriptions action instead
type PrepareProcessedEventsConfig struct {
	FeatureType types.FeatureType                 `json:"feature_type,omitempty"`
	Meter       PrepareProcessedEventsMeterConfig `json:"meter"`
	Price       PrepareProcessedEventsPriceConfig `json:"price"`
	PlanID      string                            `json:"plan_id,omitempty"`
}

type PrepareProcessedEventsMeterConfig struct {
	AggregationType  types.AggregationType `json:"aggregation_type,omitempty"`
	AggregationField string                `json:"aggregation_field,omitempty"`
	ResetUsage       types.ResetUsage      `json:"reset_usage,omitempty"`
}

type PrepareProcessedEventsPriceConfig struct {
	BillingCadence     types.BillingCadence  `json:"billing_cadence,omitempty"`
	BillingPeriod      types.BillingPeriod   `json:"billing_period,omitempty"`
	BillingModel       types.BillingModel    `json:"billing_model,omitempty"`
	Currency           string                `json:"currency,omitempty"`
	EntityType         types.PriceEntityType `json:"entity_type,omitempty"`
	InvoiceCadence     types.InvoiceCadence  `json:"invoice_cadence,omitempty"`
	PriceUnitType      types.PriceUnitType   `json:"price_unit_type,omitempty"`
	Type               types.PriceType       `json:"type,omitempty"`
	Amount             decimal.Decimal       `json:"amount,omitempty"`
	BillingPeriodCount int                   `json:"billing_period_count,omitempty"`
}

// Validate implements SettingConfig interface. Defaults come from GetDefaults(), so only provided fields are checked.
func (c PrepareProcessedEventsConfig) Validate() error {
	if c.FeatureType != "" {
		if err := c.FeatureType.Validate(); err != nil {
			return err
		}
	}

	if err := c.Meter.validate(); err != nil {
		return err
	}

	return c.Price.validate()
}

func (c PrepareProcessedEventsMeterConfig) validate() error {
	if c.AggregationType != "" {
		if !c.AggregationType.Validate() {
			return ierr.NewError("invalid aggregation type").
				WithHint("Provide a valid aggregation type for meter").
				WithReportableDetails(map[string]any{"aggregation_type": c.AggregationType}).
				Mark(ierr.ErrValidation)
		}
		if c.AggregationType.RequiresField() && strings.TrimSpace(c.AggregationField) == "" {
			return ierr.NewError("aggregation_field is required for the configured aggregation type").
				WithHint("Provide aggregation_field (e.g. \"value\")").
				WithReportableDetails(map[string]any{"aggregation_type": c.AggregationType}).
				Mark(ierr.ErrValidation)
		}
	}

	if c.ResetUsage != "" {
		return c.ResetUsage.Validate()
	}
	return nil
}

func (c PrepareProcessedEventsPriceConfig) validate() error {
	if err := c.validateEnums(); err != nil {
		return err
	}

	if strings.TrimSpace(c.Currency) != "" && len(strings.TrimSpace(c.Currency)) != 3 {
		return ierr.NewError("currency must be a 3-letter code").
			WithHint("Provide a valid 3-letter currency code (e.g. USD)").
			WithReportableDetails(map[string]any{"currency": c.Currency}).
			Mark(ierr.ErrValidation)
	}
	if c.EntityType != "" && c.EntityType != types.PRICE_ENTITY_TYPE_PLAN {
		return ierr.NewError("entity_type must be PLAN for prepare_processed_events_config").
			WithHint("Set entity_type to PLAN").
			WithReportableDetails(map[string]any{"entity_type": c.EntityType}).
			Mark(ierr.ErrValidation)
	}
	if c.Amount.IsNegative() {
		return ierr.NewError("amount cannot be negative").
			WithHint("Provide a non-negative amount").
			WithReportableDetails(map[string]any{"amount": c.Amount.String()}).
			Mark(ierr.ErrValidation)
	}
	if c.BillingPeriodCount < 0 {
		return ierr.NewError("billing_period_count cannot be negative").
			WithHint("Provide a billing_period_count >= 1").
			WithReportableDetails(map[string]any{"billing_period_count": c.BillingPeriodCount}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

func (c PrepareProcessedEventsPriceConfig) validateEnums() error {
	var validators []func() error
	if c.BillingCadence != "" {
		validators = append(validators, c.BillingCadence.Validate)
	}
	if c.BillingPeriod != "" {
		validators = append(validators, c.BillingPeriod.Validate)
	}
	if c.BillingModel != "" {
		validators = append(validators, c.BillingModel.Validate)
	}
	if c.EntityType != "" {
		validators = append(validators, c.EntityType.Validate)
	}
	if c.InvoiceCadence != "" {
		validators = append(validators, c.InvoiceCadence.Validate)
	}
	if c.PriceUnitType != "" {
		validators = append(validators, c.PriceUnitType.Validate)
	}
	if c.Type != "" {
		validators = append(validators, c.Type.Validate)
	}

	for _, validate := range validators {
		if err := validate(); err != nil {
			return err
		}
	}
	return nil
}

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

// EventIngestionFilterConfig controls which external customer IDs pass from raw events
// to the events pipeline. When Enabled is true, only events whose ExternalCustomerID is
// in AllowedExternalCustomerIDs are forwarded; the rest stay in raw_events and are
// dropped at the enqueue step.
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

// BonusValue is the bonus a matched slab grants.
type BonusValue struct {
	Type  types.BonusValueType `json:"type" validate:"required"`
	Value decimal.Decimal      `json:"value" validate:"required"`
}

// BonusCreditsSlab grants Bonus when credits_to_add <Operator> Threshold. Slabs are evaluated
// in list order and the first match wins, so they are stored sorted descending by Threshold.
// Only GREATER_THAN_EQUAL is accepted, enforced in BonusCreditsTopupConfig.Validate.
type BonusCreditsSlab struct {
	Threshold decimal.Decimal          `json:"threshold" validate:"required"`
	Operator  types.FilterOperatorType `json:"operator" validate:"required"`
	Bonus     BonusValue               `json:"bonus" validate:"required"`
	// ExpirationDuration + ExpirationDurationUnit optionally set the bonus tx expiry when this
	// slab resolves the bonus (expiry = now + duration). Both must be set together, or neither.
	// Skipped if the caller passes bonus_credits_expiry_date_utc explicitly on the top-up request.
	ExpirationDuration     *int                                 `json:"expiration_duration,omitempty"`
	ExpirationDurationUnit *types.CreditGrantExpiryDurationUnit `json:"expiration_duration_unit,omitempty"`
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
		if slab.Operator != types.GREATER_THAN_EQUAL {
			return ierr.NewErrorf("bonus_credits_topup_config: slab operator must be %s", types.GREATER_THAN_EQUAL).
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
		if slab.Bonus.Type != types.BonusValueTypeFlat && slab.Bonus.Type != types.BonusValueTypePercentage {
			return ierr.NewErrorf("bonus_credits_topup_config: bonus type must be %s or %s", types.BonusValueTypeFlat, types.BonusValueTypePercentage).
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
	MandateLimits map[types.PaymentMethodType]MandateLimit `json:"mandate_limits"`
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

// SAMLConfig is a tenant's SAML identity provider configuration. It is a tenant-level
// setting because the pre-login SSO endpoints have no environment in context. Only the
// identity provider's public signing certificate is held here.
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

// Validate is deliberately empty: the checks run through validateSAMLConfig against
// the raw value, which is what the settings path calls.
func (c SAMLConfig) Validate() error { return nil }

// RevenueRecognitionConfig gates every revenue recognition write per environment.
// Enabled is a pointer so a setting that holds only the method still follows feature_configs.revrec.enabled.
type RevenueRecognitionConfig struct {
	Enabled            *bool                    `json:"enabled,omitempty"`
	AmortizationMethod types.AmortizationMethod `json:"amortization_method,omitempty"`
}

func (c RevenueRecognitionConfig) EffectiveAmortizationMethod() types.AmortizationMethod {
	if c.AmortizationMethod == "" {
		return types.AmortizationPeriodEvenProrated
	}
	return c.AmortizationMethod
}

func (c RevenueRecognitionConfig) Validate() error {
	return c.AmortizationMethod.Validate()
}

// CollectionsConfig turns Collections on for an environment. Turning it on needs emails to be enabled there,
// which the settings service checks because it needs the email setting.
type CollectionsConfig struct {
	Enabled bool `json:"enabled"`
}

func (c CollectionsConfig) Validate() error {
	return nil
}

type TransactionsConfig struct {
	Enabled bool `json:"enabled"`
}

func (c TransactionsConfig) Validate() error {
	return nil
}

// ARRConfig holds per-environment ARR waterfall settings.
// Enabled is a pointer so a version-only update leaves global feature_configs.arr.enabled inheritance intact.
// CalcVersion overrides the global arr.calc_version when set, allowing a targeted backfill for one tenant x env.
type ARRConfig struct {
	Enabled     *bool `json:"enabled,omitempty"`
	CalcVersion *int  `json:"calc_version,omitempty"`
}

func (c ARRConfig) Validate() error {
	if c.CalcVersion != nil && *c.CalcVersion < 1 {
		return ierr.NewError("calc_version must be at least 1").
			WithHint("calc_version must be a positive integer").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BillingEntityConfig holds the environment's billing entities mode.
type BillingEntityConfig struct {
	Mode types.BillingEntityMode `json:"mode"`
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
	Enabled  bool                     `json:"enabled"`
	Entities []types.SystemEntityType `json:"entities"`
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
		if err := e.ValidateEmailAutoSend(); err != nil {
			return err
		}
	}
	return nil
}

// AutoSends reports whether finalizing a document of this type emails the customer.
func (c EmailNotificationConfig) AutoSends(entity types.SystemEntityType) bool {
	return c.Enabled && c.AutoSend.Enabled && lo.Contains(c.AutoSend.Entities, entity)
}
