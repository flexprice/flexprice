package events

import (
	"context"
	"errors"
	"testing"
	"time"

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
	"go.temporal.io/sdk/testsuite"
)

var eventDeletionInput = models.EventDeletionWorkflowInput{
	TenantID:      "tenant_1",
	EnvironmentID: "env_1",
	UserID:        "user_1",
	RequestID:     "req_1",
}

func boolStub(context.Context, models.EventDeletionWorkflowInput) (bool, error) { return false, nil }
func errStub(context.Context, models.EventDeletionWorkflowInput) error          { return nil }
func verifyStub(context.Context, models.EventDeletionWorkflowInput) (*eventsActivities.VerifyResult, error) {
	return nil, nil
}
func noteStub(context.Context, eventsActivities.NoteFailureInput) error { return nil }

func newEventDeletionEnv() *testsuite.TestWorkflowEnvironment {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	register := func(fn interface{}, name string) {
		env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
	}
	register(boolStub, ActivityEventDeletionClaim)
	register(boolStub, ActivityEventDeletionRecord)
	register(errStub, ActivityEventDeletionMeterUsage)
	register(errStub, ActivityEventDeletionEvents)
	register(verifyStub, ActivityEventDeletionVerify)
	register(errStub, ActivityEventDeletionRecomputeDrafts)
	register(errStub, ActivityEventDeletionComplete)
	register(errStub, ActivityEventDeletionRecheck)
	register(noteStub, ActivityEventDeletionNoteFailure)
	register(errStub, ActivityEventDeletionFailUnclaimed)
	return env
}

// Register overrides before calling.
func stubHappyPath(env *testsuite.TestWorkflowEnvironment) {
	env.OnActivity(ActivityEventDeletionClaim, mock.Anything, mock.Anything).Return(true, nil)
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, mock.Anything).Return(false, nil)
	env.OnActivity(ActivityEventDeletionMeterUsage, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, mock.Anything).Return(&eventsActivities.VerifyResult{Passed: true}, nil)
	env.OnActivity(ActivityEventDeletionRecomputeDrafts, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionComplete, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionRecheck, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(ActivityEventDeletionFailUnclaimed, mock.Anything, mock.Anything).Return(nil)
}

func TestEventDeletionWorkflow_HappyPath(t *testing.T) {
	env := newEventDeletionEnv()

	var completeAt, recheckAt time.Time
	env.OnActivity(ActivityEventDeletionComplete, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { completeAt = env.Now() }).
		Return(nil)
	env.OnActivity(ActivityEventDeletionRecheck, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { recheckAt = env.Now() }).
		Return(nil)

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecheck, 1)
	require.GreaterOrEqual(t, recheckAt.Sub(completeAt), time.Hour)
}

func TestEventDeletionWorkflow_ClaimTimesOut(t *testing.T) {
	env := newEventDeletionEnv()
	env.OnActivity(ActivityEventDeletionClaim, mock.Anything, mock.Anything).Return(false, nil)

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityEventDeletionClaim, 13)
	env.AssertNumberOfCalls(t, ActivityEventDeletionFailUnclaimed, 1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecord, 0)
}

func TestEventDeletionWorkflow_ClaimErrorsFailUnclaimed(t *testing.T) {
	env := newEventDeletionEnv()
	env.OnActivity(ActivityEventDeletionClaim, mock.Anything, mock.Anything).Return(false, errors.New("worker outage"))

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityEventDeletionFailUnclaimed, 1)
	env.AssertNumberOfCalls(t, ActivityEventDeletionRecord, 0)
}

func TestEventDeletionWorkflow_WaitsAfterClaim(t *testing.T) {
	env := newEventDeletionEnv()

	var claimedAt, recordAt time.Time
	env.OnActivity(ActivityEventDeletionClaim, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { claimedAt = env.Now() }).
		Return(true, nil)
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { recordAt = env.Now() }).
		Return(false, nil)

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.NoError(t, env.GetWorkflowError())
	require.GreaterOrEqual(t, recordAt.Sub(claimedAt), 30*time.Second)
}

func TestEventDeletionWorkflow_RecordRefused(t *testing.T) {
	env := newEventDeletionEnv()
	env.OnActivity(ActivityEventDeletionRecord, mock.Anything, mock.Anything).Return(true, nil)

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityEventDeletionMeterUsage, 0)
	env.AssertNumberOfCalls(t, ActivityEventDeletionEvents, 0)
}

func TestEventDeletionWorkflow_VerifyLoopsThenHolds(t *testing.T) {
	env := newEventDeletionEnv()
	env.OnActivity(ActivityEventDeletionVerify, mock.Anything, mock.Anything).Return(&eventsActivities.VerifyResult{Passed: false}, nil)
	env.OnActivity(ActivityEventDeletionNoteFailure, mock.Anything, mock.Anything).Return(nil)

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	env.AssertNumberOfCalls(t, ActivityEventDeletionVerify, 3)
	env.AssertNumberOfCalls(t, ActivityEventDeletionMeterUsage, 3)
	env.AssertNumberOfCalls(t, ActivityEventDeletionEvents, 3)
	env.AssertNumberOfCalls(t, ActivityEventDeletionComplete, 0)
	env.AssertCalled(t, ActivityEventDeletionNoteFailure, mock.Anything, eventsActivities.NoteFailureInput{
		EventDeletionWorkflowInput: eventDeletionInput,
		Step:                       types.EventDeletionStepVerifying,
		Code:                       "VERIFY_EXHAUSTED",
	})
}

func TestEventDeletionWorkflow_DeleteRetriesUntilSuccess(t *testing.T) {
	env := newEventDeletionEnv()
	attempts := 0
	env.OnActivity(ActivityEventDeletionEvents, mock.Anything, mock.Anything).
		Return(func(context.Context, models.EventDeletionWorkflowInput) error {
			attempts++
			if attempts <= 2 {
				return errors.New("transient")
			}
			return nil
		})

	stubHappyPath(env)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, 3, attempts)
	env.AssertNumberOfCalls(t, ActivityEventDeletionComplete, 1)
}

type validationFailingService struct {
	service.EventDeletionService
	deleteCalls int
	noted       []string
}

func (f *validationFailingService) Claim(context.Context, string) (bool, error) { return true, nil }

func (f *validationFailingService) Record(context.Context, string) (bool, error) { return false, nil }

func (f *validationFailingService) DeleteFrom(context.Context, string, events.DeletionTable) error {
	f.deleteCalls++
	return ierr.NewError("draft edited").Mark(ierr.ErrValidation)
}

func (f *validationFailingService) NoteFailure(_ context.Context, _ string, _ types.EventDeletionStep, code string) error {
	f.noted = append(f.noted, code)
	return nil
}

func TestEventDeletionWorkflow_PermanentErrorStopsAfterOneAttempt(t *testing.T) {
	svc := &validationFailingService{}
	acts := eventsActivities.NewEventDeletionActivities(svc, logger.NewNoopLogger())

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivity(acts)
	env.ExecuteWorkflow(EventDeletionWorkflow, eventDeletionInput)

	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
	require.Equal(t, 1, svc.deleteCalls)
	require.Equal(t, []string{string(ierr.ErrCodeValidation)}, svc.noted)
}
