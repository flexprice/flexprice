package service

import (
	"encoding/json"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reportsSvc(repo *testutil.InMemoryReportsRepo) AnalyticsService {
	if repo.Max == 0 {
		repo.Max = 500
	}
	return NewAnalyticsService(ServiceParams{ReportsRepo: repo})
}

func TestListReports(t *testing.T) {
	res, err := reportsSvc(&testutil.InMemoryReportsRepo{On: true}).ListReports(billingCtx())
	require.NoError(t, err)
	require.NotEmpty(t, res.Items)
	assert.Equal(t, "invoice_total", res.Items[0].Key)
	assert.Equal(t, "Total billing", res.Items[0].Name)
}

func TestListReports_VariantFieldsOnlyWhereSet(t *testing.T) {
	res, err := reportsSvc(&testutil.InMemoryReportsRepo{On: true}).ListReports(billingCtx())
	require.NoError(t, err)
	raw := map[string]map[string]any{}
	for _, it := range res.Items {
		b, err := json.Marshal(it)
		require.NoError(t, err)
		m := map[string]any{}
		require.NoError(t, json.Unmarshal(b, &m))
		raw[it.Key] = m
	}
	assert.Equal(t, "Billed", raw["arpu"]["variant_label"])
	assert.NotContains(t, raw["arpu"], "variant_of")
	assert.Equal(t, "Paid", raw["arpu_paid"]["variant_label"])
	assert.Equal(t, "arpu", raw["arpu_paid"]["variant_of"])
	assert.Equal(t, "ARPU (paid)", raw["arpu_paid"]["name"])
	assert.NotContains(t, raw["invoice_total"], "variant_of")
	assert.NotContains(t, raw, "invoice_total_issued")
	assert.NotContains(t, raw, "net_billing_issued")
}

func TestListReports_DisabledIs403(t *testing.T) {
	_, err := reportsSvc(&testutil.InMemoryReportsRepo{On: false}).ListReports(billingCtx())
	require.Error(t, err)
	assert.True(t, ierr.IsPermissionDenied(err))
}

func TestRunReport_UnknownIs404(t *testing.T) {
	_, err := reportsSvc(&testutil.InMemoryReportsRepo{On: true}).RunReport(billingCtx(), "nope", &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-09-01..2026-10-01"})
	require.Error(t, err)
	assert.True(t, ierr.IsNotFound(err))
}

func TestRunReport_RejectsDisallowed(t *testing.T) {
	svc := reportsSvc(&testutil.InMemoryReportsRepo{On: true})
	for _, req := range []*dto.ReportQueryRequest{
		{Shape: "histogram", Range: "2026-09-01..2026-10-01"},
		{Shape: "breakdown", Dimensions: []string{"meter_id"}, Range: "2026-09-01..2026-10-01"},
		{Shape: "timeseries", Grain: "hour", Range: "2026-09-01..2026-10-01"},
		{Shape: "scalar", Compare: "last_decade", Range: "2026-09-01..2026-10-01"},
		{Shape: "scalar", Range: "2026-09-01..2026-10-01", Filters: []dto.ReportFilter{{Field: "tenant_id", Op: "eq", Value: []string{"x"}}}},
	} {
		_, err := svc.RunReport(billingCtx(), "invoice_total", req)
		require.Error(t, err, "%+v", req)
		assert.True(t, ierr.IsValidation(err), "%+v", req)
	}
}

func TestRunReport_CompareAddsChangeAndMeta(t *testing.T) {
	repo := &testutil.InMemoryReportsRepo{On: true, Columns: reportCols("currency", "invoice_total", "invoice_total_prev"), Rows: [][]string{{"usd", "110", "100"}, {"eur", "5", "0"}, {"inr", "x", "1"}, {"usd", "0", "4"}}}
	res, err := reportsSvc(repo).RunReport(billingCtx(), "invoice_total", &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-09-01..2026-10-01", Compare: "previous_period"})
	require.NoError(t, err)
	names := []string{}
	for _, c := range res.Columns {
		names = append(names, c.Name)
	}
	assert.Equal(t, []string{"currency", "invoice_total", "invoice_total_prev", "invoice_total_change_pct"}, names)
	assert.Equal(t, []string{"usd", "110", "100", "10"}, res.Rows[0])
	assert.Equal(t, "", res.Rows[1][3])
	assert.Equal(t, "", res.Rows[2][3])
	assert.Equal(t, "-100", res.Rows[3][3])
	assert.Equal(t, "2026-09-01T00:00:00Z", res.Meta.From)
	assert.Equal(t, "2026-10-01T00:00:00Z", res.Meta.To)
	assert.Equal(t, "2026-08-01T00:00:00Z", res.Meta.PrevFrom)
	assert.Equal(t, "2026-09-01T00:00:00Z", res.Meta.PrevTo)
	assert.Equal(t, "previous_period", repo.Last.Compare)
}

func TestRunReport_ARPUCompareAddsChange(t *testing.T) {
	repo := &testutil.InMemoryReportsRepo{On: true, Columns: reportCols("currency", "arpu", "arpu_prev"), Rows: [][]string{{"usd", "55", "50"}}}
	res, err := reportsSvc(repo).RunReport(billingCtx(), "arpu", &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-09-01..2026-10-01", Compare: "previous_period"})
	require.NoError(t, err)
	assert.Equal(t, "arpu_change_pct", res.Columns[len(res.Columns)-1].Name)
	assert.Equal(t, []string{"usd", "55", "50", "10"}, res.Rows[0])
}

func TestRunReport_CurrencyBecomesFilter(t *testing.T) {
	repo := &testutil.InMemoryReportsRepo{On: true}
	_, err := reportsSvc(repo).RunReport(billingCtx(), "invoice_total", &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-09-01..2026-10-01", Currency: "usd"})
	require.NoError(t, err)
	require.Len(t, repo.Last.Filters, 1)
	assert.Equal(t, "currency", repo.Last.Filters[0].Field)
	assert.Equal(t, []string{"usd"}, repo.Last.Filters[0].Value)
}

func TestRunReport_OmittedGrainUsesFirstCatalogGrain(t *testing.T) {
	for key, want := range map[string]types.Grain{"arpu": types.GrainMonth, "days_to_pay": types.GrainWeek} {
		repo := &testutil.InMemoryReportsRepo{On: true}
		_, err := reportsSvc(repo).RunReport(billingCtx(), key, &dto.ReportQueryRequest{Shape: "timeseries", Range: "2026-09-01..2026-10-01"})
		require.NoError(t, err, key)
		assert.Equal(t, want, repo.Last.Time.Grain, key)
	}
}

func TestRunReport_DoesNotMutateRequest(t *testing.T) {
	req := &dto.ReportQueryRequest{Shape: "timeseries", Range: "2026-09-01..2026-10-01"}
	_, err := reportsSvc(&testutil.InMemoryReportsRepo{On: true}).RunReport(billingCtx(), "arpu", req)
	require.NoError(t, err)
	assert.Empty(t, req.Grain)

	req = &dto.ReportQueryRequest{Shape: "breakdown", Range: "2026-09-01..2026-09-08"}
	_, err = reportsSvc(&testutil.InMemoryReportsRepo{On: true}).RunReport(billingCtx(), "events_volume", req)
	require.NoError(t, err)
	assert.Empty(t, req.Dimensions)
}

func TestRunReport_CurrencyFilterOnCustomReports(t *testing.T) {
	for _, key := range []string{"net_billing", "active_customers"} {
		repo := &testutil.InMemoryReportsRepo{On: true}
		_, err := reportsSvc(repo).RunReport(billingCtx(), key, &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-09-01..2026-10-01", Currency: "usd"})
		require.NoError(t, err, key)
		require.Len(t, repo.Last.Filters, 1, key)
		assert.Equal(t, "currency", repo.Last.Filters[0].Field, key)
		assert.Equal(t, []string{"usd"}, repo.Last.Filters[0].Value, key)
	}
}

func TestRunReport_NoCompareNoMetaPrev(t *testing.T) {
	repo := &testutil.InMemoryReportsRepo{On: true, Columns: reportCols("currency", "invoice_total"), Rows: [][]string{{"usd", "1"}}}
	res, err := reportsSvc(repo).RunReport(billingCtx(), "invoice_total", &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-09-01..2026-10-01"})
	require.NoError(t, err)
	assert.Empty(t, res.Meta.PrevFrom)
	assert.Len(t, res.Columns, 2)
}

func TestRunReport_ValidationRules(t *testing.T) {
	const rng = "2026-09-01..2026-10-01"
	cols := append(reportCols("customer_id", "currency", "invoice_total"), analytics.ReportColumn{Name: "invoice_total_prev", Type: types.ColumnTypeDecimal, Role: types.ColumnRoleMetric})
	svc := reportsSvc(&testutil.InMemoryReportsRepo{On: true, Max: 100, Columns: cols})
	cases := map[string]*dto.ReportQueryRequest{
		"negative limit":      {Shape: "breakdown", Range: rng, Limit: -1},
		"limit over max":      {Shape: "breakdown", Range: rng, Limit: 101},
		"sort on scalar":      {Shape: "scalar", Range: rng, Sort: []dto.ReportSort{{Field: "invoice_total", Dir: "asc"}}},
		"sort bad dir":        {Shape: "breakdown", Range: rng, Sort: []dto.ReportSort{{Field: "invoice_total", Dir: "up"}}},
		"sort bad field":      {Shape: "breakdown", Range: rng, Sort: []dto.ReportSort{{Field: "tenant_id", Dir: "asc"}}},
		"sort prev w/o cmp":   {Shape: "breakdown", Range: rng, Sort: []dto.ReportSort{{Field: "invoice_total_prev", Dir: "asc"}}},
		"sort change_pct":     {Shape: "breakdown", Range: rng, Compare: "previous_period", Sort: []dto.ReportSort{{Field: "invoice_total_change_pct", Dir: "asc"}}},
		"grain on scalar":     {Shape: "scalar", Range: rng, Grain: "day"},
		"grain on breakdown":  {Shape: "breakdown", Range: rng, Grain: "day"},
		"eq two values":       {Shape: "scalar", Range: rng, Filters: []dto.ReportFilter{{Field: "customer_id", Op: "eq", Value: []string{"a", "b"}}}},
		"eq no values":        {Shape: "scalar", Range: rng, Filters: []dto.ReportFilter{{Field: "customer_id", Op: "eq"}}},
		"in no values":        {Shape: "scalar", Range: rng, Filters: []dto.ReportFilter{{Field: "customer_id", Op: "in"}}},
		"bad op":              {Shape: "scalar", Range: rng, Filters: []dto.ReportFilter{{Field: "customer_id", Op: "gt", Value: []string{"a"}}}},
		"limit on scalar":     {Shape: "scalar", Range: rng, Limit: 5},
		"limit on timeseries": {Shape: "timeseries", Range: rng, Limit: 5},
		"filter field bad":    {Shape: "scalar", Range: rng, Filters: []dto.ReportFilter{{Field: "tenant_id", Op: "eq", Value: []string{"a"}}}},
	}
	for name, req := range cases {
		_, err := svc.RunReport(billingCtx(), "invoice_total", req)
		require.Error(t, err, name)
		assert.True(t, ierr.IsValidation(err), name)
	}

	ok := []*dto.ReportQueryRequest{
		{Shape: "breakdown", Dimensions: []string{"customer_id"}, Range: rng, Limit: 100, Sort: []dto.ReportSort{{Field: "invoice_total", Dir: "desc"}}},
		{Shape: "breakdown", Dimensions: []string{"customer_id"}, Range: rng, Compare: "previous_period", Sort: []dto.ReportSort{{Field: "invoice_total_prev", Dir: "asc"}}},
		{Shape: "scalar", Range: rng, Filters: []dto.ReportFilter{{Field: "customer_id", Op: "in", Value: []string{"a", "b"}}}},
	}
	for _, req := range ok {
		_, err := svc.RunReport(billingCtx(), "invoice_total", req)
		require.NoError(t, err, "%+v", req)
	}
}

func runEventsVolume(t *testing.T, repo *testutil.InMemoryReportsRepo, req *dto.ReportQueryRequest) (*dto.AnalyticsQueryResult, error) {
	req.Range = "2026-09-01..2026-09-08"
	return reportsSvc(repo).RunReport(billingCtx(), "events_volume", req)
}

func TestRunReport_EventsVolumeResolvedView(t *testing.T) {
	cases := []struct {
		req  *dto.ReportQueryRequest
		dims []string
		cols []string
		row  []string
	}{
		{&dto.ReportQueryRequest{Shape: "timeseries", Grain: "day"}, nil, []string{"bucket", "events_volume"}, []string{"2026-09-01T00:00:00Z", "7"}},
		{&dto.ReportQueryRequest{Shape: "timeseries", Grain: "day", Dimensions: []string{"meter_id"}}, []string{"meter_id"}, []string{"bucket", "meter_id", "events_volume"}, []string{"2026-09-01T00:00:00Z", "m1", "7"}},
		{&dto.ReportQueryRequest{Shape: "breakdown", Dimensions: []string{"meter_id"}}, []string{"meter_id"}, []string{"meter_id", "events_volume"}, []string{"m1", "7"}},
		{&dto.ReportQueryRequest{Shape: "breakdown"}, []string{"meter_id"}, []string{"meter_id", "events_volume"}, []string{"m1", "7"}},
	}
	for _, c := range cases {
		repo := &testutil.InMemoryReportsRepo{On: true, Columns: reportCols(c.cols...), Rows: [][]string{c.row}}
		res, err := runEventsVolume(t, repo, c.req)
		require.NoError(t, err, c.req.Shape)
		names := []string{}
		for _, col := range res.Columns {
			names = append(names, col.Name)
		}
		assert.Equal(t, c.cols, names, c.req.Shape)
		assert.Equal(t, [][]string{c.row}, res.Rows)
		assert.Equal(t, []types.Metric{types.MetricEventsVolume}, repo.Last.Metrics)
		assert.Equal(t, types.Shape(c.req.Shape), repo.Last.Shape)
		assert.Equal(t, c.dims, repo.Last.Dimensions, c.req.Shape)
	}
}

func TestRunReport_EventsVolumeRejectsCompareAndCurrency(t *testing.T) {
	for _, req := range []*dto.ReportQueryRequest{
		{Shape: "timeseries", Grain: "day", Compare: "previous_period"},
		{Shape: "timeseries", Grain: "day", Currency: "usd"},
		{Shape: "timeseries", Grain: "day", Filters: []dto.ReportFilter{{Field: "currency", Op: "eq", Value: []string{"usd"}}}},
		{Shape: "scalar"},
	} {
		_, err := runEventsVolume(t, &testutil.InMemoryReportsRepo{On: true}, req)
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err), "%+v", req)
	}
}

func TestRunReport_EventsVolumeMeterFilterIsParams(t *testing.T) {
	repo := &testutil.InMemoryReportsRepo{On: true}
	_, err := runEventsVolume(t, repo, &dto.ReportQueryRequest{
		Shape: "timeseries", Grain: "day",
		Filters: []dto.ReportFilter{{Field: "meter_id", Op: "in", Value: []string{"m1", "m2' OR 1=1"}}},
	})
	require.NoError(t, err)
	require.Len(t, repo.Last.Filters, 1)
	assert.Equal(t, "meter_id", repo.Last.Filters[0].Field)
	assert.Equal(t, []string{"m1", "m2' OR 1=1"}, repo.Last.Filters[0].Value)
}

func TestListReports_MaxRangeDaysOnlyEventsVolume(t *testing.T) {
	res, err := reportsSvc(&testutil.InMemoryReportsRepo{On: true}).ListReports(billingCtx())
	require.NoError(t, err)
	for _, it := range res.Items {
		b, err := json.Marshal(it)
		require.NoError(t, err)
		m := map[string]any{}
		require.NoError(t, json.Unmarshal(b, &m))
		if it.Key == "events_volume" {
			assert.EqualValues(t, 7, m["max_range_days"])
		} else {
			assert.NotContains(t, m, "max_range_days", it.Key)
		}
	}
}

func TestRunReport_EventsVolumeMaxRange(t *testing.T) {
	svc := reportsSvc(&testutil.InMemoryReportsRepo{On: true})

	_, err := svc.RunReport(billingCtx(), "events_volume", &dto.ReportQueryRequest{Shape: "timeseries", Range: "2026-09-01..2026-09-09"})
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err))
	assert.Contains(t, cerrors.FlattenHints(err), "Choose a range of 7 days or less")

	for _, rng := range []string{"2026-09-01..2026-09-08", "last_7_days"} {
		_, err = svc.RunReport(billingCtx(), "events_volume", &dto.ReportQueryRequest{Shape: "timeseries", Range: rng})
		require.NoError(t, err, rng)
	}

	_, err = svc.RunReport(billingCtx(), "invoice_total", &dto.ReportQueryRequest{Shape: "scalar", Range: "2026-01-01..2026-09-09"})
	require.NoError(t, err)
}

func TestExecuteView_EventsVolumeMaxRangeApplies(t *testing.T) {
	svc := reportsSvc(&testutil.InMemoryReportsRepo{On: true})
	def := func(rng string) *analytics.ViewDefinition {
		return &analytics.ViewDefinition{
			Family:  types.FamilyBilling,
			Shape:   types.ShapeTimeseries,
			Metrics: []types.Metric{types.MetricEventsVolume},
			Time:    analytics.TimeSpecRaw{Range: rng, Grain: types.GrainDay},
		}
	}

	_, err := svc.ExecuteView(billingCtx(), def("last_30_days"), nil)
	require.Error(t, err)
	assert.True(t, ierr.IsValidation(err))
	assert.Contains(t, cerrors.FlattenHints(err), "Choose a range of 7 days or less")

	_, err = svc.ExecuteView(billingCtx(), def("last_7_days"), nil)
	require.NoError(t, err)
}

func TestResolveReport_BreakdownDefaultsFirstDimension(t *testing.T) {
	svc := reportsSvc(&testutil.InMemoryReportsRepo{On: true}).(*analyticsService)
	rng := "2026-09-01..2026-09-08"
	tests := map[string]string{
		"receivables_aging": "aging_bucket",
		"checkout_sessions": "checkout_outcome",
		"payments":          "payment_status_group",
		"payment_volume":    "payment_status_group",
		"payment_failures":  "failure_reason",
		"events_volume":     "meter_id",
	}
	for key, dim := range tests {
		t.Run(key, func(t *testing.T) {
			rv, _, err := svc.resolveReport(key, &dto.ReportQueryRequest{Shape: "breakdown", Range: rng})
			require.NoError(t, err)
			assert.Equal(t, []string{dim}, rv.Dimensions)
		})
	}
}
