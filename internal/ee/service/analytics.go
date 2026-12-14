package service

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

type AnalyticsService interface {
	ExecuteView(ctx context.Context, def *analytics.ViewDefinition, vars map[string][]string) (*dto.AnalyticsQueryResult, error)
	CreateView(ctx context.Context, v *analytics.View) error
	QueryView(ctx context.Context, id string, vars map[string][]string) (*dto.AnalyticsQueryResult, error)
	ListReports(ctx context.Context) (*dto.ReportCatalogResponse, error)
	RunReport(ctx context.Context, key string, req *dto.ReportQueryRequest) (*dto.AnalyticsQueryResult, error)
	ListViews(ctx context.Context, family types.Family) ([]*analytics.View, error)
	GetView(ctx context.Context, id string) (*analytics.View, error)
	UpdateView(ctx context.Context, v *analytics.View) error
	DeleteView(ctx context.Context, id string) error
	ValidateReportSource(ctx context.Context, key string, params *types.ReportParams, windowDays int) error
	ValidateViewSource(ctx context.Context, viewID string, windowDays int) (types.Grain, error)
	RunReportForExport(ctx context.Context, key string, params *types.ReportParams, rng string) (*dto.AnalyticsQueryResult, error)
	RunViewForExport(ctx context.Context, viewID, rng string) (*dto.AnalyticsQueryResult, time.Time, error)
	ReportColumnsForExport(ctx context.Context, key string, params *types.ReportParams, rng string) ([]string, error)
}

type analyticsService struct {
	ServiceParams
	views      analytics.Repository
	meterUsage MeterUsageService
}

func NewAnalyticsService(params ServiceParams) AnalyticsService {
	return &analyticsService{
		ServiceParams: params,
		views:         params.AnalyticsViewRepo,
		meterUsage:    NewMeterUsageService(params),
	}
}

func (s *analyticsService) ExecuteView(ctx context.Context, def *analytics.ViewDefinition, vars map[string][]string) (*dto.AnalyticsQueryResult, error) {
	if def != nil && def.Family == types.FamilyReport {
		return nil, errReportFamilyViaViews()
	}
	rv, err := analytics.ResolveVariables(def, vars)
	if err != nil {
		return nil, err
	}
	if rv.Family == types.FamilyBilling {
		return s.executeBilling(ctx, rv)
	}
	return s.executeUsage(ctx, rv)
}

func (s *analyticsService) executeUsage(ctx context.Context, rv *analytics.ResolvedView) (*dto.AnalyticsQueryResult, error) {
	if err := analytics.ValidateDimensions(rv.Dimensions); err != nil {
		return nil, err
	}

	// keep meters distinguishable
	if !slices.Contains(rv.Dimensions, "meter_id") {
		dims := make([]string, len(rv.Dimensions), len(rv.Dimensions)+1)
		copy(dims, rv.Dimensions)
		rv.Dimensions = append(dims, "meter_id")
	}

	switch rv.Shape {
	case types.ShapeBreakdown:
		return s.executeBreakdown(ctx, rv)
	case types.ShapeTimeseries:
		return s.executeTimeseries(ctx, rv)
	default:
		return nil, ierr.NewErrorf("unsupported shape %q", rv.Shape).Mark(ierr.ErrValidation)
	}
}

