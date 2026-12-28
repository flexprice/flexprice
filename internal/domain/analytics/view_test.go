package analytics

import (
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidate_RejectsEmptyMetrics(t *testing.T) {
	def := ViewDefinition{Shape: types.ShapeTimeseries, Metrics: []types.Metric{}}
	require.Error(t, def.Validate())
}

func TestValidate_RejectsInvalidMetric(t *testing.T) {
	def := ViewDefinition{Shape: types.ShapeBreakdown, Metrics: []types.Metric{types.Metric("total_cost")}}
	require.Error(t, def.Validate())
}

func TestValidate_RejectsInvalidDimension(t *testing.T) {
	def := ViewDefinition{Shape: types.ShapeBreakdown, Metrics: []types.Metric{types.MetricUsageQuantity}, Dimensions: []string{"plan_id"}}
	require.Error(t, def.Validate())
}

func TestValidate_AcceptsAllowlistedDimensions(t *testing.T) {
	def := ViewDefinition{
		Shape:      types.ShapeBreakdown,
		Metrics:    []types.Metric{types.MetricUsageQuantity},
		Dimensions: []string{"meter_id", "source", "external_customer_id", "customer_id", "properties.region"},
	}
	require.NoError(t, def.Validate())
}

func TestValidate_RejectsInvalidSortDirection(t *testing.T) {
	def := ViewDefinition{
		Shape:   types.ShapeBreakdown,
		Metrics: []types.Metric{types.MetricUsageQuantity},
		Sort:    []*SortSpec{{Field: "usage_quantity", Dir: types.SortDirection("sideways")}},
	}
	require.Error(t, def.Validate())
}

func TestValidateDimensions_RejectsEmptyPropertyField(t *testing.T) {
	require.Error(t, ValidateDimensions([]string{"properties."}))
}

func TestViewDefinition_ReportFamily(t *testing.T) {
	ok := ViewDefinition{Family: types.FamilyReport, Shape: types.ShapeScalar, Metrics: []types.Metric{types.MetricInvoiceTotal}, Time: TimeSpecRaw{Range: "this_month"}, Display: "table"}
	require.NoError(t, ok.Validate())

	bad := map[string]ViewDefinition{
		"two metrics":   {Family: types.FamilyReport, Shape: types.ShapeScalar, Metrics: []types.Metric{types.MetricInvoiceTotal, types.MetricARPU}, Time: TimeSpecRaw{Range: "this_month"}},
		"unknown key":   {Family: types.FamilyReport, Shape: types.ShapeScalar, Metrics: []types.Metric{"nope"}, Time: TimeSpecRaw{Range: "this_month"}},
		"bad display":   {Family: types.FamilyReport, Shape: types.ShapeScalar, Metrics: []types.Metric{types.MetricInvoiceTotal}, Time: TimeSpecRaw{Range: "this_month"}, Display: "pie"},
		"bad range":     {Family: types.FamilyReport, Shape: types.ShapeScalar, Metrics: []types.Metric{types.MetricInvoiceTotal}, Time: TimeSpecRaw{Range: "today"}},
		"missing range": {Family: types.FamilyReport, Shape: types.ShapeScalar, Metrics: []types.Metric{types.MetricInvoiceTotal}},
	}
	for name, d := range bad {
		err := d.Validate()
		require.Error(t, err, name)
		assert.True(t, ierr.IsValidation(err), name)
	}
}
