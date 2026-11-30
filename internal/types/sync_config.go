package types

import (
	"fmt"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// SyncConfig defines which entities should be synced between FlexPrice and external providers
type SyncConfig struct {
	// Integration sync (Stripe, Razorpay, QuickBooks, etc.)
	Plan         *EntitySyncConfig `json:"plan,omitempty"`
	Subscription *EntitySyncConfig `json:"subscription,omitempty"`
	Invoice      *EntitySyncConfig `json:"invoice,omitempty"`
	CreditNote   *EntitySyncConfig `json:"credit_note,omitempty"` // Credit note sync (Zoho Books only), outbound only
	Customer     *EntitySyncConfig `json:"customer,omitempty"`
	Payment      *EntitySyncConfig `json:"payment,omitempty"` // Payment sync (QuickBooks bidirectional)
	Price        *EntitySyncConfig `json:"price,omitempty"`   // Price sync (Stripe only) — outbound only, see Validate()
	// CRM sync (HubSpot, Salesforce, etc.)
	Deal  *EntitySyncConfig `json:"deal,omitempty"`
	Quote *EntitySyncConfig `json:"quote,omitempty"`
	// Tag stays "s3" for back-compat.
	Storage *StorageExportConfig `json:"s3,omitempty"`
	// AWSMarketplace connection metadata
	AWSMarketplace *AWSMarketplaceSyncConfig `json:"aws_marketplace,omitempty"`
	// InvoiceSyncSettings controls line-item transformation during outbound invoice sync
	InvoiceSyncSettings *InvoiceSyncSettings `json:"invoice_sync_settings,omitempty"`
}

// AWSMarketplaceSyncConfig holds AWS Marketplace connection config that isn't a secret. Region
// selects the AWS Marketplace Metering Service regional endpoint BatchMeterUsage targets at report
// time (internal/temporal/activities/marketplace/report_activities.go) — it must match the region
// AWS enabled SaaS metering for this product in (almost always us-east-1, the default AWS assigns
// unless the seller specifically requested another region), so it's tenant-specific and can't be
// hardcoded. Lives here, not in EncryptedSecretData, for the same reason S3's bucket/region does:
// it's destination/endpoint config for an outbound call, not authentication material.
type AWSMarketplaceSyncConfig struct {
	Region string `json:"region"`
}

// Validate validates the AWS Marketplace sync config
func (a *AWSMarketplaceSyncConfig) Validate() error {
	if a == nil {
		return nil
	}
	if a.Region == "" {
		return ierr.NewError("region is required").
			WithHint("AWS Marketplace region is required").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// EntitySyncConfig defines sync direction for an entity
type EntitySyncConfig struct {
	Inbound         bool             `json:"inbound"`  // Inbound from external provider to FlexPrice
	Outbound        bool             `json:"outbound"` // Outbound from FlexPrice to external provider
	OutboundOptions *OutboundOptions `json:"outbound_options,omitempty"`
}

// OutboundOptions tunes outbound sync; nil keeps the defaults.
type OutboundOptions struct {
	// SyncAutomatically pushes on each change; only an explicit false leaves manual pushes.
	SyncAutomatically *bool `json:"sync_automatically,omitempty"`
}

// IsSyncAutomatic reports whether outbound sync runs on its own; true unless set to false.
func (o *OutboundOptions) IsSyncAutomatic() bool {
	return o == nil || lo.FromPtrOr(o.SyncAutomatically, true)
}

// InvoiceSyncSettings controls how invoices are transformed during outbound sync.
type InvoiceSyncSettings struct {
	// NormalizeFixedTo re-expresses fixed-charge line items in a smaller billing period.
	// For example, a quarterly fixed charge of $300 with NormalizeFixedTo=MONTHLY becomes
	// qty=3, rate=$100. Empty string means no normalization (keep original).
	NormalizeFixedTo BillingPeriod `json:"normalize_fixed_to,omitempty"`

	// Embedded rather than nested so the provider-specific settings stay inline in the
	// same JSON object they have always been stored in.
	ZohoInvoiceSyncSettings
	StripeInvoiceSyncSettings
}

// StripeInvoiceSyncSettings overrides how synced invoices are collected and sent in Stripe.
type StripeInvoiceSyncSettings struct {
	// Nil lets the sync decide from the collection method and saved payment method.
	AutoAdvance *bool `json:"auto_advance,omitempty"`

	// Nil sends Stripe's invoice email for send_invoice invoices.
	SendInvoiceEmail *bool `json:"send_invoice_email,omitempty"`
}

// ZohoInvoiceSyncSettings holds the outbound invoice settings that map onto Zoho Books API
// concepts rather than to anything generic.
type ZohoInvoiceSyncSettings struct {
	// Zoho custom fields that receive the invoice's service start and end dates.
	ServicePeriodCustomFields *ServicePeriodCustomFields `json:"service_period_custom_fields,omitempty"`

	// Copies metadata values onto Zoho invoice custom fields verbatim.
	MetadataCustomFields []MetadataCustomField `json:"metadata_custom_fields,omitempty"`

	// Fixed values written to Zoho invoice custom fields on every sync, independent of
	// any metadata source.
	GlobalCustomFields []GlobalCustomField `json:"global_custom_fields,omitempty"`

	// Zoho rejects payments on draft invoices, and merchants configure a Zoho auto-approval
	// rule for FlexPrice-sent invoices, so we submit, wait for that rule to fire, then pay.
	SubmitForApproval bool `json:"submit_for_approval,omitempty"`

	// Zoho payment modes are merchant-editable free strings with no id, so this is passed
	// through verbatim. Empty means DefaultZohoPaymentMode.
	PaymentMode string `json:"payment_mode,omitempty"`

	// Zoho chart-of-accounts id ("Deposit To"). Empty omits account_id, leaving Zoho's
	// Undeposited Funds default.a
	DepositToAccountID string `json:"deposit_to_account_id,omitempty"`

	// Online payment gateways attached to the Zoho invoice as payment options, so the Zoho
	// invoice carries online payment links.
	PaymentGateways *ZohoPaymentGatewaySettings `json:"payment_gateways,omitempty"`
}

// ZohoPaymentGatewaySettings lists the Zoho Books gateways attached to synced invoices.
// Each gateway must also be set up under Online Payments in Zoho Books.
type ZohoPaymentGatewaySettings struct {
	Enabled  bool                 `json:"enabled"`
	Gateways []ZohoPaymentGateway `json:"gateways,omitempty"`

	// Sent as additional_field1 on the PayPal gateway. Required when PayPal is selected.
	PayPalPaymentMethod ZohoPayPalPaymentMethod `json:"paypal_payment_method,omitempty"`
}

// ZohoPaymentGateway is a Zoho Books online payment gateway, sent as gateway_name in an
// invoice's payment options.
type ZohoPaymentGateway string

const (
	ZohoPaymentGatewayPayPal       ZohoPaymentGateway = "paypal"
	ZohoPaymentGatewayStripe       ZohoPaymentGateway = "stripe"
	ZohoPaymentGatewayAuthorizeNet ZohoPaymentGateway = "authorize_net"
	ZohoPaymentGatewayPayflowPro   ZohoPaymentGateway = "payflow_pro"
	ZohoPaymentGateway2Checkout    ZohoPaymentGateway = "2checkout"
	ZohoPaymentGatewayBraintree    ZohoPaymentGateway = "braintree"
	// Not in Zoho's documented gateway_name values, but offered under Online Payments in Zoho Books.
	ZohoPaymentGatewayRazorpay ZohoPaymentGateway = "razorpay"
)

// ZohoPayPalPaymentMethod is the PayPal checkout flow Zoho Books uses for an invoice.
type ZohoPayPalPaymentMethod string

const (
	ZohoPayPalPaymentMethodStandard ZohoPayPalPaymentMethod = "standard"
	ZohoPayPalPaymentMethodAdaptive ZohoPayPalPaymentMethod = "adaptive"
)

func (s *ZohoPaymentGatewaySettings) Validate() error {
	if s == nil {
		return nil
	}

	if s.Enabled && len(s.Gateways) == 0 {
		return ierr.NewError("no zoho payment gateway selected").
			WithHint("Select at least one payment gateway to attach to Zoho invoices").
			Mark(ierr.ErrValidation)
	}

	for _, gateway := range s.Gateways {
		switch gateway {
		case ZohoPaymentGatewayPayPal, ZohoPaymentGatewayStripe, ZohoPaymentGatewayAuthorizeNet,
			ZohoPaymentGatewayPayflowPro, ZohoPaymentGateway2Checkout, ZohoPaymentGatewayBraintree,
			ZohoPaymentGatewayRazorpay:
		default:
			return ierr.NewError("invalid zoho payment gateway").
				WithHint(fmt.Sprintf("gateways must be one of %q, %q, %q, %q, %q, %q or %q",
					ZohoPaymentGatewayPayPal, ZohoPaymentGatewayStripe, ZohoPaymentGatewayAuthorizeNet,
					ZohoPaymentGatewayPayflowPro, ZohoPaymentGateway2Checkout, ZohoPaymentGatewayBraintree,
					ZohoPaymentGatewayRazorpay)).
				Mark(ierr.ErrValidation)
		}
	}

	if lo.Contains(s.Gateways, ZohoPaymentGatewayPayPal) {
		switch s.PayPalPaymentMethod {
		case ZohoPayPalPaymentMethodStandard, ZohoPayPalPaymentMethodAdaptive:
		default:
			return ierr.NewError("invalid zoho paypal payment method").
				WithHint(fmt.Sprintf("paypal_payment_method must be %q or %q when paypal is selected",
					ZohoPayPalPaymentMethodStandard, ZohoPayPalPaymentMethodAdaptive)).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// IsZohoPaymentGatewaysEnabled reports whether synced invoices carry the selected payment
// gateways as Zoho payment options.
func (s *InvoiceSyncSettings) IsZohoPaymentGatewaysEnabled() bool {
	return s != nil && s.PaymentGateways != nil && s.PaymentGateways.Enabled
}

// ZohoPaymentGateways returns the gateways to attach to synced Zoho invoices, or nil when
// attaching is off.
func (s *InvoiceSyncSettings) ZohoPaymentGateways() []ZohoPaymentGateway {
	if !s.IsZohoPaymentGatewaysEnabled() {
		return nil
	}
	return s.PaymentGateways.Gateways
}

func (s *InvoiceSyncSettings) StripeAutoAdvance() *bool {
	if s == nil {
		return nil
	}
	return s.AutoAdvance
}

func (s *InvoiceSyncSettings) IsStripeSendInvoiceEmailEnabled() bool {
	return s == nil || s.SendInvoiceEmail == nil || *s.SendInvoiceEmail
}

// IsSubmitForApprovalEnabled reports whether synced invoices should be submitted into the
// merchant's Zoho Books approval flow before payment is recorded against them.
func (s *InvoiceSyncSettings) IsSubmitForApprovalEnabled() bool {
	return s != nil && s.SubmitForApproval
}

func (s *InvoiceSyncSettings) ZohoPaymentMode() string {
	if s == nil {
		return DefaultZohoPaymentMode
	}
	if mode := strings.TrimSpace(s.PaymentMode); mode != "" {
		return mode
	}
	return DefaultZohoPaymentMode
}

func (s *InvoiceSyncSettings) ZohoDepositToAccountID() string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.DepositToAccountID)
}

// The payment mode is deliberately not checked against Zoho's built-in list: merchants edit
// that list and add their own modes.
func (s *InvoiceSyncSettings) ValidateZohoPaymentSettings() error {
	if s == nil {
		return nil
	}

	if mode := strings.TrimSpace(s.PaymentMode); len(mode) > maxZohoPaymentModeLen {
		return ierr.NewError("zoho payment mode is too long").
			WithHint(fmt.Sprintf("payment_mode must be at most %d characters", maxZohoPaymentModeLen)).
			Mark(ierr.ErrValidation)
	}

	// Zoho entity ids are numeric, so rejecting anything else catches the likely
	// misconfiguration - pasting the account name - at save time instead of during mark-paid.
	accountID := strings.TrimSpace(s.DepositToAccountID)
	if accountID == "" {
		return nil
	}
	if len(accountID) > maxZohoAccountIDLen {
		return ierr.NewError("zoho deposit to account id is too long").
			WithHint(fmt.Sprintf("deposit_to_account_id must be at most %d characters", maxZohoAccountIDLen)).
			Mark(ierr.ErrValidation)
	}
	for _, r := range accountID {
		if r < '0' || r > '9' {
			return ierr.NewError("invalid zoho deposit to account id").
				WithHint("deposit_to_account_id must be the numeric Zoho chart-of-accounts id, not the account name").
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

type MetadataCustomFieldSource string

const (
	// MaxMetadataCustomFields bounds the mapping list; a Zoho org supports far fewer
	// custom fields per module than this.
	MaxMetadataCustomFields = 50
	maxCustomFieldRefLen    = 255

	// Zoho's built-in catch-all payment mode.
	DefaultZohoPaymentMode = "others"
	maxZohoPaymentModeLen  = 100
	maxZohoAccountIDLen    = 30
)

const (
	MetadataCustomFieldSourceCustomer MetadataCustomFieldSource = "customer"
	MetadataCustomFieldSourceInvoice  MetadataCustomFieldSource = "invoice"
)

type MetadataCustomField struct {
	Source      MetadataCustomFieldSource `json:"source"`
	MetadataKey string                    `json:"metadata_key"`
	Field       string                    `json:"field"`
}

func (m MetadataCustomField) Validate() error {
	switch m.Source {
	case MetadataCustomFieldSourceCustomer, MetadataCustomFieldSourceInvoice:
	default:
		return ierr.NewError("invalid metadata custom field source").
			WithHint(fmt.Sprintf("source must be %q or %q",
				MetadataCustomFieldSourceCustomer, MetadataCustomFieldSourceInvoice)).
			Mark(ierr.ErrValidation)
	}

	key := strings.TrimSpace(m.MetadataKey)
	if key == "" {
		return ierr.NewError("metadata custom field key is required").
			WithHint("Provide the metadata key to copy from").
			Mark(ierr.ErrValidation)
	}
	if len(key) > maxCustomFieldRefLen {
		return ierr.NewError("metadata custom field key is too long").
			WithHint(fmt.Sprintf("metadata_key must be at most %d characters", maxCustomFieldRefLen)).
			Mark(ierr.ErrValidation)
	}

	field := strings.TrimSpace(m.Field)
	if field == "" {
		return ierr.NewError("metadata custom field target is required").
			WithHint("Provide the Zoho custom field API name or ID to write to").
			Mark(ierr.ErrValidation)
	}
	if len(field) > maxCustomFieldRefLen {
		return ierr.NewError("metadata custom field target is too long").
			WithHint(fmt.Sprintf("field must be at most %d characters", maxCustomFieldRefLen)).
			Mark(ierr.ErrValidation)
	}

	return nil
}

type GlobalCustomField struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

func (g GlobalCustomField) Validate() error {
	field := strings.TrimSpace(g.Field)
	if field == "" {
		return ierr.NewError("global custom field target is required").
			WithHint("Provide the Zoho custom field API name or ID to write to").
			Mark(ierr.ErrValidation)
	}
	if len(field) > maxCustomFieldRefLen {
		return ierr.NewError("global custom field target is too long").
			WithHint(fmt.Sprintf("field must be at most %d characters", maxCustomFieldRefLen)).
			Mark(ierr.ErrValidation)
	}
	if strings.TrimSpace(g.Value) == "" {
		return ierr.NewError("global custom field value is required").
			WithHint("Provide the value to write, or drop the mapping").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// All three custom field families write into one Zoho field namespace, where a second write
// silently overwrites the first, so they are validated together against a shared field set.
func (s *InvoiceSyncSettings) ValidateCustomFields() error {
	if s == nil {
		return nil
	}

	if len(s.MetadataCustomFields)+len(s.GlobalCustomFields) > MaxMetadataCustomFields {
		return ierr.NewError("too many custom field mappings").
			WithHint(fmt.Sprintf("At most %d custom fields may be mapped", MaxMetadataCustomFields)).
			Mark(ierr.ErrValidation)
	}

	seen := make(map[string]struct{}, len(s.MetadataCustomFields)+len(s.GlobalCustomFields)+2)

	claim := func(field string) error {
		field = strings.TrimSpace(field)
		if _, dup := seen[field]; dup {
			return ierr.NewError("duplicate zoho custom field mapping").
				WithHint(fmt.Sprintf("Zoho custom field %q is mapped more than once", field)).
				Mark(ierr.ErrValidation)
		}
		seen[field] = struct{}{}
		return nil
	}

	// Claimed the same way as the other families so a whitespace variant cannot slip past
	// the duplicate check and silently overwrite the field it collides with.
	if s.ServicePeriodCustomFields.IsConfigured() {
		if err := claim(s.ServicePeriodCustomFields.StartFieldID); err != nil {
			return err
		}
		if err := claim(s.ServicePeriodCustomFields.EndFieldID); err != nil {
			return err
		}
	}

	for _, g := range s.GlobalCustomFields {
		if err := g.Validate(); err != nil {
			return err
		}
		if err := claim(g.Field); err != nil {
			return err
		}
	}

	for _, m := range s.MetadataCustomFields {
		if err := m.Validate(); err != nil {
			return err
		}
		if err := claim(m.Field); err != nil {
			return err
		}
	}

	return nil
}

// ServicePeriodCustomFields holds the Zoho custom field IDs for the service period.
type ServicePeriodCustomFields struct {
	StartFieldID string `json:"start_field_id,omitempty"`
	EndFieldID   string `json:"end_field_id,omitempty"`
}

// IsConfigured reports whether both field IDs are present. A half-configured pair
// would render a start date with no end date, so both are required together.
func (s *ServicePeriodCustomFields) IsConfigured() bool {
	if s == nil {
		return false
	}
	return s.StartFieldID != "" && s.EndFieldID != ""
}

func (s *ServicePeriodCustomFields) Validate() error {
	if s == nil {
		return nil
	}
	if (s.StartFieldID == "") != (s.EndFieldID == "") {
		return ierr.NewError("service period custom fields must be set together").
			WithHint("Provide both start_field_id and end_field_id, or neither").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// NormalizedFixedQuantity returns how many units of NormalizeFixedTo fit between start and end.
// Returns 0 if either date is nil, settings are nil, or NormalizeFixedTo is empty.
func (s *InvoiceSyncSettings) NormalizedFixedQuantity(billingPeriod *string) int {
	if s == nil || s.NormalizeFixedTo == "" || billingPeriod == nil || *billingPeriod == "" {
		return 0
	}
	return periodQuantity(*billingPeriod, s.NormalizeFixedTo)
}

// periodQuantity computes how many whole units of the target billing period fit in [start, end).
func periodQuantity(billingPeriod string, target BillingPeriod) int {
	monthsFor := map[BillingPeriod]int{
		BILLING_PERIOD_MONTHLY:   1,
		BILLING_PERIOD_QUARTER:   3,
		BILLING_PERIOD_HALF_YEAR: 6,
		BILLING_PERIOD_ANNUAL:    12,
	}

	bp, bpOk := monthsFor[BillingPeriod(billingPeriod)]
	t, tOk := monthsFor[target]

	if !bpOk || !tOk || t == 0 || t > bp {
		return 0
	}

	return bp / t
}

// DefaultSyncConfig returns a sync config with all entities disabled
func DefaultSyncConfig() *SyncConfig {
	return &SyncConfig{
		// Integration sync
		Plan:         &EntitySyncConfig{Inbound: false, Outbound: false},
		Subscription: &EntitySyncConfig{Inbound: false, Outbound: false},
		Invoice:      &EntitySyncConfig{Inbound: false, Outbound: false},
		Customer:     &EntitySyncConfig{Inbound: false, Outbound: false},
		Payment:      &EntitySyncConfig{Inbound: false, Outbound: false},
		Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
		// CRM sync
		Deal:  &EntitySyncConfig{Inbound: false, Outbound: false},
		Quote: &EntitySyncConfig{Inbound: false, Outbound: false},
	}
}

// Ent calls this without provider context; skips Region.
func (s *SyncConfig) Validate() error {
	if s == nil {
		return nil
	}

	if s.Plan != nil && s.Plan.Outbound {
		return ierr.NewError("plan outbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.Subscription != nil && s.Subscription.Outbound {
		return ierr.NewError("subscription outbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.Invoice != nil && s.Invoice.Inbound {
		return ierr.NewError("invoice inbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.CreditNote != nil && s.CreditNote.Inbound {
		return ierr.NewError("credit note inbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.CreditNote != nil && s.CreditNote.Outbound && (s.Invoice == nil || !s.Invoice.Outbound) {
		return ierr.NewError("credit note sync requires invoice outbound sync").
			WithHint("Enable invoice outbound sync to sync credit notes to Zoho Books").
			Mark(ierr.ErrValidation)
	}

	// Zoho rejects a credit note refund without a Bank or Cash account to pay it from.
	if s.CreditNote != nil && s.CreditNote.Outbound && s.InvoiceSyncSettings.ZohoDepositToAccountID() == "" {
		return ierr.NewError("credit note sync requires a deposit to account").
			WithHint("Set deposit_to_account_id to the Zoho Bank or Cash account credit note refunds are paid from").
			Mark(ierr.ErrValidation)
	}

	if s.CreditNote != nil && s.CreditNote.Outbound && s.InvoiceSyncSettings.IsSubmitForApprovalEnabled() {
		return ierr.NewError("credit note sync requires submit for approval to be disabled").
			WithHint("Disable submit_for_approval to sync credit notes to Zoho Books").
			Mark(ierr.ErrValidation)
	}

	if s.Deal != nil && s.Deal.Inbound {
		return ierr.NewError("deal inbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.Quote != nil && s.Quote.Inbound {
		return ierr.NewError("quote inbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.Price != nil && s.Price.Inbound {
		return ierr.NewError("price inbound sync is not allowed").Mark(ierr.ErrValidation)
	}

	if s.Storage != nil {
		if err := s.Storage.Validate(); err != nil {
			return err
		}
	}

	// Validate AWS Marketplace config if present
	if s.AWSMarketplace != nil {
		if err := s.AWSMarketplace.Validate(); err != nil {
			return err
		}
	}

	if s.InvoiceSyncSettings != nil && s.InvoiceSyncSettings.NormalizeFixedTo != "" {
		if err := s.InvoiceSyncSettings.NormalizeFixedTo.Validate(); err != nil {
			return ierr.NewError("invalid normalize_fixed_to billing period").
				WithHint(err.Error()).
				Mark(ierr.ErrValidation)
		}
	}

	if s.InvoiceSyncSettings != nil {
		if err := s.InvoiceSyncSettings.ServicePeriodCustomFields.Validate(); err != nil {
			return err
		}
		if err := s.InvoiceSyncSettings.ValidateCustomFields(); err != nil {
			return err
		}
		if err := s.InvoiceSyncSettings.ValidateZohoPaymentSettings(); err != nil {
			return err
		}
		if err := s.InvoiceSyncSettings.PaymentGateways.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// Enforces S3-only Region rule.
func (s *SyncConfig) ValidateForProvider(providerType SecretProvider) error {
	if s == nil {
		return nil
	}

	if err := s.Validate(); err != nil {
		return err
	}

	if s.Storage != nil {
		if err := s.Storage.ValidateForProvider(providerType); err != nil {
			return err
		}
	}

	return nil
}

func ProviderBaseSyncConfig(provider SecretProvider) *SyncConfig {
	off := &EntitySyncConfig{Inbound: false, Outbound: false}

	switch provider {
	case SecretProviderStripe:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: true, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        off,
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderHubSpot:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: true, Outbound: false},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderRazorpay:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderChargebee:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderQuickBooks:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderZohoBooks:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: false},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderPaddle:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: true, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: true, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderNomod:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderMoyasar:
		return &SyncConfig{
			Customer:     off,
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderWhop:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	case SecretProviderTabs:
		return &SyncConfig{
			Customer:     &EntitySyncConfig{Inbound: false, Outbound: true},
			Invoice:      &EntitySyncConfig{Inbound: false, Outbound: true},
			Payment:      off,
			Plan:         off,
			Subscription: off,
			Price:        &EntitySyncConfig{Inbound: false, Outbound: false},
			Deal:         off,
			Quote:        off,
		}
	default:
		return nil
	}
}
