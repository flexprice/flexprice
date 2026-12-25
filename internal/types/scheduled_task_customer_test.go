package types

import (
	"encoding/json"
	"testing"

	"github.com/cockroachdb/errors"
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
