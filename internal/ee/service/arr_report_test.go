package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/analytics"
	"github.com/flexprice/flexprice/internal/domain/customer"
	domainProduct "github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/domain/workflowexecution"
	ierr "github.com/flexprice/flexprice/internal/errors"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type ARRReportSuite struct {
	testutil.BaseServiceTestSuite
	execRepo        *stubWorkflowExecutionRepo
	arrService      ARRService
	settingsService SettingsService
	fixedNow        time.Time
}

func TestARRReportSuite(t *testing.T) {
	suite.Run(t, new(ARRReportSuite))
}

func (s *ARRReportSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.execRepo = &stubWorkflowExecutionRepo{}
	s.fixedNow = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	params := s.baseParams()
	svc := NewARRService(params)
	s.arrService = svc
	s.settingsService = NewSettingsService(params)
}

func (s *ARRReportSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *ARRReportSuite) baseParams() ServiceParams {
	return ServiceParams{
		Logger:                s.GetLogger(),
		Config:                s.GetConfig(),
		DB:                    s.GetDB(),
		SettingsRepo:          s.GetStores().SettingsRepo,
		WorkflowExecutionRepo: s.execRepo,
		ARRFactRepo:           s.GetStores().ARRFactRepo,
		CustomerRepo:          s.GetStores().CustomerRepo,
		ProductRepo:           s.GetStores().ProductRepo,
	}
}

func (s *ARRReportSuite) arrFacts() *testutil.InMemoryARRFactStore {
	return s.GetStores().ARRFactRepo.(*testutil.InMemoryARRFactStore)
}

func (s *ARRReportSuite) testCtx() context.Context {
	return types.SetEnvironmentID(s.GetContext(), "env_test")
}

func (s *ARRReportSuite) enableARR(ctx context.Context) {
	s.updateARRConfig(ctx, map[string]interface{}{"enabled": true})
}

func (s *ARRReportSuite) setCalcVersion(ctx context.Context, version int) {
	s.updateARRConfig(ctx, map[string]interface{}{"enabled": true, "calc_version": version})
}

func (s *ARRReportSuite) updateARRConfig(ctx context.Context, value map[string]interface{}) {
	orig := arrTemporalService
	arrTemporalService = func() temporalservice.TemporalService { return nil }
	defer func() { arrTemporalService = orig }()
	_, err := s.settingsService.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{Value: value})
	s.Require().NoError(err)
}

func (s *ARRReportSuite) seedBackfill(ctx context.Context, status types.WorkflowExecutionStatus, scope types.ARRComputeScope, version float64, start, end time.Time, windowEnd string) {
	envID := types.GetEnvironmentID(ctx)
	meta := map[string]interface{}{
		"scope":            scope.String(),
		"arr_calc_version": version,
	}
	if windowEnd != "" {
		meta["window_end"] = windowEnd
	}
	workflowID := arrReplayWorkflowIDPrefix(envID) + start.Format("20060102T150405Z")
	if scope == types.ARRComputeScopeEnvironment {
		workflowID = arrBackfillWorkflowID(envID, int(version))
	}
	s.execRepo.rows = append(s.execRepo.rows, &workflowexecution.WorkflowExecution{
		WorkflowID:     workflowID,
		WorkflowType:   types.TemporalARRComputeWorkflow.String(),
		WorkflowStatus: status,
		Entity:         "environment",
		EntityID:       envID,
		EnvironmentID:  envID,
		StartTime:      start,
		EndTime:        lo.ToPtr(end),
		Metadata:       meta,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	})
}

