package events

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	eventsActivities "github.com/flexprice/flexprice/internal/temporal/activities/events"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func deletionInput(requestID string) models.EventDeletionWorkflowInput {
	return models.EventDeletionWorkflowInput{
		TenantID:      "tenant_1",
		EnvironmentID: "env_1",
		UserID:        "user_1",
		RequestID:     requestID,
	}
}

var (
	firstInput  = deletionInput("req_1")
	secondInput = deletionInput("req_2")
)

func listStub(context.Context) (*models.EventDeletionPending, error) { return nil, nil }
func boolStub(context.Context, models.EventDeletionWorkflowInput) (bool, error) {
	return false, nil
}
func errStub(context.Context, models.EventDeletionWorkflowInput) error { return nil }
func verifyStub(context.Context, models.EventDeletionWorkflowInput) (*eventsActivities.VerifyResult, error) {
	return nil, nil
}
func noteStub(context.Context, eventsActivities.NoteFailureInput) error { return nil }

func newEventDeletionEnv() *testsuite.TestWorkflowEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	register := func(fn interface{}, name string) {
		env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
	}
	register(listStub, ActivityEventDeletionListPending)
	register(boolStub, ActivityEventDeletionRecord)
	register(errStub, ActivityEventDeletionMeterUsage)
	register(errStub, ActivityEventDeletionEvents)
	register(verifyStub, ActivityEventDeletionVerify)
	register(errStub, ActivityEventDeletionRecomputeDrafts)
	register(errStub, ActivityEventDeletionComplete)
	register(errStub, ActivityEventDeletionRecheck)
	register(noteStub, ActivityEventDeletionNoteFailure)
	return env
}

func stubHappyPath(env *testsuite.TestWorkflowEnvironment) {
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, mock.Anything).Return(false, nil)
	env.OnActivity(ActivityEventDeletionMeterUsage, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, mock.Anything).Return(&eventsActivities.VerifyResult{Passed: true}, nil)
	env.OnActivity(ActivityEventDeletionRecomputeDrafts, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionComplete, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionRecheck, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionNoteFailure, mock.Anything, mock.Anything).Return(nil)
}

func stubPending(env *testsuite.TestWorkflowEnvironment, pending *models.EventDeletionPending) {
	env.OnActivity(ActivityEventDeletionListPending, mock.Anything).Return(pending, nil)
}

// Register overrides first.
func runScheduler(env *testsuite.TestWorkflowEnvironment) {
	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionSchedulerWorkflow, models.EventDeletionSchedulerWorkflowInput{})
}

func requireRunCompleted(t *testing.T, env *testsuite.TestWorkflowEnvironment) {
	t.Helper()
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError(), "one request failing must not fail the run")
}

func assertCompleted(t *testing.T, env *testsuite.TestWorkflowEnvironment, calls int) {
	t.Helper()
	env.AssertNumberOfCalls(t, ActivityEventDeletionComplete, calls)
}

func noted(input models.EventDeletionWorkflowInput, step types.EventDeletionStep, code string) eventsActivities.NoteFailureInput {
	return eventsActivities.NoteFailureInput{EventDeletionWorkflowInput: input, Step: step, Code: code}
}

func TestEventDeletionScheduler_ProcessesPendingRequestEndToEnd(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{
		Deletions: []models.EventDeletionWorkflowInput{firstInput},
		Rechecks:  []models.EventDeletionWorkflowInput{secondInput},
	})

	var order []string
	record := func(name string) func(mock.Arguments) {
		return func(args mock.Arguments) {
			order = append(order, name+":"+args.Get(1).(models.EventDeletionWorkflowInput).RequestID)
		}
	}
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, mock.Anything).Run(record("record")).Return(false, nil)
	env.OnActivity(ActivityEventDeletionMeterUsage, mock.Anything, mock.Anything).Run(record("meter_usage")).Return(nil)
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, mock.Anything).Run(record("events")).Return(nil)
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, mock.Anything).Run(record("verify")).
		Return(&eventsActivities.VerifyResult{Passed: true}, nil)
	env.OnActivity(ActivityEventDeletionRecomputeDrafts, mock.Anything, mock.Anything).Run(record("recompute")).Return(nil)
	env.OnActivity(ActivityEventDeletionComplete, mock.Anything, mock.Anything).Run(record("complete")).Return(nil)
	env.OnActivity(ActivityEventDeletionRecheck, mock.Anything, mock.Anything).Run(record("recheck")).Return(nil)

	runScheduler(env)

	requireRunCompleted(t, env)
	require.Equal(t, []string{
		"record:req_1", "meter_usage:req_1", "events:req_1", "verify:req_1", "recompute:req_1", "complete:req_1",
		"recheck:req_2",
	}, order)
	env.AssertNumberOfCalls(t, ActivityEventDeletionNoteFailure, 0)
}

func TestEventDeletionScheduler_NothingPendingDoesNothing(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{})

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionListPending, 1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecord, 0)
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecheck, 0)
}

func TestEventDeletionScheduler_ListPendingFailureFailsTheRun(t *testing.T) {
	env := newEventDeletionEnv()
	env.OnActivity(ActivityEventDeletionListPending, mock.Anything).Return(nil, errors.New("database down"))

	runScheduler(env)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError(), "the next 30-minute tick lists again")
	env.AssertNumberOfCalls(t, ActivityEventDeletionListPending, eventDeletionBookkeepRetries)
}

