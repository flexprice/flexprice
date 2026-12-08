package recognition

import (
	"context"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	tmodels "github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// fakeTemporal records started runs, refuses a second start of the same workflow ID, and describes runs as given.
type fakeTemporal struct {
	temporalservice.TemporalService
	started     map[string]tmodels.RevenueRecognitionInput
	described   *workflowservice.DescribeWorkflowExecutionResponse
	describedID string
}

type fakeRun struct{ tmodels.WorkflowRun }

func (fakeRun) GetRunID() string { return "run_1" }

func (f *fakeTemporal) StartWorkflow(_ context.Context, options tmodels.StartWorkflowOptions, _ types.TemporalWorkflowType, args ...interface{}) (tmodels.WorkflowRun, error) {
	if _, ok := f.started[options.ID]; ok {
		return nil, serviceerror.NewWorkflowExecutionAlreadyStarted("already started", "", "")
	}
	f.started[options.ID] = args[0].(tmodels.RevenueRecognitionInput)
	return fakeRun{}, nil
}

func (f *fakeTemporal) DescribeWorkflowExecution(_ context.Context, _ string, runID string) (interface{}, error) {
	f.describedID = runID
	if f.described == nil {
		return nil, serviceerror.NewNotFound("workflow not found")
	}
	return f.described, nil
}

func newRunFixture(t *testing.T, enabled bool) (*runService, *fakeTemporal) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusActive).
		WithStatus(types.StatusPublished).Build()))
	customers := testutil.NewInMemoryCustomerStore()
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", BaseModel: types.GetDefaultBaseModel(ctx)}))
	settingsRepo := testutil.NewInMemorySettingsStore()
	require.NoError(t, settingsRepo.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
		Value: map[string]interface{}{"enabled": enabled}, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))

	temporal := &fakeTemporal{started: map[string]tmodels.RevenueRecognitionInput{}}
	return NewRunService(temporal, nil, contracts, customers, settingsRepo).(*runService), temporal
}

func TestStartRun(t *testing.T) {
	ctx := testutil.SetupContext()
	env := types.GetEnvironmentID(ctx)
	tests := []struct {
		name       string
		req        dto.StartRevenueRecognitionRunRequest
		disabled   bool
		wantID     string
		wantInput  tmodels.RevenueRecognitionInput
		wantErr    func(error) bool
		startTwice bool
	}{
		{name: "the environment", wantID: "revenue-recognition-run-" + env,
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env}},
		{name: "one contract", req: dto.StartRevenueRecognitionRunRequest{ContractID: "contract_1"}, wantID: "revenue-recognition-run-" + env + "-contract-contract_1",
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, ContractID: "contract_1"}},
		{name: "one customer", req: dto.StartRevenueRecognitionRunRequest{CustomerID: "cust_1"}, wantID: "revenue-recognition-run-" + env + "-customer-cust_1",
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, CustomerID: "cust_1"}},
		{name: "both a contract and a customer", req: dto.StartRevenueRecognitionRunRequest{ContractID: "contract_1", CustomerID: "cust_1"}, wantErr: ierr.IsValidation},
		{name: "revenue recognition off", disabled: true, wantErr: ierr.IsValidation},
		{name: "a contract of another environment", req: dto.StartRevenueRecognitionRunRequest{ContractID: "contract_other"}, wantErr: ierr.IsNotFound},
		{name: "a run already going for the scope", startTwice: true, wantErr: ierr.IsAlreadyExists},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, temporal := newRunFixture(t, !tt.disabled)
			if tt.startTwice {
				_, err := svc.StartRun(ctx, &tt.req)
				require.NoError(t, err)
			}

			resp, err := svc.StartRun(ctx, &tt.req)
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, resp.WorkflowID)
			require.Equal(t, dto.RevenueRecognitionRunStatusQueued, resp.Status)
			require.Equal(t, tt.wantInput, temporal.started[tt.wantID])
		})
	}
}

