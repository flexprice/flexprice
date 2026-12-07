package types

import (
	"encoding/json"
	"testing"

	"github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestSanitizeExportCustomerFilter(t *testing.T) {
	require.Nil(t, SanitizeExportCustomerFilter(nil))

	archived := StatusArchived
	in := &CustomerFilter{
		QueryFilter:     &QueryFilter{Limit: lo.ToPtr(5), Offset: lo.ToPtr(2), Status: &archived, Sort: lo.ToPtr("name"), Order: lo.ToPtr("asc"), Expand: lo.ToPtr("x")},
		TimeRangeFilter: &TimeRangeFilter{},
		MetadataFilter:  &MetadataFilter{Metadata: map[string]string{"k": "v"}},
		Filters:         []*FilterCondition{{Field: lo.ToPtr("name")}},
		Sort:            []*SortCondition{{Field: "name"}},
		CustomerIDs:     []string{"c1"},
		ExternalIDs:     []string{"e1"},
		ExternalID:      "e1",
		Email:           "a@b.co",
		BillingEntityID: "be1",
	}
	out := SanitizeExportCustomerFilter(in)

	require.Equal(t, &QueryFilter{Status: &archived}, out.QueryFilter)
	require.Nil(t, out.TimeRangeFilter)
	require.Nil(t, out.Sort)
	require.Empty(t, out.CustomerIDs)
	require.Empty(t, out.ExternalIDs)
	require.Empty(t, out.ExternalID)
	require.Equal(t, in.Filters, out.Filters)
	require.Equal(t, in.MetadataFilter, out.MetadataFilter)
	require.Equal(t, "a@b.co", out.Email)
	require.Equal(t, "be1", out.BillingEntityID)
	require.NotNil(t, in.QueryFilter.Limit, "input untouched")

	empty := SanitizeExportCustomerFilter(&CustomerFilter{})
	require.NotNil(t, empty)
	require.Nil(t, empty.QueryFilter)

	emptyFilters := SanitizeExportCustomerFilter(&CustomerFilter{Filters: []*FilterCondition{}})
	require.NotNil(t, emptyFilters.Filters)
	require.Empty(t, emptyFilters.Filters)
}

func TestCustomerFilter_EmptyFiltersSurviveJSON(t *testing.T) {
	stored := func(in *CustomerFilter) *CustomerFilter {
		raw, err := json.Marshal(SanitizeExportCustomerFilter(in))
		require.NoError(t, err)
		var out CustomerFilter
		require.NoError(t, json.Unmarshal(raw, &out))
		return &out
	}

	explicit := stored(&CustomerFilter{Filters: []*FilterCondition{}})
	require.NotNil(t, explicit.Filters)
	require.Equal(t, "", explicit.GetStatus())

	absent := stored(&CustomerFilter{})
	require.Nil(t, absent.Filters)
	require.Equal(t, string(StatusPublished), absent.GetStatus())

	var fromNull CustomerFilter
	require.NoError(t, json.Unmarshal([]byte(`{"filters":null}`), &fromNull))
	require.Nil(t, fromNull.Filters)
}

func TestValidateExportCustomerFilter(t *testing.T) {
	require.NoError(t, ValidateExportCustomerFilter(nil))
	require.NoError(t, ValidateExportCustomerFilter(&CustomerFilter{Email: "a@b.co"}))
	for _, f := range []*CustomerFilter{
		{CustomerIDs: []string{"c1"}},
		{ExternalIDs: []string{"e1"}},
		{ExternalID: "e1"},
	} {
		require.Error(t, ValidateExportCustomerFilter(f))
	}
}

