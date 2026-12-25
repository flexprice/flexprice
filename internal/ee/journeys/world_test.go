package journeys

import (
	"context"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	alertActivities "github.com/flexprice/flexprice/internal/temporal/activities/alerts"
	cronActivities "github.com/flexprice/flexprice/internal/temporal/activities/cron"
	invoiceActivities "github.com/flexprice/flexprice/internal/temporal/activities/invoice"
	planActivities "github.com/flexprice/flexprice/internal/temporal/activities/plan"
	subscriptionActivities "github.com/flexprice/flexprice/internal/temporal/activities/subscription"
	temporalclient "github.com/flexprice/flexprice/internal/temporal/client"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/temporal/workflows"
	invoiceWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/invoice"
	subscriptionWorkflows "github.com/flexprice/flexprice/internal/temporal/workflows/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/activity"
	temporallog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/testsuite"
)

const environmentID = "env_journeys"

// startableWorkflows are the workflows services and activities start while a journey runs.
var startableWorkflows = map[types.TemporalWorkflowType]any{
	types.TemporalProcessSubscriptionBillingWorkflow: subscriptionWorkflows.ProcessSubscriptionBillingWorkflow,
	types.TemporalProcessInvoiceWorkflow:             invoiceWorkflows.ProcessInvoiceWorkflow,
	types.TemporalFinalizeDraftInvoiceWorkflow:       invoiceWorkflows.FinalizeDraftInvoiceWorkflow,
	types.TemporalPriceSyncV2Workflow:                workflows.PriceSyncV2Workflow,
}

// schedules are the production schedules a journey runs, in this order.
var schedules = []types.ScheduleID{
	types.ScheduleIDSubscriptionBilling,
	types.ScheduleIDCreditGrantProcessing,
	types.ScheduleIDWalletCreditExpiry,
	types.ScheduleIDDraftInvoiceFinalization,
	types.ScheduleIDSubscriptionTrialEndDue,
	types.ScheduleIDBillingInstalmentsDue,
	types.ScheduleIDCheckoutSessionExpiry,
}

// world is one customer's story on the real services and Temporal workflows, over the in-memory stores. It lives
// in a synctest bubble, so the clock moves only when the story calls advanceTo.
type world struct {
	testutil.BaseServiceTestSuite
	ctx        context.Context
	params     service.ServiceParams
	activities []any
	starts     []workflowStart
}

type workflowStart struct {
	id       string
	due      time.Time
	workflow any
	args     []any
}

// temporalStub hands workflow starts to the running journey. The Temporal service is a process-wide singleton, so
// journeys do not run in parallel.
type temporalStub struct {
	temporalclient.TemporalClient
}

type startedRun struct {
	models.WorkflowRun
	id string
}

var current *world

func (r startedRun) GetID() string    { return r.id }
func (r startedRun) GetRunID() string { return r.id }

func (temporalStub) StartWorkflow(_ context.Context, options models.StartWorkflowOptions, workflow any, args ...any) (models.WorkflowRun, error) {
	return current.enqueue(options, workflow.(types.TemporalWorkflowType), args)
}

func TestMain(m *testing.M) {
	temporalservice.InitializeGlobalTemporalService(
		temporalStub{}, nil, logger.NewNoopLogger(), nil, &config.TemporalConfig{}, config.WorkflowsConfig{},
	)
	os.Exit(m.Run())
}

// journey runs story from midnight UTC on the start date.
func journey(t *testing.T, start string, story func(w *world)) {
	// The stores' background goroutines never exit, and a bubble waits for every goroutine started inside it.
	w := &world{}
	w.SetT(t)
	w.SetupSuite()
	w.SetupTest()

	synctest.Test(t, func(t *testing.T) {
		synctest.Sleep(time.Until(date(start)))
		w.SetT(t)
		w.WithEnvironment(environmentID)
		w.ctx = w.GetContext()
		w.params = serviceParams(t, w)
		w.activities = activities(w.params)
		current = w
		w.createEnvironment()

		story(w)
	})
}

// createEnvironment stores the tenant and environment the cross-tenant schedules look for.
func (w *world) createEnvironment() {
	w.Require().NoError(w.params.TenantRepo.Create(w.ctx, &tenant.Tenant{
		ID:     types.GetTenantID(w.ctx),
		Name:   "Journeys",
		Status: types.StatusPublished,
	}))
	w.Require().NoError(w.params.EnvironmentRepo.Create(w.ctx, &environment.Environment{
		ID:        environmentID,
		Name:      "Production",
		Type:      types.EnvironmentProduction,
		BaseModel: types.GetDefaultBaseModel(w.ctx),
	}))
}

// date parses a calendar day such as "2026-01-31" as midnight UTC.
func date(day string) time.Time {
	at, err := time.Parse(time.DateOnly, day)
	if err != nil {
		panic(err)
	}
	return at
}