func TestEventDeletionScheduler_RecordRefusedStopsThatRequestOnly(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput, secondInput}})
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, firstInput).Return(true, nil)
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, secondInput).Return(false, nil)

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionMeterUsage, 1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionEvents, 1)
	assertCompleted(t, env, 1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionNoteFailure, 0)
}

func TestEventDeletionScheduler_NonRetryableFailureIsNotedAndNextRequestRuns(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput, secondInput}})
	env.OnActivity(ActivityEventDeletionMeterUsage, mock.Anything, firstInput).
		Return(temporal.NewNonRetryableApplicationError("bad", string(ierr.ErrCodeValidation), nil))
	env.OnActivity(ActivityEventDeletionMeterUsage, mock.Anything, secondInput).Return(nil)

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionMeterUsage, 2)
	env.AssertNumberOfCalls(t, ActivityEventDeletionNoteFailure, 1)
	env.AssertCalled(t, ActivityEventDeletionNoteFailure, mock.Anything,
		noted(firstInput, types.EventDeletionStepDeletingMeterUsage, string(ierr.ErrCodeValidation)))
	env.AssertNumberOfCalls(t, ActivityEventDeletionEvents, 1)
	assertCompleted(t, env, 1)
}

func TestEventDeletionScheduler_RetriesAreCapped(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput, secondInput}})
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, firstInput).Return(errors.New("transient"))
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, secondInput).Return(nil)

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionEvents, eventDeletionStepAttempts+1)
	env.AssertCalled(t, ActivityEventDeletionNoteFailure, mock.Anything,
		noted(firstInput, types.EventDeletionStepDeletingEvents, eventDeletionActivityFailed))
	assertCompleted(t, env, 1)
}

func TestEventDeletionScheduler_RetriesUntilSuccess(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput}})
	attempts := 0
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, mock.Anything).
		Return(func(context.Context, models.EventDeletionWorkflowInput) error {
			attempts++
			if attempts <= 2 {
				return errors.New("transient")
			}
			return nil
		})

	runScheduler(env)

	requireRunCompleted(t, env)
	require.Equal(t, 3, attempts)
	assertCompleted(t, env, 1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionNoteFailure, 0)
}

func TestEventDeletionScheduler_AlreadyNotedFailureIsNotNotedAgain(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput}})
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, mock.Anything).
		Return(nil, temporal.NewNonRetryableApplicationError("invalid", eventsActivities.ErrTypeFailureNoted, nil))

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionNoteFailure, 0)
	assertCompleted(t, env, 0)
}

func TestEventDeletionScheduler_VerifyExhaustedLoopsThenMovesOn(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput, secondInput}})
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, firstInput).Return(&eventsActivities.VerifyResult{Passed: false}, nil)
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, secondInput).Return(&eventsActivities.VerifyResult{Passed: true}, nil)

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionVerify, eventDeletionVerifyPasses+1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionMeterUsage, eventDeletionVerifyPasses+1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionEvents, eventDeletionVerifyPasses+1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionNoteFailure, 1)
	env.AssertCalled(t, ActivityEventDeletionNoteFailure, mock.Anything,
		noted(firstInput, types.EventDeletionStepVerifying, eventDeletionVerifyExhausted))
	assertCompleted(t, env, 1)
}

func TestEventDeletionScheduler_DueRecheckRunsAndFailureDoesNotStopTheNext(t *testing.T) {
	env := newEventDeletionEnv()
	stubPending(env, &models.EventDeletionPending{Rechecks: []models.EventDeletionWorkflowInput{firstInput, secondInput}})
	env.OnActivity(ActivityEventDeletionRecheck, mock.Anything, firstInput).
		Return(temporal.NewNonRetryableApplicationError("bad", string(ierr.ErrCodeNotFound), nil))
	env.OnActivity(ActivityEventDeletionRecheck, mock.Anything, secondInput).Return(nil)

	runScheduler(env)

	requireRunCompleted(t, env)
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecheck, 2)
	env.AssertCalled(t, ActivityEventDeletionNoteFailure, mock.Anything,
		noted(firstInput, types.EventDeletionStepRechecking, string(ierr.ErrCodeNotFound)))
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecord, 0)
}

type validationFailingService struct {
	service.EventDeletionService
	deleteCalls int
	noted       []string
}

func (f *validationFailingService) Record(context.Context, string) (bool, error) { return false, nil }

func (f *validationFailingService) DeleteFrom(context.Context, string, events.DeletionTable) error {
	f.deleteCalls++
	return ierr.NewError("draft edited").Mark(ierr.ErrValidation)
}

func (f *validationFailingService) NoteFailure(_ context.Context, _ string, _ types.EventDeletionStep, code string) error {
	f.noted = append(f.noted, code)
	return nil
}

func TestEventDeletionScheduler_PermanentErrorStopsAfterOneAttempt(t *testing.T) {
	svc := &validationFailingService{}
	acts := eventsActivities.NewEventDeletionActivities(svc, nil, nil, logger.NewNoopLogger())

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivity(acts)
	stubPending(env, &models.EventDeletionPending{Deletions: []models.EventDeletionWorkflowInput{firstInput}})

	env.ExecuteWorkflow(EventDeletionSchedulerWorkflow, models.EventDeletionSchedulerWorkflowInput{})

	requireRunCompleted(t, env)
	require.Equal(t, 1, svc.deleteCalls)
	require.Equal(t, []string{string(ierr.ErrCodeValidation), string(ierr.ErrCodeValidation)}, svc.noted,
		"the activity notes the attempt, the workflow notes the give-up")
}