func (s *ARRReportSuite) TestGetARRWaterfall_StatusAndAsOf() {
	backfillStart := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	backfillEnd := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	replayEnd := time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)

	cases := []struct {
		name       string
		enableFlag bool
		seed       func(ctx context.Context)
		wantStatus types.ARRWaterfallStatus
		wantAsOf   *time.Time
	}{
		{
			name:       "flag off returns disabled",
			enableFlag: false,
			wantStatus: types.ARRWaterfallStatusDisabled,
		},
		{
			name:       "no backfill returns preparing",
			enableFlag: true,
			wantStatus: types.ARRWaterfallStatusPreparing,
		},
		{
			name:       "only running backfill returns preparing",
			enableFlag: true,
			seed: func(ctx context.Context) {
				s.seedBackfill(ctx, types.WorkflowExecutionStatusRunning, types.ARRComputeScopeEnvironment, 1, backfillStart, backfillEnd, "")
			},
			wantStatus: types.ARRWaterfallStatusPreparing,
		},
		{
			name:       "only replay without backfill returns preparing",
			enableFlag: true,
			seed: func(ctx context.Context) {
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeReplay, 1, backfillStart, backfillEnd, replayEnd.Format(time.RFC3339Nano))
			},
			wantStatus: types.ARRWaterfallStatusPreparing,
		},
		{
			name:       "completed backfill returns ready with EndTime",
			enableFlag: true,
			seed: func(ctx context.Context) {
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, 1, backfillStart, backfillEnd, "")
			},
			wantStatus: types.ARRWaterfallStatusReady,
			wantAsOf:   &backfillEnd,
		},
		{
			name:       "calc_version bump falls back to the previous version while its backfill runs",
			enableFlag: true,
			seed: func(ctx context.Context) {
				s.setCalcVersion(ctx, 2)
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, 1, backfillStart, backfillEnd, "")
				s.seedBackfill(ctx, types.WorkflowExecutionStatusRunning, types.ARRComputeScopeEnvironment, 2, replayEnd, replayEnd, "")
			},
			wantStatus: types.ARRWaterfallStatusReady,
			wantAsOf:   &backfillEnd,
		},
		{
			name:       "calc_version bump uses the new version once its backfill completes",
			enableFlag: true,
			seed: func(ctx context.Context) {
				s.setCalcVersion(ctx, 2)
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, 1, backfillStart, backfillEnd, "")
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, 2, backfillEnd, replayEnd, "")
			},
			wantStatus: types.ARRWaterfallStatusReady,
			wantAsOf:   &replayEnd,
		},
		{
			name:       "newer completed replay advances as_of",
			enableFlag: true,
			seed: func(ctx context.Context) {
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, 1, backfillStart, backfillEnd, "")
				s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeReplay, 1, backfillEnd, backfillEnd.Add(time.Minute), replayEnd.Format(time.RFC3339Nano))
			},
			wantStatus: types.ARRWaterfallStatusReady,
			wantAsOf:   &replayEnd,
		},
	}

	for _, tc := range cases {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.testCtx()
			if tc.enableFlag {
				s.enableARR(ctx)
			}
			svc := NewARRService(s.baseParams())
			if tc.seed != nil {
				tc.seed(ctx)
			}

			resp, err := svc.GetARRWaterfall(ctx, &dto.ArrWaterfallRequest{})
			s.Require().NoError(err)
			s.Equal(tc.wantStatus, resp.Status)
			if tc.wantAsOf == nil {
				s.Nil(resp.AsOf)
			} else {
				s.Require().NotNil(resp.AsOf)
				s.True(tc.wantAsOf.Equal(*resp.AsOf), "got %v want %v", resp.AsOf, tc.wantAsOf)
				s.Require().NotNil(s.arrFacts().LastWaterfallQuery)
			}
			s.NotNil(resp.Totals)
			s.NotNil(resp.Rows)

			if tc.wantStatus == types.ARRWaterfallStatusPreparing {
				raw, err := json.Marshal(resp)
				s.Require().NoError(err)
				s.Contains(string(raw), `"as_of":null`)
				s.Contains(string(raw), `"totals":[]`)
				s.Contains(string(raw), `"rows":[]`)
			}
		})
	}
}

