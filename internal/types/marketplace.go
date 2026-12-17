package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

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
