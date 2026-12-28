package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	invoiceModels "github.com/flexprice/flexprice/internal/temporal/models/invoice"
	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	temporalService "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/testsuite"
)

// Global stub outlives tests; unarmed calls fail.
var errStubUnarmed = errors.New("temporal stub called without useStartErr")

var startErr = errStubUnarmed

// startedWorkflowArgs holds the arguments of every workflow start the stub received while armed.
var startedWorkflowArgs []interface{}

type stubClient struct {
	temporalclient.TemporalClient
}

type stubWorkflowRun struct {
	models.WorkflowRun
	id string
}

func (r stubWorkflowRun) GetID() string { return r.id }

func (stubClient) StartWorkflow(_ context.Context, options models.StartWorkflowOptions, _ interface{}, args ...interface{}) (models.WorkflowRun, error) {
	if startErr != nil {
		return nil, startErr
	}
	startedWorkflowArgs = append(startedWorkflowArgs, args...)
	return stubWorkflowRun{id: options.ID}, nil
}

func useStartErr(t *testing.T, err error) {
	temporalService.InitializeGlobalTemporalService(stubClient{}, nil, logger.NewNoopLogger(), nil, &config.TemporalConfig{}, config.WorkflowsConfig{})
	startErr = err
	startedWorkflowArgs = nil
	t.Cleanup(func() {
		startErr = errStubUnarmed
		startedWorkflowArgs = nil
	})
}

var errAlreadyStarted = serviceerror.NewWorkflowExecutionAlreadyStarted("running", "", "run_1")

func TestTriggerInvoiceWorkflowActivityAlreadyStarted(t *testing.T) {
	tests := []struct {
		name               string
		err                error
		invoiceConfig      map[string]interface{}
		wantFailedInvoices []string
	}{
		{"already started is skipped", errAlreadyStarted, nil, []string{}},
		{"other error fails", errors.New("boom"), nil, []string{"inv_1"}},
		{"auto_process off starts nothing", errors.New("must not start"), map[string]interface{}{"auto_process": false}, []string{}},
		{"auto_finalize off still starts", errors.New("boom"), map[string]interface{}{"auto_finalize": false}, []string{"inv_1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useStartErr(t, tt.err)
			store := testutil.NewInMemorySettingsStore()
			if tt.invoiceConfig != nil {
				require.NoError(t, store.Create(context.Background(), &settings.Setting{
					ID:            "setting_1",
					Key:           types.SettingKeyInvoiceConfig,
					Value:         tt.invoiceConfig,
					EnvironmentID: "env_1",
					BaseModel:     types.BaseModel{TenantID: "tenant_1", Status: types.StatusPublished},
				}))
			}
			// The invoice is not stored, so it waits the default hour.
			a := &BillingActivities{
				logger: logger.NewNoopLogger(),
				serviceParams: service.ServiceParams{
					SettingsRepo: store,
					InvoiceRepo:  testutil.NewInMemoryInvoiceStore(),
					Logger:       logger.NewNoopLogger(),
				},
			}

			out, err := a.TriggerInvoiceWorkflowActivity(context.Background(), invoiceModels.TriggerInvoiceWorkflowActivityInput{
				InvoiceIDs:    []string{"inv_1"},
				TenantID:      "tenant_1",
				EnvironmentID: "env_1",
			})
			require.NoError(t, err)
			require.Equal(t, tt.wantFailedInvoices, out.FailedInvoices)
			require.Equal(t, len(tt.wantFailedInvoices), out.FailedCount)
			require.Equal(t, 0, out.TriggeredCount)
		})
	}
}

type stubSubscriptionService struct {
	interfaces.SubscriptionService
}

func (stubSubscriptionService) GetSubscriptionsForBillingPeriodUpdate(_ context.Context, f *types.SubscriptionFilter) (*dto.ListSubscriptionsResponse, error) {
	if f.QueryFilter.Offset != nil && *f.QueryFilter.Offset > 0 {
		return &dto.ListSubscriptionsResponse{}, nil
	}
	return &dto.ListSubscriptionsResponse{Items: []*dto.SubscriptionResponse{
		{Subscription: &subscription.Subscription{ID: "sub_1", EnvironmentID: "env_1", CurrentPeriodStart: time.Now(), CurrentPeriodEnd: time.Now().Add(time.Hour), BaseModel: types.BaseModel{TenantID: "tenant_1"}}},
	}}, nil
}

func (stubSubscriptionService) ListEarlyCycleEnvironments(context.Context) ([]types.TenantEnvironment, error) {
	return []types.TenantEnvironment{{TenantID: "tenant_1", EnvironmentID: "env_1"}}, nil
}

var earlyCyclePeriodStart = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

func (stubSubscriptionService) ListEarlyCycleSubscriptions(context.Context) ([]*subscription.Subscription, error) {
	return []*subscription.Subscription{{
		ID:                 "sub_1",
		CurrentPeriodStart: earlyCyclePeriodStart,
		CurrentPeriodEnd:   earlyCyclePeriodStart.AddDate(0, 1, 0),
		BaseModel:          types.BaseModel{CreatedBy: "user_1"},
	}}, nil
}

func TestScheduleBillingActivityAlreadyStarted(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantIDs []string
	}{
		{"already started is skipped", errAlreadyStarted, nil},
		{"other error is not counted", errors.New("boom"), nil},
		{"success is counted", nil, []string{"sub_1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useStartErr(t, tt.err)
			a := &SubscriptionActivities{subscriptionService: stubSubscriptionService{}}

			var ts testsuite.WorkflowTestSuite
			env := ts.NewTestActivityEnvironment()
			env.RegisterActivity(a.ScheduleBillingActivity)

			val, err := env.ExecuteActivity(a.ScheduleBillingActivity, subscriptionModels.ScheduleSubscriptionBillingWorkflowInput{BatchSize: 10})
			require.NoError(t, err)
			var res subscriptionModels.ScheduleSubscriptionBillingWorkflowResult
			require.NoError(t, val.Get(&res))
			require.ElementsMatch(t, tt.wantIDs, res.SubscriptionIDs)
		})
	}
}

func TestScheduleEarlyCycleInvoicesActivityAlreadyStarted(t *testing.T) {
	started := subscriptionModels.ProcessSubscriptionBillingWorkflowInput{
		SubscriptionID: "sub_1",
		TenantID:       "tenant_1",
		EnvironmentID:  "env_1",
		UserID:         "user_1",
		PeriodStart:    earlyCyclePeriodStart,
		PeriodEnd:      earlyCyclePeriodStart.AddDate(0, 1, 0),
	}
	tests := []struct {
		name        string
		err         error
		wantStarted []interface{}
	}{
		{"already started is skipped", errAlreadyStarted, nil},
		{"other error does not fail the run", errors.New("boom"), nil},
		{"success starts the billing workflow in the subscription's environment", nil, []interface{}{started}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useStartErr(t, tt.err)
			a := &SubscriptionActivities{subscriptionService: stubSubscriptionService{}}

			var ts testsuite.WorkflowTestSuite
			env := ts.NewTestActivityEnvironment()
			env.RegisterActivity(a.ScheduleEarlyCycleInvoicesActivity)

			_, err := env.ExecuteActivity(a.ScheduleEarlyCycleInvoicesActivity)
			require.NoError(t, err)
			require.Equal(t, tt.wantStarted, startedWorkflowArgs)
		})
	}
}