func (s *ARRReportSuite) TestGetARRWaterfall_DefaultsAndValidation() {
	q, err := buildARRWaterfallQuery(&dto.ArrWaterfallRequest{Limit: 999}, s.fixedNow)
	s.Require().NoError(err)
	s.Equal(types.ARRWaterfallGranularityMonth, q.Granularity)
	s.Equal(types.ARRWaterfallMetricARR, q.Metric)
	s.Equal(types.ARRWaterfallDiscountsIncluded, q.Discounts)
	s.Equal(types.ARRWaterfallClassifyByCustomer, q.ClassifyBy)
	s.Equal(500, q.Limit)
	s.Equal(0, q.Offset)
	s.Equal("2026-01-01", q.StartDate.Format("2006-01-02"))
	s.Equal("2026-12-18", q.EndDate.Format("2006-01-02"))

	futureEnds := []struct {
		name string
		req  *dto.ArrWaterfallRequest
	}{
		{name: "month end of the current month", req: &dto.ArrWaterfallRequest{StartDate: "2026-12-01", EndDate: "2026-12-31"}},
		{name: "next month", req: &dto.ArrWaterfallRequest{StartDate: "2026-12-01", EndDate: "2027-01-01"}},
		{name: "week granularity past the current week", req: &dto.ArrWaterfallRequest{Granularity: types.ARRWaterfallGranularityWeek, StartDate: "2026-08-01", EndDate: "2026-12-31"}},
		{name: "day granularity past today", req: &dto.ArrWaterfallRequest{Granularity: types.ARRWaterfallGranularityDay, StartDate: "2026-12-01", EndDate: "2026-12-31"}},
	}
	for _, tc := range futureEnds {
		s.Run(tc.name, func() {
			q, err := buildARRWaterfallQuery(tc.req, s.fixedNow)
			s.Require().NoError(err)
			s.Equal("2026-12-18", q.EndDate.Format("2006-01-02"))
		})
	}

	invalid := []struct {
		name string
		req  *dto.ArrWaterfallRequest
	}{
		{name: "bad start_date", req: &dto.ArrWaterfallRequest{StartDate: "2026-1-1"}},
		{name: "bad end_date", req: &dto.ArrWaterfallRequest{EndDate: "not-a-date"}},
		{name: "end before start", req: &dto.ArrWaterfallRequest{StartDate: "2026-05-01", EndDate: "2026-04-01"}},
		{name: "start in the future", req: &dto.ArrWaterfallRequest{StartDate: "2026-12-19", EndDate: "2026-12-31"}},
		{name: "month span > 36", req: &dto.ArrWaterfallRequest{StartDate: "2023-12-01", EndDate: "2026-12-31"}},
		{name: "week span > 104", req: &dto.ArrWaterfallRequest{Granularity: types.ARRWaterfallGranularityWeek, StartDate: "2024-12-16", EndDate: "2026-12-20"}},
		{name: "day span > 366", req: &dto.ArrWaterfallRequest{Granularity: types.ARRWaterfallGranularityDay, StartDate: "2025-12-17", EndDate: "2026-12-18"}},
		{name: "invalid granularity", req: &dto.ArrWaterfallRequest{Granularity: "quarter"}},
		{name: "invalid metric", req: &dto.ArrWaterfallRequest{Metric: "nrr"}},
		{name: "invalid discounts", req: &dto.ArrWaterfallRequest{Discounts: "net"}},
		{name: "invalid classify_by", req: &dto.ArrWaterfallRequest{ClassifyBy: "plan"}},
		{name: "invalid movement", req: &dto.ArrWaterfallRequest{Movement: "reactivation"}},
		{name: "negative limit", req: &dto.ArrWaterfallRequest{Limit: -1}},
		{name: "negative offset", req: &dto.ArrWaterfallRequest{Offset: -1}},
		{name: "too many customer_ids", req: &dto.ArrWaterfallRequest{CustomerIDs: make([]string, arrReportMaxFilterIDs+1)}},
		{name: "too many plan_ids", req: &dto.ArrWaterfallRequest{PlanIDs: make([]string, arrReportMaxFilterIDs+1)}},
		{name: "too many product_ids", req: &dto.ArrWaterfallRequest{ProductIDs: make([]string, arrReportMaxFilterIDs+1)}},
	}
	for _, tc := range invalid {
		s.Run(tc.name, func() {
			_, err := buildARRWaterfallQuery(tc.req, s.fixedNow)
			s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
		})
	}
}

