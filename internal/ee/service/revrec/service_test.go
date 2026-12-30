package revrec

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	accountingperiodsvc "github.com/flexprice/flexprice/internal/ee/service/accountingperiod"
	journalsvc "github.com/flexprice/flexprice/internal/ee/service/journal"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	tmodels "github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
)

type stubRecognizer struct {
	mu         sync.Mutex
	kind       RecognizerKind
	units      []string
	recognized []string
	entries    map[string][]*domainJournal.Entry
	fail       string
}

func (s *stubRecognizer) Kind() RecognizerKind { return s.kind }
func (s *stubRecognizer) Units(context.Context, UnitFilter) ([]string, error) {
	return s.units, nil
}
func (s *stubRecognizer) Recognize(_ context.Context, id string, _ time.Time, _ RecognizeOptions) ([]*domainJournal.Entry, error) {
	s.mu.Lock()
	s.recognized = append(s.recognized, id)
	s.mu.Unlock()
	if id == s.fail {
		return nil, errors.New("recognize failed")
	}
	return s.entries[id], nil
}

func TestRunRecognitionGoesOnAfterAFailedUnit(t *testing.T) {
	ctx := testutil.SetupContext()
	settingsStore := testutil.NewInMemorySettingsStore()
	require.NoError(t, settingsStore.Create(ctx, &settings.Setting{
		ID:            "setting_revrec",
		Key:           types.SettingKeyRevenueRecognitionConfig,
		Value:         map[string]any{"enabled": true},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	journal := journalsvc.NewJournalService(testutil.NewInMemoryJournalStore(periodStore), accountingperiodsvc.NewAccountingPeriodService(periodStore))
	cRec := &stubRecognizer{kind: RecognizerKindContract, units: []string{"c_1", "c_2"}, fail: "c_1"}
	iRec := &stubRecognizer{kind: RecognizerKindInvoice, units: []string{"inv_1", "inv_2"}}
	svc := &revenueRecognitionService{db: testutil.NewMockPostgresClient(nil), recognizers: []Recognizer{cRec, iRec}, journalService: journal, settingsRepo: settingsStore}

	err := svc.RunRecognition(ctx, RecognitionRunRequest{AsOf: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), Scope: domainJournal.Scope{EnvironmentID: types.GetEnvironmentID(ctx)}})
	require.ErrorContains(t, err, "contract c_1")
	require.ErrorIs(t, err, domainJournal.ErrUnitFailed)
	require.ElementsMatch(t, []string{"c_1", "c_2"}, cRec.recognized)
	require.ElementsMatch(t, []string{"inv_1", "inv_2"}, iRec.recognized)
}

func TestRecognitionService_ForecastCombinesAllRecognizers(t *testing.T) {
	ctx := testutil.SetupContext()
	asOf := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	makeEntry := func(srcType types.RevRecEntityType, srcID string, amount int64) *domainJournal.Entry {
		return domainJournal.NewBuilder(nil).
			WithEventType(types.JournalEventRevenueEarned).
			WithSource(srcType, srcID).
			WithBusinessDate(time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)).
			WithCurrency("usd").
			WithEntryStatus(types.JournalEntryStatusDraft).
			WithLines(domainJournal.LinesFrom([]domainJournal.Posting{
				{Account: types.LedgerAccountDeferredRevenue, Amount: decimal.NewFromInt(-amount)},
				{Account: types.LedgerAccountRevenue, Amount: decimal.NewFromInt(amount)},
			})).
			Build()
	}

	cRec := &stubRecognizer{
		kind:    RecognizerKindContract,
		units:   []string{"c_1"},
		entries: map[string][]*domainJournal.Entry{"c_1": {makeEntry(types.RevRecEntityTypePOB, "pob_1", 100)}},
	}
	iRec := &stubRecognizer{
		kind:    RecognizerKindInvoice,
		units:   []string{"inv_1"},
		entries: map[string][]*domainJournal.Entry{"inv_1": {makeEntry(types.RevRecEntityTypeInvoice, "inv_1", 50)}},
	}

	periodStore := testutil.NewInMemoryAccountingPeriodStore()
	store := testutil.NewInMemoryJournalStore(periodStore)
	journal := journalsvc.NewJournalService(store, accountingperiodsvc.NewAccountingPeriodService(periodStore))

	svc := &revenueRecognitionService{db: testutil.NewMockPostgresClient(nil), recognizers: []Recognizer{cRec, iRec}, journalService: journal}
	got, err := svc.Forecast(ctx, ForecastRequest{Filter: UnitFilter{Currency: "usd"}, AsOf: asOf})
	require.NoError(t, err)
	require.Len(t, got, 2)

	saved, err := store.InMemoryStore.List(ctx, nil, nil, nil)
	require.NoError(t, err)
	require.Empty(t, saved, "Forecast never writes to the ledger")
}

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

func newRunFixture(t *testing.T, setting map[string]interface{}) (*revenueRecognitionService, *fakeTemporal) {
	ctx := testutil.SetupContext()
	contracts := testutil.NewInMemoryContractStore()
	require.NoError(t, contracts.Create(ctx, domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusActive).
		WithStatus(types.StatusPublished).Build()))
	customers := testutil.NewInMemoryCustomerStore()
	require.NoError(t, customers.Create(ctx, &customer.Customer{ID: "cust_1", BaseModel: types.GetDefaultBaseModel(ctx)}))
	settingsRepo := testutil.NewInMemorySettingsStore()
	require.NoError(t, settingsRepo.Create(ctx, &settings.Setting{ID: "setting_revrec", Key: types.SettingKeyRevenueRecognitionConfig,
		Value: setting, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}))

	temporal := &fakeTemporal{started: map[string]tmodels.RevenueRecognitionInput{}}
	return &revenueRecognitionService{temporal: temporal, contractRepo: contracts, customerRepo: customers, settingsRepo: settingsRepo}, temporal
}