func TestExportSourceConfig_ValidateCustomerFilter(t *testing.T) {
	cf := &CustomerFilter{}
	require.NoError(t, (&ExportSourceConfig{CustomerFilter: cf}).Validate(ScheduledTaskEntityTypeCustomers))
	require.Error(t, (*ExportSourceConfig)(nil).Validate(ScheduledTaskEntityTypeCustomers))
	require.Error(t, (&ExportSourceConfig{}).Validate(ScheduledTaskEntityTypeCustomers))
	require.NoError(t, (&ExportSourceConfig{CustomerFilter: cf}).Validate(ScheduledTaskEntityTypeInvoice))
	require.Error(t, (&ExportSourceConfig{CustomerFilter: cf}).Validate(ScheduledTaskEntityTypeEvents))
	require.Error(t, (&ExportSourceConfig{ViewID: "v", CustomerFilter: cf}).Validate(ScheduledTaskEntityTypeAnalyticsView))
	require.Error(t, (&ExportSourceConfig{ReportKey: "k", CustomerFilter: cf}).Validate(ScheduledTaskEntityTypeInvoice))
	require.NoError(t, (*ExportSourceConfig)(nil).Validate(ScheduledTaskEntityTypeInvoice))
	require.Error(t, (*ExportSourceConfig)(nil).Validate(ScheduledTaskEntityTypeReport))
	require.Error(t, (&ExportSourceConfig{ViewID: "v"}).Validate(ScheduledTaskEntityTypeReport))
	require.Error(t, (&ExportSourceConfig{ReportKey: "k"}).Validate(ScheduledTaskEntityTypeReport))
	require.NoError(t, (&ExportSourceConfig{ReportKey: "k", ReportParams: &ReportParams{Shape: "s"}, CustomerFilter: cf}).Validate(ScheduledTaskEntityTypeReport))
	require.Error(t, (&ExportSourceConfig{}).Validate(ScheduledTaskEntityTypeAnalyticsView))
	require.Same(t, cf, (&ExportSourceConfig{CustomerFilter: cf}).GetCustomerFilter())
	require.Nil(t, (*ExportSourceConfig)(nil).GetCustomerFilter())
	require.Error(t, ScheduledTaskEntityType("nope").Validate())
	require.Error(t, ScheduledTaskEntityType("").Validate())
	require.NoError(t, ScheduledTaskEntityTypeCustomers.Validate())
	require.NoError(t, ExportOriginConsole.Validate())
	require.NoError(t, ExportOriginCustomersPage.Validate())
	require.Error(t, ExportOrigin("x").Validate())
}

func TestExportSourceConfig_UnmarshalStrictCustomerFilter(t *testing.T) {
	var cfg ExportSourceConfig
	require.NoError(t, json.Unmarshal([]byte(`{"customer_filter":{}}`), &cfg))
	require.NotNil(t, cfg.CustomerFilter)

	cfg = ExportSourceConfig{}
	require.NoError(t, json.Unmarshal([]byte(`{"view_id":"v","customer_filter":null}`), &cfg))
	require.Nil(t, cfg.CustomerFilter)
	require.Equal(t, "v", cfg.ViewID)

	cfg = ExportSourceConfig{}
	full := `{"customer_filter":{"limit":5,"offset":1,"status":"archived","sort":[],"order":"asc","expand":"x","start_time":"2026-01-01T00:00:00Z","end_time":"2026-01-02T00:00:00Z","metadata":{"k":"v"},"filters":[],"email":"a@b.co","billing_entity_id":"be"}}`
	require.NoError(t, json.Unmarshal([]byte(full), &cfg))
	require.Equal(t, "be", cfg.CustomerFilter.BillingEntityID)

	cfg = ExportSourceConfig{}
	err := json.Unmarshal([]byte(`{"customer_filter":{"emial":"a@b.co"}}`), &cfg)
	require.Error(t, err)
	require.Equal(t, "Unknown customer filter field: emial", errors.GetAllHints(err)[0])

	require.Error(t, json.Unmarshal([]byte(`{"customer_filter":{"email":5}}`), &cfg))
	require.Error(t, json.Unmarshal([]byte(`{"customer_filter":"x"}`), &cfg))
	require.Error(t, json.Unmarshal([]byte(`{"view_id":5}`), &cfg))
}

func TestScheduledTaskEntityType_FilteredCustomerCaps(t *testing.T) {
	tests := []struct {
		entity      ScheduledTaskEntityType
		allowed     bool
		maxCustomer int
	}{
		{ScheduledTaskEntityTypeCustomers, true, 0},
		{ScheduledTaskEntityTypeReport, true, MaxReportFilteredCustomers},
		{ScheduledTaskEntityTypeInvoice, true, MaxExportFilteredCustomers},
		{ScheduledTaskEntityTypeWalletLedger, true, MaxExportFilteredCustomers},
		{ScheduledTaskEntityTypeEvents, false, MaxExportFilteredCustomers},
		{ScheduledTaskEntityTypeAnalyticsView, false, MaxExportFilteredCustomers},
	}
	for _, tt := range tests {
		t.Run(string(tt.entity), func(t *testing.T) {
			require.Equal(t, tt.allowed, tt.entity.AllowsCustomerFilter())
			require.Equal(t, tt.maxCustomer, tt.entity.MaxFilteredCustomers())
		})
	}

	capErr := FilteredCustomersCapError(7)
	require.True(t, ierr.IsValidation(capErr))
	require.Equal(t, "Filter matches more than 7 customers; narrow it", errors.GetAllHints(capErr)[0])

	exportErr := CustomersExportCapError(9)
	require.True(t, ierr.IsValidation(exportErr))
	require.Equal(t, "Export has more than 9 customers; narrow the customer filter", errors.GetAllHints(exportErr)[0])
}
