package types

import (
	"encoding/json"
	"testing"

	"github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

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

func TestExportSourceConfig_GetCustomerFilterAndEnums(t *testing.T) {
	cf := &CustomerFilter{}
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
