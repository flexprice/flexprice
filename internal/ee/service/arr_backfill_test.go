package service

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/workflowexecution"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/suite"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
)

type stubWorkflowExecutionRepo struct {
	rows []*workflowexecution.WorkflowExecution
}

func (r *stubWorkflowExecutionRepo) Create(_ context.Context, exec *workflowexecution.WorkflowExecution) error {
	r.rows = append(r.rows, exec)
	return nil
}
func (r *stubWorkflowExecutionRepo) Get(_ context.Context, _, _ string) (*workflowexecution.WorkflowExecution, error) {
	return nil, nil
}
func (r *stubWorkflowExecutionRepo) GetMany(_ context.Context, _ []workflowexecution.WorkflowRef) ([]*workflowexecution.WorkflowExecution, error) {
	return nil, nil
}
func (r *stubWorkflowExecutionRepo) List(ctx context.Context, filter *types.WorkflowExecutionFilter) ([]*workflowexecution.WorkflowExecution, error) {
	rows, err := r.ListAll(ctx, filter)
	if err != nil || filter == nil {
		return rows, err
	}
	if filter.WorkflowStatus != "" {
		var filtered []*workflowexecution.WorkflowExecution
		for _, row := range rows {
			if string(row.WorkflowStatus) == filter.WorkflowStatus {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	rows = lo.Filter(rows, func(row *workflowexecution.WorkflowExecution, _ int) bool {
		return (filter.WorkflowID == "" || row.WorkflowID == filter.WorkflowID) &&
			strings.HasPrefix(row.WorkflowID, filter.WorkflowIDPrefix)
	})
	if filter.QueryFilter != nil && filter.QueryFilter.Sort != nil && *filter.QueryFilter.Sort == "start_time" {
		desc := filter.QueryFilter.Order != nil && *filter.QueryFilter.Order == "desc"
		sort.Slice(rows, func(i, j int) bool {
			if desc {
				return rows[i].StartTime.After(rows[j].StartTime)
			}
			return rows[i].StartTime.Before(rows[j].StartTime)
		})
	}
	if filter.QueryFilter != nil {
		offset := filter.GetOffset()
		if offset >= len(rows) {
			return nil, nil
		}
		rows = rows[offset:]
		if limit := filter.GetLimit(); limit > 0 && len(rows) > limit {
			rows = rows[:limit]
		}
	}
	return rows, nil
}
func (r *stubWorkflowExecutionRepo) Count(_ context.Context, _ *types.WorkflowExecutionFilter) (int, error) {
	return len(r.rows), nil
}
func (r *stubWorkflowExecutionRepo) ListAll(ctx context.Context, filter *types.WorkflowExecutionFilter) ([]*workflowexecution.WorkflowExecution, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)
	var out []*workflowexecution.WorkflowExecution
	for _, row := range r.rows {
		if row.TenantID != tenantID || row.EnvironmentID != envID {
			continue
		}
		if filter != nil {
			if filter.WorkflowType != "" && row.WorkflowType != filter.WorkflowType {
				continue
			}
			if filter.Entity != "" && row.Entity != filter.Entity {
				continue
			}
			if filter.EntityID != "" && row.EntityID != filter.EntityID {
				continue
			}
		}
		out = append(out, row)
	}
	return out, nil
}
func (r *stubWorkflowExecutionRepo) UpdateStatus(_ context.Context, _, _ string, _ types.WorkflowExecutionStatus, _ string, _ *time.Time, _ *int64) error {
	return nil
}

type startedWorkflowCall struct {
	opts   models.StartWorkflowOptions
	wfType types.TemporalWorkflowType
	input  models.ARRComputeInput
}

type arrStubTemporalService struct {
	temporalservice.TemporalService
	calls    []startedWorkflowCall
	startErr error
}

func (s *arrStubTemporalService) StartWorkflow(_ context.Context, opts models.StartWorkflowOptions, wfType types.TemporalWorkflowType, args ...interface{}) (models.WorkflowRun, error) {
	var in models.ARRComputeInput
	if len(args) > 0 {
		if v, ok := args[0].(models.ARRComputeInput); ok {
			in = v
		}
	}
	s.calls = append(s.calls, startedWorkflowCall{opts: opts, wfType: wfType, input: in})
	if s.startErr != nil {
		return nil, s.startErr
	}
	return nil, nil
}

type ARRBackfillSuite struct {
	testutil.BaseServiceTestSuite
	execRepo        *stubWorkflowExecutionRepo
	temporalSvc     *arrStubTemporalService
	arrService      ARRService
	settingsService SettingsService
	origGetter      func() temporalservice.TemporalService
}

func TestARRBackfillSuite(t *testing.T) {
	suite.Run(t, new(ARRBackfillSuite))
}

func (s *ARRBackfillSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.execRepo = &stubWorkflowExecutionRepo{}
	s.temporalSvc = &arrStubTemporalService{}
	s.origGetter = arrTemporalService
	arrTemporalService = func() temporalservice.TemporalService { return s.temporalSvc }

	params := ServiceParams{
		Logger:                s.GetLogger(),
		Config:                s.GetConfig(),
		DB:                    s.GetDB(),
		SettingsRepo:          s.GetStores().SettingsRepo,
		WorkflowExecutionRepo: s.execRepo,
	}
	s.arrService = NewARRService(params)
	s.settingsService = NewSettingsService(params)
}

func (s *ARRBackfillSuite) TearDownTest() {
	arrTemporalService = s.origGetter
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *ARRBackfillSuite) testCtx() context.Context {
	return types.SetEnvironmentID(s.GetContext(), "env_test")
}

func (s *ARRBackfillSuite) seedExec(status types.WorkflowExecutionStatus, scope string, version float64) {
	ctx := s.testCtx()
	envID := types.GetEnvironmentID(ctx)
	workflowID := "arr-" + scope + "-" + envID
	if scope == types.ARRComputeScopeEnvironment.String() {
		workflowID = arrBackfillWorkflowID(envID, int(version))
	}
	s.execRepo.rows = append(s.execRepo.rows, &workflowexecution.WorkflowExecution{
		WorkflowID:     workflowID,
		WorkflowType:   types.TemporalARRComputeWorkflow.String(),
		WorkflowStatus: status,
		Entity:         "environment",
		EntityID:       envID,
		EnvironmentID:  envID,
		BaseModel:      types.BaseModel{TenantID: types.GetTenantID(ctx)},
		Metadata: map[string]interface{}{
			"scope":            scope,
			"arr_calc_version": version,
		},
	})
}

func (s *ARRBackfillSuite) enableARR(ctx context.Context) {
	orig := arrTemporalService
	arrTemporalService = func() temporalservice.TemporalService { return nil }
	defer func() { arrTemporalService = orig }()
	_, err := s.settingsService.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"enabled": true},
	})
	s.Require().NoError(err)
}