func TestGetRecognition(t *testing.T) {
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
			svc, temporal := newRunFixture(t, map[string]interface{}{"enabled": true})
			temporal.described = tt.described

			resp, err := svc.GetRecognition(ctx, tt.workflowID, "run_1")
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

func TestStartRecognition(t *testing.T) {
	ctx := testutil.SetupContext()
	env := types.GetEnvironmentID(ctx)
	tests := []struct {
		name      string
		req       dto.RecognizeRevenueRequest
		setting   map[string]interface{}
		globalOn  bool
		startRun  bool
		wantID    string
		wantInput tmodels.RevenueRecognitionInput
		wantErr   func(error) bool
	}{
		{name: "whole environment", wantID: "revenue-recognition-run-" + env,
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env}},
		{name: "one contract", req: dto.RecognizeRevenueRequest{ContractID: "contract_1"},
			wantID:    "revenue-recognition-run-" + env + "-contract-contract_1",
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, ContractID: "contract_1"}},
		{name: "one customer", req: dto.RecognizeRevenueRequest{CustomerID: "cust_1"}, wantID: "revenue-recognition-run-" + env + "-customer-cust_1",
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env, CustomerID: "cust_1"}},
		{name: "both contract and customer rejected", req: dto.RecognizeRevenueRequest{ContractID: "contract_1", CustomerID: "cust_1"}, wantErr: ierr.IsValidation},
		{name: "revrec disabled rejected", setting: map[string]interface{}{"enabled": false}, globalOn: true, wantErr: ierr.IsValidation},
		{name: "only a method stored, global switch off", setting: map[string]interface{}{"amortization_method": "daily"}, wantErr: ierr.IsValidation},
		{name: "only a method stored, global switch on", setting: map[string]interface{}{"amortization_method": "daily"}, globalOn: true,
			wantID:    "revenue-recognition-run-" + env,
			wantInput: tmodels.RevenueRecognitionInput{TenantID: types.GetTenantID(ctx), EnvironmentID: env}},
		{name: "unknown contract returns not found", req: dto.RecognizeRevenueRequest{ContractID: "contract_missing"}, wantErr: ierr.IsNotFound},
		{name: "unknown customer returns not found", req: dto.RecognizeRevenueRequest{CustomerID: "cust_missing"}, wantErr: ierr.IsNotFound},
		{name: "a run already going for the scope", startRun: true, wantErr: ierr.IsAlreadyExists},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setting == nil {
				tt.setting = map[string]interface{}{"enabled": true}
			}
			svc, temporal := newRunFixture(t, tt.setting)
			svc.config = &config.Configuration{FeatureConfigs: config.FeatureConfigs{types.FeatureFlagRevRec: {Enabled: tt.globalOn}}}
			if tt.startRun {
				_, err := svc.StartRecognition(ctx, &dto.RecognizeRevenueRequest{})
				require.NoError(t, err)
			}

			resp, err := svc.StartRecognition(ctx, &tt.req)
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