func (s *analyticsService) executeBilling(ctx context.Context, rv *analytics.ResolvedView) (*dto.AnalyticsQueryResult, error) {
	if err := s.requireReports(); err != nil {
		return nil, err
	}
	if len(rv.Metrics) == 1 {
		if bm, ok := analytics.LookupBillingMetric(rv.Metrics[0]); ok {
			days := int(math.Ceil(rv.Time.To.Sub(rv.Time.From).Hours() / 24))
			if err := analytics.CheckRangeDays(bm.MaxRangeDays, days); err != nil {
				return nil, err
			}
		}
	}
	out, err := s.ReportsRepo.RunReport(ctx, rv, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		if s.Logger != nil {
			s.Logger.Error(ctx, "billing analytics execution failed", "error", err)
		}
		return nil, err
	}
	rows := out.Rows
	if rows == nil {
		rows = [][]string{}
	}

	res := dto.AnalyticsQueryResult{Rows: rows, Meta: dto.AnalyticsQueryMeta{QuerySource: "billing"}}
	res.Meta.From = rv.Time.From.UTC().Format(time.RFC3339)
	res.Meta.To = rv.Time.To.UTC().Format(time.RFC3339)
	if rv.Compare != "" {
		pf, pt, _, err := analytics.PreviousWindow(rv.Time.From, rv.Time.To, rv.Compare)
		if err != nil {
			return nil, err
		}
		res.Meta.PrevFrom = pf.UTC().Format(time.RFC3339)
		res.Meta.PrevTo = pt.UTC().Format(time.RFC3339)
	}
	for _, c := range out.Columns {
		res.Columns = append(res.Columns, dto.NewAnalyticsColumn(c.Name, c.Type, c.Role, ""))
	}
	if rv.Shape == types.ShapeBreakdown {
		if err := sortBreakdownRows(&res, rv.Sort); err != nil {
			return nil, err
		}
		truncateRows(&res, rv.Limit)
	}
	return &res, nil
}

// executeBreakdown translates + executes a breakdown view through
// MeterUsageService.GetDetailedAnalytics, which (for admin-style queries with
// no external_customer_id) resolves each meter's own aggregation type via
// getDetailedAnalyticsWithoutSubscriptionContext. Dimensions are optional —
// an empty GroupBy yields one row per meter.
func (s *analyticsService) executeBreakdown(ctx context.Context, rv *analytics.ResolvedView) (*dto.AnalyticsQueryResult, error) {
	params, err := translateBreakdown(ctx, rv)
	if err != nil {
		return nil, err
	}

	resp, err := s.meterUsage.GetDetailedAnalytics(ctx, params)
	if err != nil {
		s.Logger.Error(ctx, "analytics breakdown execution failed", "error", err)
		return nil, err
	}

	res := shapeBreakdown(resp.Items, rv.Dimensions, rv.Metrics)
	if err := sortBreakdownRows(&res, rv.Sort); err != nil {
		return nil, err
	}
	truncateRows(&res, rv.Limit)
	return &res, nil
}

// executeTimeseries translates + executes a timeseries view through the same
// MeterUsageService.GetDetailedAnalytics engine as breakdown (unlike the
// earlier Phase-1 cut, which called MeterUsageRepo.GetUsage directly and
// required exactly one meter with no dimensions). Dimensions act as a
// split-by; multiple meters are allowed since the engine derives each
// meter's real aggregation type on its own.
func (s *analyticsService) executeTimeseries(ctx context.Context, rv *analytics.ResolvedView) (*dto.AnalyticsQueryResult, error) {
	params, err := translateTimeseries(ctx, rv)
	if err != nil {
		return nil, err
	}

	resp, err := s.meterUsage.GetDetailedAnalytics(ctx, params)
	if err != nil {
		s.Logger.Error(ctx, "analytics timeseries execution failed", "error", err)
		return nil, err
	}

	// Sort/Limit are rejected upfront for timeseries (ViewDefinition.Validate),
	// so rows here stay in their per-bucket time order. Series-level ranking
	// (top-N-series) is a future enhancement.
	res := shapeTimeseries(resp.Items, rv.Dimensions, rv.Metrics)
	return &res, nil
}

func trimViewName(v *analytics.View) error {
	v.Name = strings.TrimSpace(v.Name)
	if v.Name == "" {
		return ierr.NewError("name is required").Mark(ierr.ErrValidation)
	}
	return nil
}

func (s *analyticsService) CreateView(ctx context.Context, v *analytics.View) error {
	if v == nil {
		return ierr.NewError("view is required").Mark(ierr.ErrValidation)
	}
	if v.Definition == nil {
		return ierr.NewError("view definition is required").Mark(ierr.ErrValidation)
	}
	if err := trimViewName(v); err != nil {
		return err
	}
	if err := s.validateDefinition(v.Definition); err != nil {
		return err
	}
	if v.ID == "" {
		v.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ANALYTICS_VIEW)
	}
	if v.Version == 0 {
		v.Version = 1
	}
	if err := s.views.Create(ctx, v); err != nil {
		s.Logger.Error(ctx, "failed to create analytics view", "error", err, "view_id", v.ID)
		return err
	}
	return nil
}