func (s *ARRBackfillSuite) TestStartBackfill_DisabledRejected() {
	ctx := s.testCtx()
	_, started, err := s.arrService.StartBackfill(ctx, false)
	s.Require().False(started)
	s.Require().True(ierr.IsValidation(err))
	s.Require().Empty(s.temporalSvc.calls)
}

func (s *ARRBackfillSuite) TestStartBackfill_IdempotentAndVersionBump() {
	ctx := s.testCtx()
	s.enableARR(ctx)
	envID := types.GetEnvironmentID(ctx)

	wfID, started, err := s.arrService.StartBackfill(ctx, false)
	s.Require().NoError(err)
	s.Require().True(started)
	s.Require().Equal("arr-backfill-"+envID+"-v1", wfID)
	s.Require().Len(s.temporalSvc.calls, 1)
	s.Require().Equal(enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY, s.temporalSvc.calls[0].opts.WorkflowIDReusePolicy)
	s.Require().Equal(types.ARRComputeScopeEnvironment, s.temporalSvc.calls[0].input.Scope)
	s.Require().Equal(1, s.temporalSvc.calls[0].input.ARRCalcVersion)

	// Completed plan-scoped ARRCompute does NOT suppress environment backfill.
	s.seedExec(types.WorkflowExecutionStatusCompleted, "plan", 1)
	_, started, err = s.arrService.StartBackfill(ctx, false)
	s.Require().NoError(err)
	s.Require().True(started)
	s.Require().Len(s.temporalSvc.calls, 2)

	// Completed environment backfill at v1 skips.
	s.seedExec(types.WorkflowExecutionStatusCompleted, "environment", 1)
	_, started, err = s.arrService.StartBackfill(ctx, false)
	s.Require().NoError(err)
	s.Require().False(started)
	s.Require().Len(s.temporalSvc.calls, 2)

	// Bumping calc_version to 2 starts a new backfill arr-backfill-{env}-v2.
	_, err = s.settingsService.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"enabled": true, "calc_version": 2},
	})
	s.Require().NoError(err)
	s.Require().Len(s.temporalSvc.calls, 3)
	s.Require().Equal("arr-backfill-"+envID+"-v2", s.temporalSvc.calls[2].opts.ID)
	s.Require().Equal(2, s.temporalSvc.calls[2].input.ARRCalcVersion)
}

func (s *ARRBackfillSuite) TestStartBackfill_AlreadyStartedIsNoOp() {
	ctx := s.testCtx()
	s.enableARR(ctx)
	s.temporalSvc.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("already running", "", "run_1")

	_, started, err := s.arrService.StartBackfill(ctx, false)
	s.Require().NoError(err)
	s.Require().False(started)
}

