package dto

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

func TestGetEventsRequest_ValidateEventIDRequiresCustomer(t *testing.T) {
	tests := []struct {
		name    string
		req     GetEventsRequest
		wantErr bool
	}{
		{name: "event id without customer", req: GetEventsRequest{EventID: "evt_1"}, wantErr: true},
		{name: "event id with customer", req: GetEventsRequest{EventID: "evt_1", ExternalCustomerID: "cust_1"}},
		{name: "customer only", req: GetEventsRequest{ExternalCustomerID: "cust_1"}},
		{name: "no filters", req: GetEventsRequest{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
		})
	}
}

func TestGetUsageRequest_MeterExclusionsRemainInternal(t *testing.T) {
	var req GetUsageRequest
	err := json.Unmarshal([]byte(`{
		"filters": {"region": ["us", "eu"]},
		"excluded_property_filters": {"region": ["eu"]}
	}`), &req)
	require.NoError(t, err)
	require.Empty(t, req.ExcludedPropertyFilters)

	req.ExcludedPropertyFilters = map[string][]string{"region": {"us"}}
	params := req.ToUsageParams()
	require.Equal(t, []string{"us", "eu"}, params.Filters["region"])
	require.Equal(t, []string{"us"}, params.ExcludedPropertyFilters["region"])
}
