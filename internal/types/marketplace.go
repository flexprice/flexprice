package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// MarketplaceUsagePolicy selects the usage window for a marketplace connection.
type MarketplaceUsagePolicy string

const (
	MarketplaceUsagePolicyStandard MarketplaceUsagePolicy = "STANDARD"
	MarketplaceUsagePolicyDaily    MarketplaceUsagePolicy = "DAILY"
)

func (p MarketplaceUsagePolicy) Validate() error {
	switch p {
	case MarketplaceUsagePolicyStandard, MarketplaceUsagePolicyDaily:
		return nil
	default:
		return ierr.NewError("invalid marketplace usage policy").
			WithHintf("Set metadata.marketplace_config.policy to %s or %s", MarketplaceUsagePolicyStandard, MarketplaceUsagePolicyDaily).
			Mark(ierr.ErrValidation)
	}
}

// GCPMetricValueType is the value type of a GCP Marketplace usage metric, as the seller defined it in
// the product's service configuration. services.report rejects a value whose type differs from it.
type GCPMetricValueType string

const (
	GCPMetricValueTypeInt64  GCPMetricValueType = "INT64"
	GCPMetricValueTypeDouble GCPMetricValueType = "DOUBLE"
)

// GCPPlanMetadataMetricValueType is the GCP plan mapping metadata key holding the metric's value
// type. A plan mapping without it reports INT64, the only type supported before the key existed.
const GCPPlanMetadataMetricValueType = "metric_value_type"

func (t GCPMetricValueType) Validate() error {
	allowed := []GCPMetricValueType{GCPMetricValueTypeInt64, GCPMetricValueTypeDouble}
	if !lo.Contains(allowed, t) {
		return ierr.NewErrorf("invalid gcp metric value type %q", t).
			WithHint("metric_value_type must be one of: INT64, DOUBLE").
			WithReportableDetails(map[string]any{
				"metric_value_type": t,
				"allowed":           allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// MarketplaceFailureReason is why a marketplace connection, usage report, or flush failed.
type MarketplaceFailureReason string

const (
	// MarketplaceFailureReasonAuthFailed means the marketplace rejected the connection's credentials.
	MarketplaceFailureReasonAuthFailed MarketplaceFailureReason = "auth_failed"
	// MarketplaceFailureReasonConnectionUnavailable means the marketplace connection is missing or incomplete.
	MarketplaceFailureReasonConnectionUnavailable MarketplaceFailureReason = "connection_unavailable"
	// MarketplaceFailureReasonMissingMapping means a required subscription, customer, or plan mapping is missing or invalid.
	MarketplaceFailureReasonMissingMapping MarketplaceFailureReason = "missing_mapping"
	// MarketplaceFailureReasonInvalidQuantity means the usage amount could not be converted to a valid marketplace quantity.
	MarketplaceFailureReasonInvalidQuantity MarketplaceFailureReason = "invalid_quantity"
	// MarketplaceFailureReasonProviderError means the marketplace API failed or rejected the usage record.
	MarketplaceFailureReasonProviderError MarketplaceFailureReason = "provider_error"
	// MarketplaceFailureReasonFlushFailed means the cancellation flush could not be completed.
	MarketplaceFailureReasonFlushFailed MarketplaceFailureReason = "flush_failed"
)

func (r MarketplaceFailureReason) Validate() error {
	switch r {
	case MarketplaceFailureReasonAuthFailed,
		MarketplaceFailureReasonConnectionUnavailable,
		MarketplaceFailureReasonMissingMapping,
		MarketplaceFailureReasonInvalidQuantity,
		MarketplaceFailureReasonProviderError,
		MarketplaceFailureReasonFlushFailed:
		return nil
	default:
		return ierr.NewErrorf("invalid marketplace failure reason: %q", r).
			WithHint("Provide a supported marketplace failure reason").
			Mark(ierr.ErrValidation)
	}
}

// HasProviderMessage reports whether this reason may have structured provider error details.
func (r MarketplaceFailureReason) HasProviderMessage() bool {
	return r == MarketplaceFailureReasonAuthFailed || r == MarketplaceFailureReasonProviderError
}