func (s *analyticsService) QueryView(ctx context.Context, id string, vars map[string][]string) (*dto.AnalyticsQueryResult, error) {
	v, err := s.views.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.ExecuteView(ctx, v.Definition, vars)
}

func errReportFamilyViaViews() error {
	return ierr.NewError("custom reports run through the reports endpoint").
		WithHint("POST /analytics/reports/{key}/query with the saved settings").
		Mark(ierr.ErrValidation)
}

func (s *analyticsService) validateDefinition(def *analytics.ViewDefinition) error {
	if def.Family == types.FamilyReport {
		if err := s.requireReports(); err != nil {
			return err
		}
		return def.ValidateReport(s.ReportsRepo.MaxRows())
	}
	return def.Validate()
}

func (s *analyticsService) ListViews(ctx context.Context, family types.Family) ([]*analytics.View, error) {
	all, err := s.views.List(ctx)
	if err != nil {
		return nil, err
	}
	if family == "" {
		return all, nil
	}
	out := make([]*analytics.View, 0, len(all))
	for _, v := range all {
		if v.Definition == nil {
			continue
		}
		vf := v.Definition.Family
		if vf == "" {
			vf = types.FamilyUsage
		}
		if vf == family {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *analyticsService) GetView(ctx context.Context, id string) (*analytics.View, error) {
	return s.views.Get(ctx, id)
}

func (s *analyticsService) UpdateView(ctx context.Context, v *analytics.View) error {
	if v == nil || v.Definition == nil {
		return ierr.NewError("view definition is required").Mark(ierr.ErrValidation)
	}
	if err := trimViewName(v); err != nil {
		return err
	}
	cur, err := s.views.Get(ctx, v.ID)
	if err != nil {
		return err
	}
	if cur.Definition == nil || cur.Definition.Family != v.Definition.Family {
		return ierr.NewError("view family cannot change").
			WithHint("Create a new view instead").
			Mark(ierr.ErrValidation)
	}
	if err := s.validateDefinition(v.Definition); err != nil {
		return err
	}
	if err := s.checkViewExports(ctx, v); err != nil {
		return err
	}
	v.Version = cur.Version + 1
	if err := s.views.Update(ctx, v); err != nil {
		return err
	}
	updated, err := s.views.Get(ctx, v.ID)
	if err != nil {
		return err
	}
	*v = *updated
	return nil
}

func (s *analyticsService) DeleteView(ctx context.Context, id string) error {
	tasks, err := s.exportsUsingView(ctx, id)
	if err != nil {
		return err
	}
	if len(tasks) > 0 {
		return ierr.NewErrorf("view is used by %d scheduled exports", len(tasks)).
			WithHint("Delete the scheduled exports that use this view first").
			WithReportableDetails(map[string]interface{}{"scheduled_task_ids": taskIDs(tasks)}).
			Mark(ierr.ErrInvalidOperation)
	}
	return s.views.Delete(ctx, id)
}

// exportsUsingView lists published exports reading the view.
func (s *analyticsService) exportsUsingView(ctx context.Context, viewID string) ([]*scheduledtask.ScheduledTask, error) {
	if s.ScheduledTaskRepo == nil {
		return nil, nil
	}
	tasks, err := s.ScheduledTaskRepo.List(ctx, &scheduledtask.ListFilters{EntityType: types.ScheduledTaskEntityTypeAnalyticsView})
	if err != nil {
		return nil, err
	}
	// ponytail: in-memory view filter, add repo filter if large
	var using []*scheduledtask.ScheduledTask
	for _, t := range tasks {
		if t.SourceConfig != nil && t.SourceConfig.ViewID == viewID {
			using = append(using, t)
		}
	}
	return using, nil
}

// checkViewExports rejects edits that break exports.
func (s *analyticsService) checkViewExports(ctx context.Context, v *analytics.View) error {
	tasks, err := s.exportsUsingView(ctx, v.ID)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		grain, err := s.validateViewDefinition(v.Definition, intervalWindowDays(t.Interval))
		if err == nil {
			err = checkGrain(grain, t.Interval)
		}
		if err != nil {
			return ierr.WithError(err).
				WithHintf("This change breaks scheduled export %s", t.ID).
				WithReportableDetails(map[string]interface{}{"scheduled_task_id": t.ID}).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

func taskIDs(tasks []*scheduledtask.ScheduledTask) []string {
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	return ids
}

// translateDimensions applies translateDimension to every dim, preserving
// order and length so the shaper can still render columns using the view's
// ORIGINAL dimension names (see dimensionValue).
func translateDimensions(dims []string) []string {
	if len(dims) == 0 {
		return nil
	}
	out := make([]string, len(dims))
	for i, d := range dims {
		switch d {
		case "customer_id":
			out[i] = "external_customer_id"
		default:
			out[i] = d
		}
	}
	return out
}

// validateFilterOp rejects any Filter.Op the engine cannot execute. The
// property/structural filter handling below only supports equality and
// set-membership: eq (including multi-valued eq) and in both map onto the
// same IN-style handling. Anything else (gt/lt/contains/...) fails loud
// rather than being silently treated as IN.
func validateFilterOp(op types.FilterOperatorType) error {
	switch op {
	case types.EQUAL, types.IN:
		return nil
	default:
		return ierr.NewErrorf("operator %q is not supported in this version", op).
			WithHint("filter operator must be one of: eq, in").
			Mark(ierr.ErrValidation)
	}
}

// applyAnalyticsFilters splits a ResolvedView's filters into the typed slices
// the meter_usage params expect (meter_id/customer_id/source);
// anything else is treated as a property filter
func applyAnalyticsFilters(filters []*analytics.Filter, meterIDs, customerIDs, sources *[]string, propertyFilters map[string][]string) error {
	for _, f := range filters {
		if f == nil {
			continue
		}
		if err := validateFilterOp(f.Op); err != nil {
			return err
		}
		switch f.Field {
		case "meter_id":
			*meterIDs = append(*meterIDs, f.Value...)
		case "customer_id", "external_customer_id":
			*customerIDs = append(*customerIDs, f.Value...)
		case "source":
			*sources = append(*sources, f.Value...)
		default:
			key := strings.TrimPrefix(f.Field, "properties.")
			propertyFilters[key] = append(propertyFilters[key], f.Value...)
		}
	}
	return nil
}

// sortBreakdownRows sorts a breakdown result's rows in place per the view's
// sort spec(s), applied in order as successive tie-breakers. Each
// SortSpec.Field must name an output column (a dimension or a metric); an
// unknown field fails loud instead of silently no-op'ing. Decimal (metric)
// columns compare numerically; everything else compares lexically. An empty
// Dir defaults to asc.
func sortBreakdownRows(res *dto.AnalyticsQueryResult, sortSpecs []*analytics.SortSpec) error {
	if res == nil || len(sortSpecs) == 0 {
		return nil
	}
	colIdx := make(map[string]int, len(res.Columns))
	colType := make(map[string]types.ColumnType, len(res.Columns))
	for i, c := range res.Columns {
		colIdx[c.Name] = i
		colType[c.Name] = c.Type
	}
	specs := make([]*analytics.SortSpec, 0, len(sortSpecs))
	for _, s := range sortSpecs {
		if s == nil {
			continue
		}
		if _, ok := colIdx[s.Field]; !ok {
			return ierr.NewErrorf("sort field %q does not match any output column", s.Field).
				WithHint("sort field must reference a dimension or metric column of the result").
				Mark(ierr.ErrValidation)
		}
		specs = append(specs, s)
	}
	sort.SliceStable(res.Rows, func(i, j int) bool {
		for _, s := range specs {
			idx := colIdx[s.Field]
			cmp := compareCells(res.Rows[i][idx], res.Rows[j][idx], colType[s.Field])
			if cmp == 0 {
				continue
			}
			if s.Dir == types.SortDirectionDesc {
				return cmp > 0
			}
			return cmp < 0
		}
		return false
	})
	return nil
}

// compareCells compares two row cells for sortBreakdownRows: decimal
// (metric) columns compare numerically by parsing the cell, everything else
// compares lexically.
func compareCells(a, b string, colType types.ColumnType) int {
	if colType == types.ColumnTypeDecimal {
		da, errA := decimal.NewFromString(a)
		db, errB := decimal.NewFromString(b)
		if errA == nil && errB == nil {
			return da.Cmp(db)
		}
	}
	return strings.Compare(a, b)
}

// truncateRows applies a breakdown view's row limit in place. limit<=0 means
// unbounded (no-op).
func truncateRows(res *dto.AnalyticsQueryResult, limit int) {
	if res == nil || limit <= 0 || limit >= len(res.Rows) {
		return
	}
	res.Rows = res.Rows[:limit]
}

// translateBreakdown maps a resolved analytics view onto the shared detailed
// meter_usage analytics params and calls MeterUsageService.GetDetailedAnalytics.
func translateBreakdown(ctx context.Context, rv *analytics.ResolvedView) (*events.MeterUsageDetailedAnalyticsParams, error) {
	if rv == nil {
		return nil, ierr.NewError("resolved view is required").Mark(ierr.ErrValidation)
	}

	p := &events.MeterUsageDetailedAnalyticsParams{
		TenantID:        types.GetTenantID(ctx),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		StartTime:       rv.Time.From,
		EndTime:         rv.Time.To,
		GroupBy:         translateDimensions(rv.Dimensions),
		PropertyFilters: map[string][]string{},
		UseFinal:        true,
	}
	if err := applyAnalyticsFilters(rv.Filters, &p.MeterIDs, &p.ExternalCustomerIDs, &p.Sources, p.PropertyFilters); err != nil {
		return nil, err
	}
	return p, nil
}

// translateTimeseries maps a resolved analytics view onto the shared detailed
// meter_usage analytics params and calls MeterUsageService.GetDetailedAnalytics.
// WindowSize is derived from the view's time.grain so the response carries per-bucket Points.
func translateTimeseries(ctx context.Context, rv *analytics.ResolvedView) (*events.MeterUsageDetailedAnalyticsParams, error) {
	if rv == nil {
		return nil, ierr.NewError("resolved view is required").Mark(ierr.ErrValidation)
	}

	p := &events.MeterUsageDetailedAnalyticsParams{
		TenantID:        types.GetTenantID(ctx),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		StartTime:       rv.Time.From,
		EndTime:         rv.Time.To,
		WindowSize:      rv.Time.Grain.ToWindowSize(),
		GroupBy:         translateDimensions(rv.Dimensions),
		PropertyFilters: map[string][]string{},
		UseFinal:        true,
	}
	if err := applyAnalyticsFilters(rv.Filters, &p.MeterIDs, &p.ExternalCustomerIDs, &p.Sources, p.PropertyFilters); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *analyticsService) requireReports() error {
	if s.ReportsRepo == nil || !s.ReportsRepo.Enabled() {
		return ierr.NewError("financial reports are not enabled").
			WithHint("Financial reports are not configured for this deployment").
			Mark(ierr.ErrPermissionDenied)
	}
	return nil
}

func (s *analyticsService) ListReports(_ context.Context) (*dto.ReportCatalogResponse, error) {
	if err := s.requireReports(); err != nil {
		return nil, err
	}
	out := &dto.ReportCatalogResponse{Items: []*dto.ReportCatalogEntry{}}
	for _, e := range analytics.ReportCatalog() {
		item := &dto.ReportCatalogEntry{
			Key:             string(e.Key),
			Name:            e.Name,
			Description:     e.Description,
			Category:        e.Category,
			Kind:            e.Kind,
			ValueType:       e.ValueType,
			Improvement:     e.Improvement,
			DefaultShape:    string(e.DefaultShape),
			SupportsCompare: e.SupportsCompare,
			VariantOf:       string(e.VariantOf),
			VariantLabel:    e.VariantLabel,
			MaxRangeDays:    e.MaxRangeDays,
			Shapes:          []string{},
			Dimensions:      []dto.ReportDimension{},
			Grains:          []string{},
		}
		for _, sh := range e.Shapes {
			item.Shapes = append(item.Shapes, string(sh))
		}
		for _, d := range e.Dimensions {
			item.Dimensions = append(item.Dimensions, dto.ReportDimension{Key: d.Key, Label: d.Label})
		}
		for _, g := range e.Grains {
			item.Grains = append(item.Grains, string(g))
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (s *analyticsService) RunReport(ctx context.Context, key string, req *dto.ReportQueryRequest) (*dto.AnalyticsQueryResult, error) {
	rv, entry, err := s.resolveReport(key, req)
	if err != nil {
		return nil, err
	}
	res, err := s.executeBilling(ctx, rv)
	if err != nil {
		return nil, err
	}
	if req.Compare != "" {
		addChangePct(res, string(entry.Key))
	}
	return res, nil
}

// reportColumns returns run columns without querying.
func (s *analyticsService) reportColumns(ctx context.Context, key string, req *dto.ReportQueryRequest) ([]string, error) {
	rv, entry, err := s.resolveReport(key, req)
	if err != nil {
		return nil, err
	}
	cols, err := s.ReportsRepo.ReportColumns(rv, types.GetTenantID(ctx), types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, err
	}
	names := lo.Map(cols, func(c analytics.ReportColumn, _ int) string { return c.Name })
	if req.Compare != "" {
		if cur, prev := changePctIndexes(names, string(entry.Key)); cur >= 0 && prev >= 0 {
			names = append(names, string(entry.Key)+"_change_pct")
		}
	}
	return names, nil
}

func (s *analyticsService) resolveReport(key string, req *dto.ReportQueryRequest) (*analytics.ResolvedView, *analytics.ReportCatalogEntry, error) {
	if err := s.requireReports(); err != nil {
		return nil, nil, err
	}
	entry, err := req.ValidateForReport(key, s.ReportsRepo.MaxRows())
	if err != nil {
		return nil, nil, err
	}

	grain, dims := req.Grain, req.Dimensions
	if req.Shape == string(types.ShapeTimeseries) && grain == "" && len(entry.Grains) > 0 {
		grain = string(entry.Grains[0])
	}
	if req.Shape == string(types.ShapeBreakdown) && len(dims) == 0 {
		if len(entry.Dimensions) == 0 {
			return nil, nil, ierr.NewError("breakdown needs a dimension").
				WithHint("This report has no dimensions to break down by").
				Mark(ierr.ErrValidation)
		}
		dims = []string{entry.Dimensions[0].Key}
	}

	def := analytics.ViewDefinition{
		Family:     types.FamilyBilling,
		Shape:      types.Shape(req.Shape),
		Metrics:    []types.Metric{entry.Key},
		Dimensions: dims,
		Time:       analytics.TimeSpecRaw{Range: req.Range, Grain: types.Grain(grain)},
		Limit:      req.Limit,
	}
	for _, f := range req.Filters {
		def.Filters = append(def.Filters, &analytics.Filter{Field: f.Field, Op: types.FilterOperatorType(f.Op), Value: f.Value})
	}
	if req.Currency != "" {
		def.Filters = append(def.Filters, &analytics.Filter{Field: "currency", Op: types.EQUAL, Value: []string{req.Currency}})
	}
	for _, so := range req.Sort {
		def.Sort = append(def.Sort, &analytics.SortSpec{Field: so.Field, Dir: types.SortDirection(so.Dir)})
	}

	rv, err := analytics.ResolveVariables(&def, nil)
	if err != nil {
		return nil, nil, err
	}
	rv.Compare = req.Compare
	rv.Offset = req.Offset
	return rv, entry, nil
}

func changePctIndexes(names []string, key string) (cur, prev int) {
	cur, prev = -1, -1
	for i, n := range names {
		switch n {
		case key:
			cur = i
		case key + "_prev":
			prev = i
		}
	}
	return cur, prev
}

func addChangePct(res *dto.AnalyticsQueryResult, key string) {
	names := lo.Map(res.Columns, func(c *dto.AnalyticsColumn, _ int) string { return c.Name })
	cur, prev := changePctIndexes(names, key)
	if cur < 0 || prev < 0 {
		return
	}
	res.Columns = append(res.Columns, dto.NewAnalyticsColumn(key+"_change_pct", types.ColumnTypeDecimal, types.ColumnRoleMetric, ""))
	for i, row := range res.Rows {
		pct := ""
		c, cerr := decimal.NewFromString(row[cur])
		p, perr := decimal.NewFromString(row[prev])
		if cerr == nil && perr == nil && !p.IsZero() {
			pct = c.Sub(p).Div(p).Mul(decimal.NewFromInt(100)).Round(1).String()
		}
		res.Rows[i] = append(row, pct)
	}
}

func reportRequestFromParams(params *types.ReportParams, rng string) *dto.ReportQueryRequest {
	req := &dto.ReportQueryRequest{Range: rng}
	if params == nil {
		return req
	}
	req.Shape, req.Dimensions, req.Grain, req.Currency = params.Shape, params.Dimensions, params.Grain, params.Currency
	for _, f := range params.Filters {
		req.Filters = append(req.Filters, dto.ReportFilter{Field: f.Field, Op: f.Op, Value: f.Value})
	}
	return req
}

// ValidateReportSource checks params and the longest run window.
func (s *analyticsService) ValidateReportSource(_ context.Context, key string, params *types.ReportParams, windowDays int) error {
	if err := s.requireReports(); err != nil {
		return err
	}
	if _, ok := analytics.LookupReport(key); !ok {
		return ierr.NewErrorf("unknown report %q", key).
			WithHintf("report_key %q is not a known report", key).
			Mark(ierr.ErrValidation)
	}
	if _, err := reportRequestFromParams(params, "").ValidateForReport(key, s.ReportsRepo.MaxRows()); err != nil {
		return err
	}
	return analytics.CheckReportRange(key, windowDays)
}

// ValidateViewSource checks the view and returns its timeseries grain.
func (s *analyticsService) ValidateViewSource(ctx context.Context, viewID string, windowDays int) (types.Grain, error) {
	v, err := s.views.Get(ctx, viewID)
	if err != nil {
		return "", err
	}
	if v.Definition == nil {
		return "", ierr.NewError("view has no definition").
			WithHint("This view has no definition; edit or recreate the view").
			Mark(ierr.ErrValidation)
	}
	return s.validateViewDefinition(v.Definition, windowDays)
}

// validateViewDefinition checks one definition for export.
func (s *analyticsService) validateViewDefinition(saved *analytics.ViewDefinition, windowDays int) (types.Grain, error) {
	def := exportDefinition(*saved, analytics.FormatRange(time.Unix(0, 0), time.Unix(86400, 0)))
	if err := rejectUsageView(def); err != nil {
		return "", err
	}
	grain := viewGrain(def)
	if def.Family == types.FamilyReport {
		if err := s.requireReports(); err != nil {
			return "", err
		}
		if _, err := analytics.ResolveVariables(def, nil); err != nil {
			return "", err
		}
		return grain, analytics.CheckReportRange(string(def.Metrics[0]), windowDays)
	}
	rv, err := analytics.ResolveVariables(def, nil)
	if err != nil {
		return "", err
	}
	if rv.Family == types.FamilyBilling && len(rv.Metrics) == 1 {
		if bm, ok := analytics.LookupBillingMetric(rv.Metrics[0]); ok {
			return grain, analytics.CheckRangeDays(bm.MaxRangeDays, windowDays)
		}
	}
	return grain, nil
}

// Usage views need one customer to return rows.
func rejectUsageView(def *analytics.ViewDefinition) error {
	if def.Family != "" && def.Family != types.FamilyUsage {
		return nil
	}
	return ierr.NewError("usage views cannot be exported").
		WithHint("Usage views need a single customer and would export no rows; export a billing or report view instead").
		Mark(ierr.ErrValidation)
}

func viewGrain(def *analytics.ViewDefinition) types.Grain {
	if def.Shape != types.ShapeTimeseries {
		return ""
	}
	if def.Family != types.FamilyReport || len(def.Metrics) == 0 {
		return def.Time.Grain
	}
	return analytics.ReportGrain(string(def.Metrics[0]), def.Time.Grain)
}

// exportDefinition pins the range and drops its variable.
func exportDefinition(def analytics.ViewDefinition, rng string) *analytics.ViewDefinition {
	placeholder := def.Time.Range
	def.Time.Range = rng
	if !strings.HasPrefix(placeholder, "{{") || !strings.HasSuffix(placeholder, "}}") {
		return &def
	}
	for _, f := range def.Filters {
		if f != nil && slices.Contains(f.Value, placeholder) {
			return &def
		}
	}
	name := placeholder[2 : len(placeholder)-2]
	vars := make([]*analytics.Variable, 0, len(def.Variables))
	for _, va := range def.Variables {
		if va == nil || va.Name != name {
			vars = append(vars, va)
		}
	}
	def.Variables = vars
	return &def
}

func (s *analyticsService) RunReportForExport(ctx context.Context, key string, params *types.ReportParams, rng string) (*dto.AnalyticsQueryResult, error) {
	return s.RunReport(ctx, key, reportRequestFromParams(params, rng))
}

func (s *analyticsService) ReportColumnsForExport(ctx context.Context, key string, params *types.ReportParams, rng string) ([]string, error) {
	return s.reportColumns(ctx, key, reportRequestFromParams(params, rng))
}

func (s *analyticsService) RunViewForExport(ctx context.Context, viewID, rng string) (*dto.AnalyticsQueryResult, time.Time, error) {
	v, err := s.views.Get(ctx, viewID)
	if ierr.IsNotFound(err) {
		return nil, time.Time{}, fmt.Errorf("%w: %w", analytics.ErrViewDeleted, err)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if v.Definition == nil {
		return nil, time.Time{}, ierr.NewError("view has no definition").
			WithHint("This view has no definition; edit or recreate the view").
			Mark(ierr.ErrValidation)
	}
	def := exportDefinition(*v.Definition, rng)
	if err := rejectUsageView(def); err != nil {
		return nil, time.Time{}, err
	}

	if def.Family == types.FamilyReport {
		res, err := s.runReportView(ctx, def)
		return res, v.UpdatedAt, err
	}
	res, err := s.ExecuteView(ctx, def, nil)
	if err != nil {
		return nil, time.Time{}, err
	}
	return res, v.UpdatedAt, nil
}

func (s *analyticsService) runReportView(ctx context.Context, def *analytics.ViewDefinition) (*dto.AnalyticsQueryResult, error) {
	if len(def.Metrics) == 0 {
		return nil, ierr.NewError("report view has no report key").Mark(ierr.ErrValidation)
	}
	rv, err := analytics.ResolveVariables(def, nil)
	if err != nil {
		return nil, err
	}
	req := &dto.ReportQueryRequest{
		Shape: string(def.Shape), Dimensions: def.Dimensions, Range: def.Time.Range,
		Grain: string(def.Time.Grain), Currency: def.Currency, Compare: def.Compare, Limit: def.Limit,
	}
	for _, f := range rv.Filters {
		if f == nil {
			continue
		}
		if f.Op != types.EQUAL && f.Op != types.IN {
			return nil, ierr.NewErrorf("unsupported filter op %q", f.Op).Mark(ierr.ErrValidation)
		}
		req.Filters = append(req.Filters, dto.ReportFilter{Field: f.Field, Op: string(f.Op), Value: f.Value})
	}
	for _, so := range def.Sort {
		if so == nil {
			continue
		}
		req.Sort = append(req.Sort, dto.ReportSort{Field: so.Field, Dir: string(so.Dir)})
	}
	return s.RunReport(ctx, string(def.Metrics[0]), req)
}
