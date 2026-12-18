package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/domain/workflowexecution"
	ierr "github.com/flexprice/flexprice/internal/errors"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	arrReportDateLayout    = "2006-01-02"
	arrReportDefaultLimit  = 50
	arrReportMaxLimit      = 500
	arrReportMaxFilterIDs  = 500
	arrReportDefaultMonths = 12
	arrReportMaxMonths     = 36
	arrReportMaxWeeks      = 104
	arrReportMaxDays       = 366
)

var arrReportNow = clock.Now

// GetARRWaterfall resolves report readiness, validates defaults and date guards,
// queries ClickHouse via ReportsRepo, and hydrates customer/product names for paged items.
func (s *arrService) GetARRWaterfall(ctx context.Context, req *dto.ArrWaterfallRequest) (*dto.ArrWaterfallResponse, error) {
	enabled, err := NewSettingsService(s.ServiceParams).IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return nil, err
	}
	if !enabled || s.ReportsRepo == nil || !s.ReportsRepo.Enabled() {
		return &dto.ArrWaterfallResponse{
			Status: types.ARRWaterfallStatusDisabled,
			Totals: []dto.ArrWaterfallPeriodTotal{},
			Items:  []dto.ArrWaterfallItem{},
		}, nil
	}

	if req == nil {
		req = &dto.ArrWaterfallRequest{}
	}
	query, err := buildARRWaterfallQuery(req, arrReportNow())
	if err != nil {
		return nil, err
	}

	asOf, ready, err := s.resolveARRReportAsOf(ctx, types.GetEnvironmentID(ctx))
	if err != nil {
		return nil, err
	}
	if !ready {
		return &dto.ArrWaterfallResponse{
			Status: types.ARRWaterfallStatusPreparing,
			Totals: []dto.ArrWaterfallPeriodTotal{},
			Items:  []dto.ArrWaterfallItem{},
		}, nil
	}

	result, err := s.ReportsRepo.QueryARRWaterfall(ctx, query)
	if err != nil {
		return nil, err
	}

	customerNames, productNames, err := s.hydrateARRWaterfallNames(ctx, result.Items, query.ClassifyBy)
	if err != nil {
		return nil, err
	}

	return mapARRWaterfallResponse(result, asOf, query, customerNames, productNames), nil
}

func buildARRWaterfallQuery(req *dto.ArrWaterfallRequest, now time.Time) (*analytics.ARRWaterfallQuery, error) {
	granularity := lo.CoalesceOrEmpty(req.Granularity, types.ARRWaterfallGranularityMonth)
	if err := granularity.Validate(); err != nil {
		return nil, err
	}
	metric := lo.CoalesceOrEmpty(req.Metric, types.ARRWaterfallMetricARR)
	if err := metric.Validate(); err != nil {
		return nil, err
	}
	discounts := lo.CoalesceOrEmpty(req.Discounts, types.ARRWaterfallDiscountsIncluded)
	if err := discounts.Validate(); err != nil {
		return nil, err
	}
	classifyBy := lo.CoalesceOrEmpty(req.ClassifyBy, types.ARRWaterfallClassifyByCustomer)
	if err := classifyBy.Validate(); err != nil {
		return nil, err
	}
	if req.Movement != "" {
		if err := req.Movement.Validate(); err != nil {
			return nil, err
		}
	}

	if req.Limit < 0 {
		return nil, ierr.NewError("limit must not be negative").
			WithHint("Limit must be 0 or greater").
			Mark(ierr.ErrValidation)
	}
	limit := req.Limit
	if limit == 0 {
		limit = arrReportDefaultLimit
	}
	if limit > arrReportMaxLimit {
		limit = arrReportMaxLimit
	}
	if req.Offset < 0 {
		return nil, ierr.NewError("offset must not be negative").
			WithHint("Offset must be 0 or greater").
			Mark(ierr.ErrValidation)
	}

	if err := validateARRFilterIDs(req); err != nil {
		return nil, err
	}

	startDate, endDate, err := resolveARRReportDateRange(req.StartDate, req.EndDate, granularity, now)
	if err != nil {
		return nil, err
	}

	return &analytics.ARRWaterfallQuery{
		StartDate:    startDate,
		EndDate:      endDate,
		Granularity:  granularity,
		Currency:     req.Currency,
		Metric:       metric,
		Discounts:    discounts,
		ClassifyBy:   classifyBy,
		CustomerIDs:  req.CustomerIDs,
		PlanIDs:      req.PlanIDs,
		ProductIDs:   req.ProductIDs,
		IncludeItems: req.IncludeItems,
		Movement:     req.Movement,
		Limit:        limit,
		Offset:       req.Offset,
	}, nil
}