func (s *ARRReportSuite) TestGetARRWaterfall_NameHydrationAndMapping() {
	ctx := s.testCtx()
	s.enableARR(ctx)
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	s.seedBackfill(ctx, types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, 1, t0, t0, "")

	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
		ID:        "cus_acme",
		Name:      "Acme",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	s.Require().NoError(s.GetStores().ProductRepo.Create(ctx, domainProduct.NewBuilder(nil).
		WithID("prod_seats").
		WithName("Seats").
		WithStatus(types.StatusPublished).
		Build()))

	s.arrFacts().WaterfallResult = &analytics.ARRWaterfallResult{
		Currency:   "usd",
		Currencies: []string{"usd", "eur"},
		Totals: []analytics.ARRWaterfallPeriodTotal{
			{
				PeriodStart: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
				PeriodEnd:   time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC),
				Opening:     decimal.NewFromInt(75600),
				Movements:   analytics.ARRWaterfallMovements{Expansion: decimal.NewFromInt(6000)},
				Closing:     decimal.NewFromInt(81600),
				Customers:   analytics.ARRWaterfallCustomerCounts{Opening: 1, Closing: 1},
				NDR:         lo.ToPtr(decimal.RequireFromString("1.0794")),
			},
		},
		Rows: []analytics.ARRWaterfallRow{
			{ProductID: "prod_seats", Periods: []analytics.ARRWaterfallRowPeriod{{
				PeriodStart: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
				Closing:     decimal.NewFromInt(12000),
				Change:      decimal.NewFromInt(6000),
				Movements:   analytics.ARRWaterfallMovements{Expansion: decimal.NewFromInt(6000)},
			}}},
			{Periods: []analytics.ARRWaterfallRowPeriod{{PeriodStart: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)}}},
		},
		TotalRows: 2,
	}

	resp, err := s.arrService.GetARRWaterfall(ctx, &dto.ArrWaterfallRequest{
		ClassifyBy:  types.ARRWaterfallClassifyByProduct,
		IncludeRows: true,
	})
	s.Require().NoError(err)
	s.Equal("usd", resp.Currency)
	s.Equal([]string{"usd", "eur"}, resp.Currencies)
	s.Require().Len(resp.Totals, 1)
	s.Nil(resp.Totals[0].Movements.New)
	s.Require().NotNil(resp.Totals[0].Movements.Expansion)
	s.Equal("6000", resp.Totals[0].Movements.Expansion.String())
	s.Require().Len(resp.Rows, 2)
	s.Equal("Seats", resp.Rows[0].ProductName)
	period := resp.Rows[0].Periods[0]
	s.Equal("2026-03-01", period.PeriodStart)
	s.Equal("12000", period.Closing.String())
	s.Equal("6000", period.Change.String())
	s.Nil(period.Movements.New)
	s.Require().NotNil(period.Movements.Expansion)
	s.Equal("6000", period.Movements.Expansion.String())
	s.Empty(resp.Rows[1].ProductID)
	s.Equal(&types.PaginationResponse{Total: 2, Limit: 50, Offset: 0}, resp.Pagination)

	s.arrFacts().WaterfallResult.Rows = []analytics.ARRWaterfallRow{{CustomerID: "cus_acme"}}
	resp, err = s.arrService.GetARRWaterfall(ctx, &dto.ArrWaterfallRequest{IncludeRows: true})
	s.Require().NoError(err)
	s.Require().Len(resp.Rows, 1)
	s.Equal("Acme", resp.Rows[0].CustomerName)
}
