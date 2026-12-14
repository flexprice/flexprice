package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type SecretType string

// Secret types
const (
	SecretTypePrivateKey     SecretType = "private_key"
	SecretTypePublishableKey SecretType = "publishable_key"
	SecretTypeIntegration    SecretType = "integration"
)

func (t SecretType) Validate() error {
	allowedSecretTypes := []SecretType{SecretTypePrivateKey, SecretTypePublishableKey, SecretTypeIntegration}
	if !lo.Contains(allowedSecretTypes, t) {
		return ierr.NewError("invalid secret type").
			WithHint("Invalid secret type").
			Mark(ierr.ErrValidation)
	}
	return nil
}

type SecretProvider string

// Provider types
const (
	SecretProviderFlexPrice        SecretProvider = "flexprice"
	SecretProviderStripe           SecretProvider = "stripe"
	SecretProviderS3               SecretProvider = "s3"  // supports multiple connections per environment
	SecretProviderGCS              SecretProvider = "gcs" // supports multiple connections per environment, service-account JSON creds
	SecretProviderHubSpot          SecretProvider = "hubspot"
	SecretProviderRazorpay         SecretProvider = "razorpay"
	SecretProviderChargebee        SecretProvider = "chargebee"
	SecretProviderQuickBooks       SecretProvider = "quickbooks" // #nosec G101 -- enum value name, not a secret
	SecretProviderZohoBooks        SecretProvider = "zoho_books"
	SecretProviderNomod            SecretProvider = "nomod"
	SecretProviderMoyasar          SecretProvider = "moyasar"
	SecretProviderPaddle           SecretProvider = "paddle"
	SecretProviderWhop             SecretProvider = "whop"
	SecretProviderTabs             SecretProvider = "tabs"
	SecretProviderAWSMarketplace   SecretProvider = "aws_marketplace"
	SecretProviderGCPMarketplace   SecretProvider = "gcp_marketplace"
	SecretProviderAzureMarketplace SecretProvider = "azure_marketplace" // #nosec G101 -- provider enum value, not a secret
)

func (p SecretProvider) Validate() error {
	allowedSecretProviders := []SecretProvider{
		SecretProviderFlexPrice,
		SecretProviderStripe,
		SecretProviderS3,
		SecretProviderGCS,
		SecretProviderHubSpot,
		SecretProviderRazorpay,
		SecretProviderChargebee,
		SecretProviderQuickBooks,
		SecretProviderZohoBooks,
		SecretProviderNomod,
		SecretProviderMoyasar,
		SecretProviderPaddle,
		SecretProviderWhop,
		SecretProviderTabs,
		SecretProviderAWSMarketplace,
		SecretProviderGCPMarketplace,
		SecretProviderAzureMarketplace,
	}
	if !lo.Contains(allowedSecretProviders, p) {
		return ierr.NewError("invalid secret provider").
			WithHint("Invalid secret provider").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// secretProviderDisplayNames are the providers' names as people write them.
var secretProviderDisplayNames = map[SecretProvider]string{
	SecretProviderFlexPrice:        "Flexprice",
	SecretProviderStripe:           "Stripe",
	SecretProviderS3:               "Amazon S3",
	SecretProviderGCS:              "Google Cloud Storage",
	SecretProviderHubSpot:          "HubSpot",
	SecretProviderRazorpay:         "Razorpay",
	SecretProviderChargebee:        "Chargebee",
	SecretProviderQuickBooks:       "QuickBooks",
	SecretProviderZohoBooks:        "Zoho Books",
	SecretProviderNomod:            "Nomod",
	SecretProviderMoyasar:          "Moyasar",
	SecretProviderPaddle:           "Paddle",
	SecretProviderWhop:             "Whop",
	SecretProviderTabs:             "Tabs",
	SecretProviderAWSMarketplace:   "AWS Marketplace",
	SecretProviderGCPMarketplace:   "Google Cloud Marketplace",
	SecretProviderAzureMarketplace: "Azure Marketplace",
}

// DisplayName is the provider's name for messages people read; an unknown provider keeps its value.
func (p SecretProvider) DisplayName() string {
	if name, ok := secretProviderDisplayNames[p]; ok {
		return name
	}
	return string(p)
}

// SecretFilter defines the filter criteria for secrets
type SecretFilter struct {
	*QueryFilter
	*TimeRangeFilter

	Type         *SecretType     `json:"type,omitempty" form:"type"`
	Provider     *SecretProvider `json:"provider,omitempty" form:"provider"`
	Prefix       *string         `json:"prefix,omitempty" form:"prefix"`
	UserID       *string         `json:"user_id,omitempty" form:"user_id"`
	NotExpiredAt *time.Time      `json:"-"` // exclude records expired before this time (expires_at IS NULL OR expires_at > value)
	SecretIDs    []string        `json:"-"`
}

func NewSecretFilter() *SecretFilter {
	return &SecretFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func NewNoLimitSecretFilter() *SecretFilter {
	return &SecretFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func (f *SecretFilter) Validate() error {
	if f == nil {
		return nil
	}

	if f.QueryFilter == nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return err
		}
	}

	if f.TimeRangeFilter != nil {
		if err := f.TimeRangeFilter.Validate(); err != nil {
			return err
		}
	}

	if !f.GetExpand().IsEmpty() {
		if err := f.GetExpand().Validate(SecretExpandConfig); err != nil {
			return err
		}
	}

	if f.Type != nil {
		if err := f.Type.Validate(); err != nil {
			return err
		}
	}

	if f.Provider != nil {
		if err := f.Provider.Validate(); err != nil {
			return err
		}
	}

	return nil
}

func (f *SecretFilter) GetLimit() int {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

func (f *SecretFilter) GetOffset() int {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

func (f *SecretFilter) GetSort() string {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

func (f *SecretFilter) GetStatus() string {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

func (f *SecretFilter) GetOrder() string {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

func (f *SecretFilter) GetExpand() Expand {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *SecretFilter) IsUnlimited() bool {
	if f == nil || f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// SecretExpandConfig defines the allowed expand fields for secrets
var SecretExpandConfig = ExpandConfig{
	AllowedFields: []ExpandableField{},
	NestedExpands: map[ExpandableField][]ExpandableField{},
}