func resolveARRReportDateRange(rawStart, rawEnd string, granularity types.ARRWaterfallGranularity, now time.Time) (time.Time, time.Time, error) {
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	currentEnd := arrReportPeriodEnd(today, granularity)

	endDate := currentEnd
	if rawEnd != "" {
		parsed, err := time.Parse(arrReportDateLayout, rawEnd)
		if err != nil {
			return time.Time{}, time.Time{}, ierr.WithError(err).
				WithHint("end_date must be YYYY-MM-DD").
				Mark(ierr.ErrValidation)
		}
		endDate = parsed
	}

	startDate := time.Date(endDate.Year(), endDate.Month()-arrReportDefaultMonths+1, 1, 0, 0, 0, 0, time.UTC)
	if rawStart != "" {
		parsed, err := time.Parse(arrReportDateLayout, rawStart)
		if err != nil {
			return time.Time{}, time.Time{}, ierr.WithError(err).
				WithHint("start_date must be YYYY-MM-DD").
				Mark(ierr.ErrValidation)
		}
		startDate = parsed
	}

	if endDate.Before(startDate) {
		return time.Time{}, time.Time{}, ierr.NewError("end_date is before start_date").
			WithHint("end_date must not be before start_date").
			Mark(ierr.ErrValidation)
	}
	if endDate.After(currentEnd) {
		return time.Time{}, time.Time{}, ierr.NewError("end_date is past the current period").
			WithHint("end_date cannot be later than " + currentEnd.Format(arrReportDateLayout)).
			Mark(ierr.ErrValidation)
	}
	if err := validateARRReportSpan(startDate, endDate, granularity); err != nil {
		return time.Time{}, time.Time{}, err
	}
	return startDate, endDate, nil
}