func (s *ARRBackfillSuite) TestForceBackfill_RerunsCompletedRefusesRunning() {
	ctx := s.testCtx()
	s.enableARR(ctx)
	s.seedExec(types.WorkflowExecutionStatusCompleted, "environment", 1)

	_, started, err := s.arrService.StartBackfill(ctx, true)
	s.Require().NoError(err)
	s.Require().True(started)
	s.Require().Len(s.temporalSvc.calls, 1)
	s.Require().Equal(enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE, s.temporalSvc.calls[0].opts.WorkflowIDReusePolicy)
	s.Require().True(s.temporalSvc.calls[0].opts.WorkflowExecutionErrorWhenAlreadyStarted)

	// Stale Running tracking row does not block force; Temporal is the source of truth.
	s.seedExec(types.WorkflowExecutionStatusRunning, "environment", 1)
	_, started, err = s.arrService.StartBackfill(ctx, true)
	s.Require().NoError(err)
	s.Require().True(started)
	s.Require().Len(s.temporalSvc.calls, 2)

	// Actually running backfill in Temporal is refused even with force.
	s.temporalSvc.startErr = serviceerror.NewWorkflowExecutionAlreadyStarted("already running", "", "run_1")
	_, started, err = s.arrService.StartBackfill(ctx, true)
	s.Require().False(started)
	s.Require().True(ierr.IsAlreadyExists(err))
}

func (s *ARRBackfillSuite) TestUpdateSettingByKey_VersionOnlyWithGlobalEnabled() {
	ctx := s.testCtx()
	s.GetConfig().FeatureConfigs = config.FeatureConfigs{types.FeatureFlagARR: {Enabled: true}}

	_, err := s.settingsService.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"calc_version": 2},
	})
	s.Require().NoError(err)
	s.Require().Len(s.temporalSvc.calls, 1)
	s.Require().Equal(2, s.temporalSvc.calls[0].input.ARRCalcVersion)
}

func (s *ARRBackfillSuite) TestCreateEnvironment_StartsBackfillWhenARREnabled() {
	ctx := types.SetEnvironmentID(s.GetContext(), "")
	params := ServiceParams{
		Logger:                s.GetLogger(),
		Config:                s.GetConfig(),
		DB:                    s.GetDB(),
		SettingsRepo:          s.GetStores().SettingsRepo,
		WorkflowExecutionRepo: s.execRepo,
	}
	envService := NewEnvironmentService(s.GetStores().EnvironmentRepo, nil, s.settingsService, params)

	_, err := envService.CreateEnvironment(ctx, dto.CreateEnvironmentRequest{Name: "ARR off", Type: string(types.EnvironmentDevelopment)})
	s.Require().NoError(err)
	s.Require().Empty(s.temporalSvc.calls)

	origFlags := s.GetConfig().FeatureConfigs
	defer func() { s.GetConfig().FeatureConfigs = origFlags }()
	s.GetConfig().FeatureConfigs = config.FeatureConfigs{types.FeatureFlagARR: {Enabled: true}}
	env, err := envService.CreateEnvironment(ctx, dto.CreateEnvironmentRequest{Name: "ARR on", Type: string(types.EnvironmentDevelopment)})
	s.Require().NoError(err)
	s.Require().Len(s.temporalSvc.calls, 1)
	s.Require().Equal(arrBackfillWorkflowID(env.ID, 1), s.temporalSvc.calls[0].opts.ID)
	s.Require().Equal(env.ID, s.temporalSvc.calls[0].input.EnvironmentID)
}

func (s *ARRBackfillSuite) TestUpdateSettingByKey_TemporalUnavailableDoesNotFailSave() {
	ctx := s.testCtx()
	arrTemporalService = func() temporalservice.TemporalService { return nil }

	resp, err := s.settingsService.UpdateSettingByKeyUnchecked(ctx, types.SettingKeyARRConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"enabled": true},
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp)
}

