package scheduledtask

import (
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestSanitizeCustomerFilter(t *testing.T) {
	require.Nil(t, SanitizeCustomerFilter(nil))

	archived := types.StatusArchived
	in := &types.CustomerFilter{
		QueryFilter:     &types.QueryFilter{Limit: lo.ToPtr(5), Offset: lo.ToPtr(2), Status: &archived, Sort: lo.ToPtr("name"), Order: lo.ToPtr("asc"), Expand: lo.ToPtr("x")},
		TimeRangeFilter: &types.TimeRangeFilter{},
		MetadataFilter:  &types.MetadataFilter{Metadata: map[string]string{"k": "v"}},
		Filters:         []*types.FilterCondition{{Field: lo.ToPtr("name")}},
		Sort:            []*types.SortCondition{{Field: "name"}},
		CustomerIDs:     []string{"c1"},
		ExternalIDs:     []string{"e1"},
		ExternalID:      "e1",
		Email:           "a@b.co",
		BillingEntityID: "be1",
	}
	out := SanitizeCustomerFilter(in)

	require.Equal(t, &types.QueryFilter{Status: &archived}, out.QueryFilter)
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

	empty := SanitizeCustomerFilter(&types.CustomerFilter{})
	require.NotNil(t, empty)
	require.Nil(t, empty.QueryFilter)

	emptyFilters := SanitizeCustomerFilter(&types.CustomerFilter{Filters: []*types.FilterCondition{}})
	require.NotNil(t, emptyFilters.Filters)
	require.Empty(t, emptyFilters.Filters)
}

func TestCustomerFilter_EmptyFiltersSurviveJSON(t *testing.T) {
	stored := func(in *types.CustomerFilter) *types.CustomerFilter {
		raw, err := json.Marshal(SanitizeCustomerFilter(in))
		require.NoError(t, err)
		var out types.CustomerFilter
		require.NoError(t, json.Unmarshal(raw, &out))
		return &out
	}

	explicit := stored(&types.CustomerFilter{Filters: []*types.FilterCondition{}})
	require.NotNil(t, explicit.Filters)
	require.Equal(t, "", explicit.GetStatus())

	absent := stored(&types.CustomerFilter{})
	require.Nil(t, absent.Filters)
	require.Equal(t, string(types.StatusPublished), absent.GetStatus())

	var fromNull types.CustomerFilter
	require.NoError(t, json.Unmarshal([]byte(`{"filters":null}`), &fromNull))
	require.Nil(t, fromNull.Filters)
}

func TestValidateSourceConfig_CustomerFilter(t *testing.T) {
	cf := &types.CustomerFilter{}
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeCustomers, &types.ExportSourceConfig{CustomerFilter: cf}))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeCustomers, nil))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeCustomers, &types.ExportSourceConfig{}))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeInvoice, &types.ExportSourceConfig{CustomerFilter: cf}))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeEvents, &types.ExportSourceConfig{CustomerFilter: cf}))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeRawEvents, &types.ExportSourceConfig{CustomerFilter: cf}))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeRevenueFacts, &types.ExportSourceConfig{CustomerFilter: cf}))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeAnalyticsView, &types.ExportSourceConfig{ViewID: "v", CustomerFilter: cf}))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeInvoice, &types.ExportSourceConfig{ReportKey: "k", CustomerFilter: cf}))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeInvoice, nil))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, nil))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, &types.ExportSourceConfig{ViewID: "v"}))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, &types.ExportSourceConfig{ReportKey: "k"}))
	require.NoError(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeReport, &types.ExportSourceConfig{ReportKey: "k", ReportParams: &types.ReportParams{Shape: "s"}, CustomerFilter: cf}))
	require.Error(t, ValidateSourceConfig(types.ScheduledTaskEntityTypeAnalyticsView, &types.ExportSourceConfig{}))
}

func TestAllowsCustomerFilter(t *testing.T) {
	for entity, want := range map[types.ScheduledTaskEntityType]bool{
		types.ScheduledTaskEntityTypeCustomers:     true,
		types.ScheduledTaskEntityTypeReport:        true,
		types.ScheduledTaskEntityTypeInvoice:       true,
		types.ScheduledTaskEntityTypeWalletLedger:  true,
		types.ScheduledTaskEntityTypeEvents:        true,
		types.ScheduledTaskEntityTypeRawEvents:     true,
		types.ScheduledTaskEntityTypeRevenueFacts:  false,
		types.ScheduledTaskEntityTypeAnalyticsView: false,
	} {
		require.Equal(t, want, AllowsCustomerFilter(entity), entity)
	}
}