func TestGetRun(t *testing.T) {
	ctx := testutil.SetupContext()
	own := "revenue-recognition-run-" + types.GetEnvironmentID(ctx) + "-contract-contract_1"
	describe := func(status enums.WorkflowExecutionStatus, activities ...*workflow.PendingActivityInfo) *workflowservice.DescribeWorkflowExecutionResponse {
		return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflow.WorkflowExecutionInfo{Status: status}, PendingActivities: activities}
	}
	tests := []struct {
		name       string
		workflowID string
		described  *workflowservice.DescribeWorkflowExecutionResponse
		want       dto.RevenueRecognitionRunStatus
		wantErr    func(error) bool
	}{
		{name: "running, its activity not yet picked up", workflowID: own, described: describe(enums.WORKFLOW_EXECUTION_STATUS_RUNNING), want: dto.RevenueRecognitionRunStatusQueued},
		{name: "running", workflowID: own, described: describe(enums.WORKFLOW_EXECUTION_STATUS_RUNNING,
			&workflow.PendingActivityInfo{State: enums.PENDING_ACTIVITY_STATE_STARTED}), want: dto.RevenueRecognitionRunStatusRunning},
		{name: "completed", workflowID: own, described: describe(enums.WORKFLOW_EXECUTION_STATUS_COMPLETED), want: dto.RevenueRecognitionRunStatusCompleted},
		{name: "failed", workflowID: own, described: describe(enums.WORKFLOW_EXECUTION_STATUS_FAILED), want: dto.RevenueRecognitionRunStatusFailed},
		{name: "another environment's run", workflowID: "revenue-recognition-run-env_other", described: describe(enums.WORKFLOW_EXECUTION_STATUS_COMPLETED), wantErr: ierr.IsNotFound},
		{name: "no such run", workflowID: own, wantErr: ierr.IsNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, temporal := newRunFixture(t, true)
			temporal.described = tt.described

			resp, err := svc.GetRun(ctx, tt.workflowID, "run_1")
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, resp.Status)
			require.Equal(t, "run_1", temporal.describedID, "describes the requested run")
		})
	}
}

func TestRunService_Recalculate(t *testing.T) {
	ctx := testutil.SetupContext()
	env := types.GetEnvironmentID(ctx)
	asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		req       dto.RecalculateRevenueRecognitionRequest
		disabled  bool
		startRun  bool
		wantID    string
		wantInput tmodels.RevenueRecognitionInput
		wantErr   func(error) bool
	}{
		{name: "whole environment", wantID: "revenue-recognition-run-" + env,
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, Recalculate: true}},
		{name: "one contract as of a date", req: dto.RecalculateRevenueRecognitionRequest{ContractID: "contract_1", AsOf: &asOf},
			wantID:    "revenue-recognition-run-" + env + "-contract-contract_1",
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, ContractID: "contract_1", AsOf: &asOf, Recalculate: true}},
		{name: "one customer", req: dto.RecalculateRevenueRecognitionRequest{CustomerID: "cust_1"}, wantID: "revenue-recognition-run-" + env + "-customer-cust_1",
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, CustomerID: "cust_1", Recalculate: true}},
		{name: "both contract and customer rejected", req: dto.RecalculateRevenueRecognitionRequest{ContractID: "contract_1", CustomerID: "cust_1"}, wantErr: ierr.IsValidation},
		{name: "a future as_of rejected", req: dto.RecalculateRevenueRecognitionRequest{AsOf: lo.ToPtr(clock.Now().Add(time.Hour))}, wantErr: ierr.IsValidation},
		{name: "revrec disabled rejected", disabled: true, wantErr: ierr.IsValidation},
		{name: "unknown contract returns not found", req: dto.RecalculateRevenueRecognitionRequest{ContractID: "contract_missing"}, wantErr: ierr.IsNotFound},
		{name: "unknown customer returns not found", req: dto.RecalculateRevenueRecognitionRequest{CustomerID: "cust_missing"}, wantErr: ierr.IsNotFound},
		{name: "a run already going for the scope", startRun: true, wantErr: ierr.IsAlreadyExists},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, temporal := newRunFixture(t, !tt.disabled)
			if tt.startRun {
				_, err := svc.StartRun(ctx, &dto.StartRevenueRecognitionRunRequest{})
				require.NoError(t, err)
			}

			resp, err := svc.Recalculate(ctx, &tt.req)
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, resp.WorkflowID)
			require.Equal(t, dto.RevenueRecognitionRunStatusQueued, resp.Status)
			require.Equal(t, tt.wantInput, temporal.started[tt.wantID])
		})
	}
}