// serviceParams fills every repository the suite has a store for, matching fields by type.
func serviceParams(t *testing.T, w *world) service.ServiceParams {
	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelError}})
	require.NoError(t, err)
	w.GetConfig().EntitlementGrants.RefreshOnRead = true // the production default
	params := service.ServiceParams{
		Logger:              log,
		Config:              w.GetConfig(),
		DB:                  w.GetDB(),
		PDFGenerator:        w.GetPDFGenerator(),
		Locker:              w.GetLocker(),
		EventPublisher:      w.GetPublisher(),
		WebhookPublisher:    w.GetWebhookPublisher(),
		ProrationCalculator: w.GetCalculator(),
		IntegrationFactory:  w.GetIntegrationFactory(),
	}

	stores := reflect.ValueOf(w.GetStores())
	target := reflect.ValueOf(&params).Elem()
	for i := range stores.NumField() {
		for j := range target.NumField() {
			if stores.Field(i).Type() == target.Field(j).Type() {
				target.Field(j).Set(stores.Field(i))
			}
		}
	}
	require.NotNil(t, params.SubRepo)
	return params
}

func activities(params service.ServiceParams) []any {
	subscriptions := service.NewSubscriptionService(params)
	return []any{
		subscriptionActivities.NewSubscriptionActivities(subscriptions),
		subscriptionActivities.NewBillingActivities(subscriptions, params, params.Logger),
		invoiceActivities.NewInvoiceActivities(params, params.Logger),
		cronActivities.NewCreditGrantActivities(service.NewCreditGrantService(params), params.Logger),
		cronActivities.NewSubscriptionCronActivities(subscriptions, params.Logger),
		cronActivities.NewCommitmentCronActivities(service.NewCommitmentService(params), params.Logger),
		cronActivities.NewCheckoutSessionExpiryActivities(service.NewCheckoutSessionService(params), params.Logger),
		planActivities.NewPlanActivities(service.NewPlanService(params), params.Logger),
		alertActivities.NewAlertActivities(params, params.Logger),
		cronActivities.NewWalletCreditExpiryActivities(
			service.NewWalletService(params),
			service.NewTenantService(params),
			service.NewEnvironmentService(params.EnvironmentRepo, nil, nil, params),
			params.Logger,
		),
	}
}

// Production runs its schedules every few minutes. A journey runs them twice a day: moments after midnight, when a
// period that ended is renewed, and after the default two hour finalization delay, when its invoice is issued.
const (
	renewalRun  = 2 * time.Minute
	issuanceRun = 3 * time.Hour
)

// advanceTo moves the clock to midnight as day begins, before that day's schedules, running everything due on the way.
func (w *world) advanceTo(day string) {
	target := date(day)
	for clock.Now().Before(target) {
		w.renewalRun()
		w.runSchedulesAt(issuanceRun)
		w.runStarted(w.today().AddDate(0, 0, 1))
	}
}

// renewalRun runs only the first schedules of the day. A period that ended at midnight then has a draft invoice that
// is not issued yet.
func (w *world) renewalRun() { w.runSchedulesAt(renewalRun) }

func (w *world) today() time.Time { return clock.Now().Truncate(24 * time.Hour) }

// runSchedulesAt runs the schedules at the time of day, unless it has passed.
func (w *world) runSchedulesAt(timeOfDay time.Duration) {
	at := w.today().Add(timeOfDay)
	if !clock.Now().Before(at) {
		return
	}

	w.runStarted(at)
	configs := temporalservice.AllTemporalScheduleConfigs()
	for _, id := range schedules {
		i := slices.IndexFunc(configs, func(c types.ScheduleConfig) bool { return c.ID == id })
		w.Require().GreaterOrEqual(i, 0, "schedule %s is not declared", id)
		w.run(configs[i].Workflow, configs[i].Input)
	}
	w.runStarted(at)
}

func (w *world) enqueue(options models.StartWorkflowOptions, workflowType types.TemporalWorkflowType, args []any) (models.WorkflowRun, error) {
	fn, ok := startableWorkflows[workflowType]
	if !ok {
		w.T().Errorf("a service started %s, which journeys do not run; add it to startableWorkflows", workflowType)
		return startedRun{id: options.ID}, nil
	}
	for _, waiting := range w.starts {
		if waiting.id == options.ID {
			return nil, serviceerror.NewWorkflowExecutionAlreadyStarted("already running", "", options.ID)
		}
	}
	w.starts = append(w.starts, workflowStart{
		id:       options.ID,
		due:      clock.Now().Add(options.StartDelay),
		workflow: fn,
		args:     args,
	})
	return startedRun{id: options.ID}, nil
}

// runStarted moves the clock to the instant, running each started workflow when it falls due.
func (w *world) runStarted(until time.Time) {
	for len(w.starts) > 0 {
		next := slices.MinFunc(w.starts, func(a, b workflowStart) int { return a.due.Compare(b.due) })
		if next.due.After(until) {
			break
		}
		synctest.Sleep(time.Until(next.due))
		w.run(next.workflow, next.args...)
		w.starts = slices.DeleteFunc(w.starts, func(start workflowStart) bool { return start.id == next.id })
	}
	synctest.Sleep(time.Until(until))
}

// run executes one workflow with its real activities and fails the journey when the workflow fails.
func (w *world) run(workflow any, args ...any) {
	var suite testsuite.WorkflowTestSuite
	suite.SetLogger(temporallog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
	env := suite.NewTestWorkflowEnvironment()
	env.SetStartTime(clock.Now())
	for _, group := range w.activities {
		env.RegisterActivityWithOptions(group, activity.RegisterOptions{SkipInvalidStructFunctions: true})
	}

	env.ExecuteWorkflow(workflow, args...)
	w.Require().True(env.IsWorkflowCompleted())
	w.Require().NoError(env.GetWorkflowError())
}