func validateARRReportSpan(startDate, endDate time.Time, granularity types.ARRWaterfallGranularity) error {
	startBucket := arrReportPeriodStart(startDate, granularity)
	endBucket := arrReportPeriodStart(endDate, granularity)
	switch granularity {
	case types.ARRWaterfallGranularityMonth:
		months := (endBucket.Year()-startBucket.Year())*12 + int(endBucket.Month()-startBucket.Month()) + 1
		if months > arrReportMaxMonths {
			return ierr.NewErrorf("date range exceeds maximum of %d months", arrReportMaxMonths).
				WithHintf("Request at most %d months", arrReportMaxMonths).
				Mark(ierr.ErrValidation)
		}
	case types.ARRWaterfallGranularityWeek:
		weeks := int(endBucket.Sub(startBucket).Hours()/24)/7 + 1
		if weeks > arrReportMaxWeeks {
			return ierr.NewErrorf("date range exceeds maximum of %d weeks", arrReportMaxWeeks).
				WithHintf("Request at most %d weeks", arrReportMaxWeeks).
				Mark(ierr.ErrValidation)
		}
	case types.ARRWaterfallGranularityDay:
		days := int(endBucket.Sub(startBucket).Hours()/24) + 1
		if days > arrReportMaxDays {
			return ierr.NewErrorf("date range exceeds maximum of %d days", arrReportMaxDays).
				WithHintf("Request at most %d days", arrReportMaxDays).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

func arrReportPeriodStart(d time.Time, granularity types.ARRWaterfallGranularity) time.Time {
	switch granularity {
	case types.ARRWaterfallGranularityMonth:
		return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
	case types.ARRWaterfallGranularityWeek:
		offset := (int(d.Weekday()) + 6) % 7
		return time.Date(d.Year(), d.Month(), d.Day()-offset, 0, 0, 0, 0, time.UTC)
	default:
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	}
}

func arrReportPeriodEnd(d time.Time, granularity types.ARRWaterfallGranularity) time.Time {
	switch granularity {
	case types.ARRWaterfallGranularityMonth:
		return time.Date(d.Year(), d.Month()+1, 0, 0, 0, 0, 0, time.UTC)
	case types.ARRWaterfallGranularityWeek:
		return arrReportPeriodStart(d, granularity).AddDate(0, 0, 6)
	default:
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	}
}

func (s *arrService) resolveARRReportAsOf(ctx context.Context, envID string) (time.Time, bool, error) {
	if s.WorkflowExecutionRepo == nil {
		return time.Time{}, false, nil
	}

	filter := types.NewDefaultWorkflowExecutionFilter()
	filter.WorkflowType = types.TemporalARRComputeWorkflow.String()
	filter.WorkflowStatus = string(types.WorkflowExecutionStatusCompleted)
	filter.Entity = "environment"
	filter.EntityID = envID
	filter.Limit = lo.ToPtr(arrEnvironmentPageSize)

	var (
		hasBackfill       bool
		latestBackfillEnd time.Time
		latestReplayEnd   time.Time
	)
	for offset := 0; ; offset += arrEnvironmentPageSize {
		filter.Offset = lo.ToPtr(offset)
		execs, err := s.WorkflowExecutionRepo.List(ctx, filter)
		if err != nil {
			return time.Time{}, false, err
		}
		for _, exec := range execs {
			backfill, backfillEnd, replayEnd := inspectARRReportExec(exec)
			if backfill {
				hasBackfill = true
				latestBackfillEnd = maxTime(latestBackfillEnd, backfillEnd)
			}
			latestReplayEnd = maxTime(latestReplayEnd, replayEnd)
		}
		if len(execs) < arrEnvironmentPageSize {
			break
		}
	}

	if !hasBackfill {
		return time.Time{}, false, nil
	}
	return maxTime(latestBackfillEnd, latestReplayEnd).UTC(), true, nil
}

func inspectARRReportExec(exec *workflowexecution.WorkflowExecution) (bool, time.Time, time.Time) {
	if exec == nil || exec.WorkflowStatus != types.WorkflowExecutionStatusCompleted {
		return false, time.Time{}, time.Time{}
	}
	if hasARRScope(exec.Metadata, types.ARRComputeScopeEnvironment) {
		completedAt := exec.StartTime
		if exec.EndTime != nil && !exec.EndTime.IsZero() {
			completedAt = *exec.EndTime
		}
		return true, completedAt, time.Time{}
	}
	if hasARRScope(exec.Metadata, types.ARRComputeScopeReplay) {
		return false, time.Time{}, parseARRWindowEnd(exec.Metadata)
	}
	return false, time.Time{}, time.Time{}
}

func validateARRFilterIDs(req *dto.ArrWaterfallRequest) error {
	if len(req.CustomerIDs) > arrReportMaxFilterIDs {
		return arrFilterLimitErr("customer_ids")
	}
	if len(req.PlanIDs) > arrReportMaxFilterIDs {
		return arrFilterLimitErr("plan_ids")
	}
	if len(req.ProductIDs) > arrReportMaxFilterIDs {
		return arrFilterLimitErr("product_ids")
	}
	return nil
}

func arrFilterLimitErr(field string) error {
	return ierr.NewErrorf("%s exceeds maximum of %d items", field, arrReportMaxFilterIDs).
		WithHintf("Provide at most %d values for %s", arrReportMaxFilterIDs, field).
		Mark(ierr.ErrValidation)
}

func (s *arrService) hydrateARRWaterfallNames(ctx context.Context, items []analytics.ARRWaterfallItem, classifyBy types.ARRWaterfallClassifyBy) (map[string]string, map[string]string, error) {
	customerIDs, productIDs := collectARRItemIDs(items, classifyBy)
	customerNames, err := s.loadARRCustomerNames(ctx, customerIDs)
	if err != nil {
		return nil, nil, err
	}
	productNames, err := s.loadARRProductNames(ctx, productIDs)
	if err != nil {
		return nil, nil, err
	}
	return customerNames, productNames, nil
}

func collectARRItemIDs(items []analytics.ARRWaterfallItem, classifyBy types.ARRWaterfallClassifyBy) ([]string, []string) {
	customerIDs := make([]string, 0, len(items))
	var productIDs []string
	includeProducts := classifyBy == types.ARRWaterfallClassifyByProduct
	for _, item := range items {
		if item.CustomerID != "" {
			customerIDs = append(customerIDs, item.CustomerID)
		}
		if includeProducts && item.ProductID != "" {
			productIDs = append(productIDs, item.ProductID)
		}
	}
	return lo.Uniq(customerIDs), lo.Uniq(productIDs)
}

func (s *arrService) loadARRCustomerNames(ctx context.Context, ids []string) (map[string]string, error) {
	names := make(map[string]string, len(ids))
	if len(ids) == 0 || s.CustomerRepo == nil {
		return names, nil
	}
	customers, err := s.CustomerRepo.List(ctx, &types.CustomerFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		CustomerIDs: ids,
	})
	if err != nil {
		return nil, err
	}
	for _, c := range customers {
		if c != nil {
			names[c.ID] = c.Name
		}
	}
	return names, nil
}

func (s *arrService) loadARRProductNames(ctx context.Context, ids []string) (map[string]string, error) {
	names := make(map[string]string, len(ids))
	if len(ids) == 0 || s.ProductRepo == nil {
		return names, nil
	}
	products, err := s.ProductRepo.List(ctx, &productRepo.Filter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		ProductIDs:  ids,
	})
	if err != nil {
		return nil, err
	}
	for _, p := range products {
		if p != nil {
			names[p.ID()] = p.Name()
		}
	}
	return names, nil
}

func mapARRWaterfallResponse(
	res *analytics.ARRWaterfallResult,
	asOf time.Time,
	query *analytics.ARRWaterfallQuery,
	customerNames map[string]string,
	productNames map[string]string,
) *dto.ArrWaterfallResponse {
	totals := make([]dto.ArrWaterfallPeriodTotal, 0, len(res.Totals))
	for _, t := range res.Totals {
		totals = append(totals, dto.ArrWaterfallPeriodTotal{
			PeriodStart: t.PeriodStart.Format(arrReportDateLayout),
			PeriodEnd:   t.PeriodEnd.Format(arrReportDateLayout),
			Opening:     t.Opening,
			Movements: dto.ArrWaterfallMovements{
				New:         nonZeroDecimalPtr(t.Movements.New),
				Expansion:   nonZeroDecimalPtr(t.Movements.Expansion),
				Contraction: nonZeroDecimalPtr(t.Movements.Contraction),
				Churn:       nonZeroDecimalPtr(t.Movements.Churn),
			},
			Closing: t.Closing,
			Customers: dto.ArrWaterfallCustomerCounts{
				Opening: t.Customers.Opening,
				New:     t.Customers.New,
				Churned: t.Customers.Churned,
				Closing: t.Customers.Closing,
			},
			NDR: t.NDR,
		})
	}

	items := make([]dto.ArrWaterfallItem, 0, len(res.Items))
	for _, item := range res.Items {
		items = append(items, dto.ArrWaterfallItem{
			PeriodStart:  item.PeriodStart.Format(arrReportDateLayout),
			CustomerID:   item.CustomerID,
			CustomerName: customerNames[item.CustomerID],
			ProductID:    item.ProductID,
			ProductName:  productNames[item.ProductID],
			Opening:      item.Opening,
			Closing:      item.Closing,
			Change:       item.Change,
			Movement:     item.Movement,
		})
	}

	currencies := res.Currencies
	if currencies == nil {
		currencies = []string{}
	}

	resp := &dto.ArrWaterfallResponse{
		Status:     types.ARRWaterfallStatusReady,
		AsOf:       &asOf,
		Currency:   res.Currency,
		Currencies: currencies,
		Totals:     totals,
		Items:      items,
	}
	if query.IncludeItems {
		resp.Pagination = &types.PaginationResponse{
			Total:  res.TotalItems,
			Limit:  query.Limit,
			Offset: query.Offset,
		}
	}
	return resp
}

func nonZeroDecimalPtr(d decimal.Decimal) *decimal.Decimal {
	if d.IsZero() {
		return nil
	}
	v := d
	return &v
}