func (s *ARRBackfillSuite) TestStartReplay() {
	ctx := s.testCtx()
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 17, 12, 30, 45, 0, time.UTC)
	replayFromT1 := t1.Add(-time.Hour)

	makeExec := func(status types.WorkflowExecutionStatus, scope types.ARRComputeScope, startTime time.Time, meta map[string]interface{}) *workflowexecution.WorkflowExecution {
		m := map[string]interface{}{"scope": scope.String()}
		for k, v := range meta {
			m[k] = v
		}
		workflowID := arrReplayWorkflowIDPrefix(envID) + startTime.Format("20060102T150405Z")
		if scope == types.ARRComputeScopeEnvironment {
			workflowID = arrBackfillWorkflowID(envID, 1)
		}
		return &workflowexecution.WorkflowExecution{
			WorkflowID:     workflowID,
			WorkflowType:   types.TemporalARRComputeWorkflow.String(),
			Entity:         "environment",
			EntityID:       envID,
			EnvironmentID:  envID,
			WorkflowStatus: status,
			StartTime:      startTime,
			Metadata:       m,
			BaseModel:      types.BaseModel{TenantID: tenantID},
		}
	}

	tests := []struct {
		name         string
		disabled     bool
		rows         []*workflowexecution.WorkflowExecution
		windowEnd    time.Time
		startErr     error
		wantStarted  bool
		wantStart    *time.Time
		wantBackfill bool
	}{
		{
			name:        "skips when ARR feature flag is disabled",
			disabled:    true,
			rows:        []*workflowexecution.WorkflowExecution{makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, t1, nil)},
			windowEnd:   t2,
			wantStarted: false,
		},
		{
			name:        "skips when no completed backfill exists",
			rows:        []*workflowexecution.WorkflowExecution{makeExec(types.WorkflowExecutionStatusRunning, types.ARRComputeScopeEnvironment, t0, nil)},
			windowEnd:   t2,
			wantStarted: false,
		},
		{
			name:         "starts the missing backfill instead of a replay",
			windowEnd:    t2,
			wantStarted:  false,
			wantBackfill: true,
		},
		{
			name:         "restarts a failed backfill instead of a replay",
			rows:         []*workflowexecution.WorkflowExecution{makeExec(types.WorkflowExecutionStatusFailed, types.ARRComputeScopeEnvironment, t0, nil)},
			windowEnd:    t2,
			wantStarted:  false,
			wantBackfill: true,
		},
		{
			name:        "uses latest completed backfill StartTime for first replay",
			rows:        []*workflowexecution.WorkflowExecution{makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, t0, nil), makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, t1, nil)},
			windowEnd:   t2,
			wantStarted: true,
			wantStart:   &replayFromT1,
		},
		{
			name: "uses latest completed replay window_end string thereafter",
			rows: []*workflowexecution.WorkflowExecution{
				makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, t0, nil),
				makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeReplay, t0, map[string]interface{}{"window_end": t1.Format(time.RFC3339)}),
				makeExec(types.WorkflowExecutionStatusFailed, types.ARRComputeScopeReplay, t1, map[string]interface{}{"window_end": t2.Format(time.RFC3339)}),
			},
			windowEnd:   t2,
			wantStarted: true,
			wantStart:   &replayFromT1,
		},
		{
			name: "skips empty window when windowEnd equals windowStart",
			rows: []*workflowexecution.WorkflowExecution{
				makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, t0, nil),
				makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeReplay, t0, map[string]interface{}{"window_end": t2}),
			},
			windowEnd:   t2,
			wantStarted: false,
		},
		{
			name: "treats WorkflowExecutionAlreadyStarted as no-op",
			rows: []*workflowexecution.WorkflowExecution{
				makeExec(types.WorkflowExecutionStatusCompleted, types.ARRComputeScopeEnvironment, t1, nil),
			},
			windowEnd:   t2,
			startErr:    serviceerror.NewWorkflowExecutionAlreadyStarted("exists", "req", "run"),
			wantStarted: false,
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			s.GetConfig().FeatureConfigs = config.FeatureConfigs{types.FeatureFlagARR: {Enabled: !tc.disabled}}
			s.execRepo.rows = tc.rows
			s.temporalSvc.calls = nil
			s.temporalSvc.startErr = tc.startErr

			wfID, started, err := s.arrService.StartReplay(ctx, tc.windowEnd)
			s.Require().NoError(err)
			s.Require().Equal(tc.wantStarted, started)
			if tc.wantBackfill {
				s.Require().Empty(wfID)
				s.Require().Len(s.temporalSvc.calls, 1)
				s.Require().Equal(arrBackfillWorkflowID(envID, 1), s.temporalSvc.calls[0].opts.ID)
				s.Require().Equal(types.ARRComputeScopeEnvironment, s.temporalSvc.calls[0].input.Scope)
			}
			if !tc.wantStarted && !tc.wantBackfill && !tc.disabled && tc.startErr == nil {
				s.Require().Empty(s.temporalSvc.calls)
			}
			if tc.wantStarted {
				s.Require().Equal("arr-replay-"+envID+"-20261217T123045Z", wfID)
				s.Require().Len(s.temporalSvc.calls, 1)
				call := s.temporalSvc.calls[0]
				s.Require().Equal(enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY, call.opts.WorkflowIDReusePolicy)
				s.Require().Equal(types.ARRComputeScopeReplay, call.input.Scope)
				s.Require().Equal(tc.wantStart, call.input.WindowStart)
				s.Require().Equal(&tc.windowEnd, call.input.WindowEnd)
			}
		})
	}
}
