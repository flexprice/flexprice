package export

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	syncExport "github.com/flexprice/flexprice/internal/ee/service/sync/export"
	"github.com/flexprice/flexprice/internal/temporal/activities/export"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func getDetailsStub(context.Context, export.GetScheduledTaskDetailsInput) (*export.ScheduledTaskDetails, error) {
	return nil, nil
}

func createTaskStub(context.Context, export.CreateTaskInput) (*export.CreateTaskOutput, error) {
	return nil, nil
}

func updateStatusStub(context.Context, export.UpdateTaskStatusInput) error { return nil }

func exportDataStub(context.Context, export.ExportDataInput) (*export.ExportDataOutput, error) {
	return nil, nil
}

func exportToDestinationsStub(context.Context, export.ExportDataToDestinationsInput) (*export.ExportDataToDestinationsOutput, error) {
	return nil, nil
}

func completeTaskStub(context.Context, export.CompleteTaskInput) error { return nil }

func sendEmailsStub(context.Context, export.SendExportEmailsInput) (*export.SendExportEmailsOutput, error) {
	return nil, nil
}

func recordDeliveriesStub(context.Context, export.RecordDeliveriesInput) error { return nil }

func TestExecuteExportWorkflow_CopiesManagedCopyToExportInput(t *testing.T) {
	for _, managed := range []bool{true, false} {
		ts := &testsuite.WorkflowTestSuite{}
		env := ts.NewTestWorkflowEnvironment()
		register := func(fn any, name string) {
			env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
		}
		register(getDetailsStub, "GetScheduledTaskDetails")
		register(createTaskStub, "CreateTask")
		register(updateStatusStub, "UpdateTaskStatus")
		register(exportDataStub, "ExportData")
		register(completeTaskStub, "CompleteTask")
		register(sendEmailsStub, "SendExportEmails")
		register(recordDeliveriesStub, "RecordDeliveries")
		env.OnActivity("RecordDeliveries", mock.Anything, mock.Anything).Return(nil)

		env.OnActivity("GetScheduledTaskDetails", mock.Anything, mock.Anything).Return(&export.ScheduledTaskDetails{
			ScheduledTaskID: "st_1", TenantID: "t1", EnvID: "e1", Enabled: true,
			EntityType: types.ScheduledTaskEntityTypeEvents, ManagedCopy: managed,
			StartTime: time.Now().Add(-time.Hour), EndTime: time.Now(),
		}, nil)
		env.OnActivity("CreateTask", mock.Anything, mock.Anything).Return(&export.CreateTaskOutput{TaskID: "task_1"}, nil)
		env.OnActivity("UpdateTaskStatus", mock.Anything, mock.Anything).Return(nil)
		env.OnActivity("CompleteTask", mock.Anything, mock.Anything).Return(nil)

		var got export.ExportDataInput
		env.OnActivity("ExportData", mock.Anything, mock.Anything).Return(
			func(_ context.Context, in export.ExportDataInput) (*export.ExportDataOutput, error) {
				got = in
				return &export.ExportDataOutput{FileURL: "s3://b/k", RecordCount: 1}, nil
			})

		env.ExecuteWorkflow(ExecuteExportWorkflow, ExecuteExportWorkflowInput{ScheduledTaskID: "st_1", TenantID: "t1", EnvID: "e1"})

		require.True(t, env.IsWorkflowCompleted())
		require.NoError(t, env.GetWorkflowError())
		require.Equal(t, managed, got.ManagedCopy)
	}
}

func TestExecuteExportWorkflow_WaitsIngestionLagAfterWindowEnd(t *testing.T) {
	tests := []struct {
		name      string
		scheduled bool
		noSched   bool
		endOffset time.Duration
		wantWait  time.Duration
	}{
		{name: "scheduled run at window end", scheduled: true, endOffset: 0, wantWait: IngestionLag},
		{name: "scheduled run past lag", scheduled: true, endOffset: -IngestionLag, wantWait: 0},
		{name: "window ends later", scheduled: true, endOffset: time.Hour, wantWait: 0},
		{name: "legacy row without schedule", scheduled: true, noSched: true, endOffset: 0, wantWait: 0},
		{name: "force run", scheduled: false, endOffset: 0, wantWait: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := &testsuite.WorkflowTestSuite{}
			env := ts.NewTestWorkflowEnvironment()
			register := func(fn any, name string) {
				env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
			}
			register(getDetailsStub, "GetScheduledTaskDetails")
			register(createTaskStub, "CreateTask")
			register(updateStatusStub, "UpdateTaskStatus")
			register(exportDataStub, "ExportData")
			register(completeTaskStub, "CompleteTask")
			register(sendEmailsStub, "SendExportEmails")
			register(recordDeliveriesStub, "RecordDeliveries")
			env.OnActivity("RecordDeliveries", mock.Anything, mock.Anything).Return(nil)

			start := env.Now()
			if tt.scheduled {
				require.NoError(t, env.SetTypedSearchAttributesOnStart(temporal.NewSearchAttributes(temporalScheduledStartTimeKey.ValueSet(start))))
			}
			end := start.Add(tt.endOffset)
			env.OnActivity("GetScheduledTaskDetails", mock.Anything, mock.Anything).Return(&export.ScheduledTaskDetails{
				ScheduledTaskID: "st_1", TenantID: "t1", EnvID: "e1", Enabled: true,
				EntityType:  types.ScheduledTaskEntityTypeEvents,
				HasSchedule: !tt.noSched,
				StartTime:   end.Add(-time.Hour), EndTime: end,
			}, nil)
			env.OnActivity("CreateTask", mock.Anything, mock.Anything).Return(&export.CreateTaskOutput{TaskID: "task_1"}, nil)
			env.OnActivity("UpdateTaskStatus", mock.Anything, mock.Anything).Return(nil)
			env.OnActivity("CompleteTask", mock.Anything, mock.Anything).Return(nil)

			var exportedAt time.Time
			env.OnActivity("ExportData", mock.Anything, mock.Anything).Return(
				func(context.Context, export.ExportDataInput) (*export.ExportDataOutput, error) {
					exportedAt = env.Now()
					return &export.ExportDataOutput{FileURL: "s3://b/k", RecordCount: 1}, nil
				})

			env.ExecuteWorkflow(ExecuteExportWorkflow, ExecuteExportWorkflowInput{ScheduledTaskID: "st_1", TenantID: "t1", EnvID: "e1"})

			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tt.wantWait, exportedAt.Sub(start).Truncate(time.Second))
		})
	}
}

type deliveryRun struct {
	env      *testsuite.TestWorkflowEnvironment
	emailIn  []export.SendExportEmailsInput
	recorded []export.RecordDeliveriesInput
	statuses []export.UpdateTaskStatusInput
	// Returns the error for each UpdateTaskStatus call, given the 1-based count of calls with that status.
	statusErr   func(in export.UpdateTaskStatusInput, nth int) error
	completeErr error
	// Returned by RecordDeliveries when set.
	recordErr error
	// Overrides default activity result.
	results func(in export.ExportDataToDestinationsInput) (*export.ExportDataToDestinationsOutput, error)
	destIn  []export.ExportDataToDestinationsInput
	// Count of RecordDeliveries calls made before CompleteTask ran.
	recordedBeforeComplete int
}

func newDeliveryRun(details export.ScheduledTaskDetails, exportErr error, emailErr error) *deliveryRun {
	ts := &testsuite.WorkflowTestSuite{}
	r := &deliveryRun{env: ts.NewTestWorkflowEnvironment()}
	register := func(fn any, name string) {
		r.env.RegisterActivityWithOptions(fn, activity.RegisterOptions{Name: name})
	}
	register(getDetailsStub, "GetScheduledTaskDetails")
	register(createTaskStub, "CreateTask")
	register(updateStatusStub, "UpdateTaskStatus")
	register(exportDataStub, "ExportData")
	register(exportToDestinationsStub, "ExportDataToDestinations")
	register(completeTaskStub, "CompleteTask")
	register(sendEmailsStub, "SendExportEmails")
	register(recordDeliveriesStub, "RecordDeliveries")

	details.ScheduledTaskID, details.TenantID, details.EnvID, details.Enabled = "st_1", "t1", "e1", true
	details.EntityType = types.ScheduledTaskEntityTypeEvents
	r.env.OnActivity("GetScheduledTaskDetails", mock.Anything, mock.Anything).Return(&details, nil)
	r.env.OnActivity("CreateTask", mock.Anything, mock.Anything).Return(&export.CreateTaskOutput{TaskID: "task_1"}, nil)
	r.env.OnActivity("UpdateTaskStatus", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in export.UpdateTaskStatusInput) error {
			r.statuses = append(r.statuses, in)
			if r.statusErr == nil {
				return nil
			}
			nth := 0
			for _, s := range r.statuses {
				if s.Status == in.Status {
					nth++
				}
			}
			return r.statusErr(in, nth)
		})
	r.env.OnActivity("CompleteTask", mock.Anything, mock.Anything).Return(
		func(context.Context, export.CompleteTaskInput) error {
			r.recordedBeforeComplete = len(r.recorded)
			return r.completeErr
		})
	r.env.OnActivity("ExportData", mock.Anything, mock.Anything).Return(&export.ExportDataOutput{FileURL: "s3://b/p/events.csv", RecordCount: 3}, exportErr)
	r.env.OnActivity("ExportDataToDestinations", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in export.ExportDataToDestinationsInput) (*export.ExportDataToDestinationsOutput, error) {
			r.destIn = append(r.destIn, in)
			if r.results != nil {
				return r.results(in)
			}
			if exportErr != nil {
				return nil, exportErr
			}
			out := &export.ExportDataToDestinationsOutput{ExportDataOutput: export.ExportDataOutput{FileURL: "f", RecordCount: 3}}
			for _, d := range in.Destinations {
				out.Deliveries = append(out.Deliveries, scheduledtask.NewDestinationDelivery(d, "k", types.ExportDeliveryStatusDelivered, "", time.Now()))
			}
			return out, nil
		})
	r.env.OnActivity("SendExportEmails", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in export.SendExportEmailsInput) (*export.SendExportEmailsOutput, error) {
			r.emailIn = append(r.emailIn, in)
			if emailErr != nil {
				return nil, emailErr
			}
			ds := make([]types.ExportDelivery, len(in.Recipients))
			for i := range ds {
				ds[i] = types.ExportDelivery{Type: types.ExportDeliveryTypeEmail, Status: types.ExportDeliveryStatusDelivered}
			}
			return &export.SendExportEmailsOutput{Deliveries: ds}, nil
		})
	r.env.OnActivity("RecordDeliveries", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in export.RecordDeliveriesInput) error {
			r.recorded = append(r.recorded, in)
			return r.recordErr
		})
	return r
}

func (r *deliveryRun) run() {
	r.env.ExecuteWorkflow(ExecuteExportWorkflow, ExecuteExportWorkflowInput{ScheduledTaskID: "st_1", TenantID: "t1", EnvID: "e1"})
}

func TestExecuteExportWorkflow_SuccessEmailsAndRecordsOnce(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Name: "rev", Interval: types.ScheduledTaskIntervalDaily, ConnectionID: "conn_1",
		JobConfig:       &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", KeyPrefix: "p/"}},
		EmailRecipients: []string{"a@x.com", "b@x.com"},
	}, nil, nil)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Len(t, r.emailIn, 1)
	require.Equal(t, types.TaskStatusCompleted, r.emailIn[0].RunStatus)
	require.Equal(t, 3, r.emailIn[0].RecordCount)
	require.Len(t, r.recorded, 1)
	ds := r.recorded[0].Deliveries
	require.Len(t, ds, 3)
	require.Equal(t, types.ExportDeliveryTypeS3, ds[0].Type)
	require.Equal(t, "b/p/", ds[0].Target)
	require.Equal(t, types.ExportDeliveryStatusDelivered, ds[0].Status)
}

func TestExecuteExportWorkflow_GCSConnectionDeliveryType(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, ConnectionID: "conn_1",
		JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", Provider: types.SecretProviderGCS}},
	}, nil, nil)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Len(t, r.recorded, 1)
	require.Equal(t, types.ExportDeliveryTypeGCS, r.recorded[0].Deliveries[0].Type)
}

func TestExecuteExportWorkflow_FailedRunEmailsFailure(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, EmailRecipients: []string{"a@x.com"},
	}, errors.New("boom"), nil)
	r.run()

	require.Error(t, r.env.GetWorkflowError())
	require.Len(t, r.emailIn, 1)
	require.Equal(t, types.TaskStatusFailed, r.emailIn[0].RunStatus)
	require.False(t, r.emailIn[0].FileDelivered)
	require.Len(t, r.recorded, 1)
	require.Equal(t, types.ExportDeliveryTypeFlexprice, r.recorded[0].Deliveries[0].Type)
	require.Equal(t, types.ExportDeliveryStatusFailed, r.recorded[0].Deliveries[0].Status)
}

func TestExecuteExportWorkflow_FailureMessageHidesError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"generic", errors.New("dial tcp 10.0.0.1:9000: secret host"), "The export failed"},
		{"timeout text is not a timeout", errors.New("code: 159, Timeout exceeded: elapsed 600s"), "The export failed"},
		{"typed timeout", temporal.NewApplicationError("export timed out", export.ErrTypeTimedOut), "The export took too long and was stopped"},
		{"destination write", temporal.NewApplicationError(syncExport.DestinationWriteMessage, export.ErrTypeDestinationWrite, errors.New("AccessDenied: secret-bucket")), syncExport.DestinationWriteMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newDeliveryRun(export.ScheduledTaskDetails{Interval: types.ScheduledTaskIntervalDaily}, tt.err, nil)
			r.run()

			require.Error(t, r.env.GetWorkflowError())
			last := r.statuses[len(r.statuses)-1]
			require.Equal(t, types.TaskStatusFailed, last.Status)
			require.Equal(t, tt.want, last.Error)
			require.Len(t, r.recorded, 1)
			require.Equal(t, tt.want, r.recorded[0].Deliveries[0].Detail)
		})
	}
}

func TestRunFailureMessage(t *testing.T) {
	require.Equal(t, runTimedOutMessage, runFailureMessage(temporal.NewTimeoutError(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, nil)))
	require.Equal(t, runTimedOutMessage, runFailureMessage(fmt.Errorf("wrap: %w", context.DeadlineExceeded)))
	require.Equal(t, runFailedMessage, runFailureMessage(errors.New("bucket access denied")))

	deleted := temporal.NewNonRetryableApplicationError("The saved view used by this export was deleted", export.ErrTypeViewDeleted, nil)
	require.Equal(t, "The saved view used by this export was deleted", runFailureMessage(fmt.Errorf("activity: %w", deleted)))
	other := temporal.NewNonRetryableApplicationError("secret bucket detail", "NotFound", nil)
	require.Equal(t, runFailedMessage, runFailureMessage(other))

	dest := temporal.NewApplicationErrorWithCause(syncExport.DestinationWriteMessage, export.ErrTypeDestinationWrite, errors.New("NoSuchBucket: acme-private"))
	require.Equal(t, syncExport.DestinationWriteMessage, runFailureMessage(fmt.Errorf("activity: %w", dest)))
	require.Equal(t, runTimedOutMessage, runFailureMessage(temporal.NewApplicationError("x", export.ErrTypeTimedOut)))
	invalid := temporal.NewNonRetryableApplicationError("Choose a range of 7 days or less", export.ErrTypeValidation, nil)
	require.Equal(t, "Choose a range of 7 days or less", runFailureMessage(fmt.Errorf("activity: %w", invalid)))
	require.Equal(t, runFailedMessage, runFailureMessage(errors.New("timed out talking to secret host")))
}

func TestExecuteExportWorkflow_SubDailySendsNoEmail(t *testing.T) {
	for _, interval := range []types.ScheduledTaskInterval{
		types.ScheduledTaskIntervalHourly,
		types.ScheduledTaskInterval("15MIN"),
		types.ScheduledTaskInterval("30MIN"),
	} {
		t.Run(string(interval), func(t *testing.T) {
			r := newDeliveryRun(export.ScheduledTaskDetails{
				Interval: interval, EmailRecipients: []string{"a@x.com"},
			}, nil, nil)
			r.run()

			require.NoError(t, r.env.GetWorkflowError())
			require.Empty(t, r.emailIn)
			require.Len(t, r.recorded, 1)
			require.Len(t, r.recorded[0].Deliveries, 1)
		})
	}
}

func TestExecuteExportWorkflow_OldVersionEmailsSubHourly(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskInterval("15MIN"), EmailRecipients: []string{"a@x.com"},
	}, nil, nil)
	r.env.OnGetVersion("export-email-intervals", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Len(t, r.emailIn, 1)
}

func TestExecuteExportWorkflow_EmailActivityErrorKeepsRunSuccess(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, EmailRecipients: []string{"alice@x.com", "bob@x.com"},
	}, nil, errors.New("down"))
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Len(t, r.recorded, 1)
	ds := r.recorded[0].Deliveries
	require.Len(t, ds, 3)
	for _, d := range ds[1:] {
		require.Equal(t, types.ExportDeliveryTypeEmail, d.Type)
		require.Equal(t, types.ExportDeliveryStatusFailed, d.Status)
		require.Equal(t, "email step failed", d.Detail)
		require.NotContains(t, d.Target, "alice")
		require.NotContains(t, d.Target, "bob")
	}
}

func TestExecuteExportWorkflow_DefaultVersionSkipsDeliveries(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, EmailRecipients: []string{"a@x.com"},
	}, nil, nil)
	r.env.OnGetVersion("export-deliveries", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Empty(t, r.emailIn)
	require.Empty(t, r.recorded)
}

func TestExecuteExportWorkflow_CompleteTaskFailureMarksRunFailed(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, EmailRecipients: []string{"a@x.com"},
	}, nil, nil)
	r.completeErr = errors.New("db down")
	r.run()

	require.Error(t, r.env.GetWorkflowError())
	require.Len(t, r.emailIn, 1)
	require.Equal(t, types.TaskStatusFailed, r.emailIn[0].RunStatus)
	require.True(t, r.emailIn[0].FileDelivered)
	require.Equal(t, 3, r.emailIn[0].RecordCount)
	require.Len(t, r.statuses, 2)
	require.Equal(t, types.TaskStatusProcessing, r.statuses[0].Status)
	require.Equal(t, types.TaskStatusFailed, r.statuses[1].Status)
	require.Equal(t, "The file was delivered but the run status could not be saved", r.statuses[1].Error)
	require.Len(t, r.recorded, 1)
	file := r.recorded[0].Deliveries[0]
	require.Equal(t, types.ExportDeliveryStatusDelivered, file.Status)
	require.Empty(t, file.Detail)
}

func TestExecuteExportWorkflow_CompleteTaskFailureButRowCompletedDeliversCompleted(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, EmailRecipients: []string{"a@x.com"},
	}, nil, nil)
	r.completeErr = errors.New("commit ack lost")
	r.statusErr = func(in export.UpdateTaskStatusInput, _ int) error {
		if in.Status == types.TaskStatusFailed {
			return temporal.NewNonRetryableApplicationError("task already completed", export.TaskAlreadyCompletedErrType, nil)
		}
		return nil
	}
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	var out ExecuteExportWorkflowOutput
	require.NoError(t, r.env.GetWorkflowResult(&out))
	require.True(t, out.Success)
	require.Equal(t, 3, out.RecordCount)
	require.Len(t, r.emailIn, 1)
	require.Equal(t, types.TaskStatusCompleted, r.emailIn[0].RunStatus)
	require.Equal(t, 3, r.emailIn[0].RecordCount)
	require.Len(t, r.recorded, 1)
	require.Equal(t, types.ExportDeliveryStatusDelivered, r.recorded[0].Deliveries[0].Status)
}

func TestExecuteExportWorkflow_OldVersionSkipsCompleteFallback(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{Interval: types.ScheduledTaskIntervalDaily}, nil, nil)
	r.env.OnGetVersion("export-terminal-status", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	r.completeErr = errors.New("db down")
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Len(t, r.statuses, 1)
	require.Equal(t, types.TaskStatusProcessing, r.statuses[0].Status)
}

func TestExecuteExportWorkflow_FailedStatusWriteIsRetried(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{Interval: types.ScheduledTaskIntervalDaily}, errors.New("boom"), nil)
	r.statusErr = func(in export.UpdateTaskStatusInput, nth int) error {
		if in.Status == types.TaskStatusFailed && nth == 1 {
			return errors.New("db blip")
		}
		return nil
	}
	r.run()

	require.Error(t, r.env.GetWorkflowError())
	failedWrites := 0
	for _, s := range r.statuses {
		if s.Status == types.TaskStatusFailed {
			failedWrites++
		}
	}
	require.Equal(t, 2, failedWrites)
}

func s3Dest(conn, bucket string) types.ExportDestination {
	return types.ExportDestination{ConnectionID: conn, ExportStorage: types.ExportStorage{Bucket: bucket, KeyPrefix: "p/", Provider: types.SecretProviderS3}}
}

func TestWorkflow_MultiDestination_Partial(t *testing.T) {
	a, b := s3Dest("c1", "bkt-a"), s3Dest("c2", "bkt-b")
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, Destinations: []types.ExportDestination{a, b},
		EmailRecipients: []string{"a@x.com"},
	}, nil, nil)
	r.results = func(export.ExportDataToDestinationsInput) (*export.ExportDataToDestinationsOutput, error) {
		return &export.ExportDataToDestinationsOutput{
			ExportDataOutput: export.ExportDataOutput{FileURL: "first", RecordCount: 3},
			Deliveries: []types.ExportDelivery{
				scheduledtask.NewDestinationDelivery(a, "p/k", types.ExportDeliveryStatusDelivered, "", time.Now()),
				scheduledtask.NewDestinationDelivery(b, "", types.ExportDeliveryStatusFailed, "denied", time.Now()),
			},
		}, nil
	}
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Equal(t, types.TaskStatusCompleted, r.emailIn[0].RunStatus)
	require.Equal(t, 1, r.recordedBeforeComplete)
	require.Len(t, r.recorded, 2)
	require.Len(t, r.recorded[0].Deliveries, 2)
	require.Equal(t, "p/k", r.recorded[0].Deliveries[0].ObjectKey)
	ds := r.recorded[1].Deliveries
	require.Len(t, ds, 3)
	require.Equal(t, types.ExportDeliveryStatusDelivered, ds[0].Status)
	require.Equal(t, "bkt-a/p/", ds[0].Target)
	require.Equal(t, "c1", ds[0].ConnectionID)
	require.Equal(t, "p/k", ds[0].ObjectKey)
	require.Equal(t, types.ExportDeliveryStatusFailed, ds[1].Status)
	require.Equal(t, "denied", ds[1].Detail)
	require.Equal(t, "c2", ds[1].ConnectionID)
	require.Equal(t, types.ExportDeliveryTypeEmail, ds[2].Type)

	require.Len(t, r.emailIn, 1)
	require.Equal(t, 2, r.emailIn[0].DestinationCount)
	require.Equal(t, []string{"bkt-b/p/"}, r.emailIn[0].FailedDestinations)

	var out ExecuteExportWorkflowOutput
	require.NoError(t, r.env.GetWorkflowResult(&out))
	require.Equal(t, "first", out.FileURL)
}

func TestWorkflow_MultiDestination_AllFail(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval:     types.ScheduledTaskIntervalDaily,
		Destinations: []types.ExportDestination{s3Dest("c1", "a"), s3Dest("c2", "b")},
	}, errors.New("every destination failed"), nil)
	r.run()

	require.Error(t, r.env.GetWorkflowError())
	require.Equal(t, types.TaskStatusFailed, r.statuses[len(r.statuses)-1].Status)
	require.Len(t, r.recorded, 1)
	require.Equal(t, types.ExportDeliveryStatusFailed, r.recorded[0].Deliveries[0].Status)
}

func TestWorkflow_SingleDestinationUsesExportData(t *testing.T) {
	cfg := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", KeyPrefix: "p/", Region: "us-east-1"}}
	dest := scheduledtask.DestinationFromJobConfig("conn_1", cfg, types.SecretProviderS3)
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, ConnectionID: "conn_1", JobConfig: cfg,
		Destinations: []types.ExportDestination{dest},
	}, nil, nil)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Empty(t, r.destIn)
	require.Equal(t, 1, r.recordedBeforeComplete)
	for _, rec := range r.recorded {
		require.Len(t, rec.Deliveries, 1)
		require.Equal(t, "b/p/", rec.Deliveries[0].Target)
		require.Equal(t, "p/events.csv", rec.Deliveries[0].ObjectKey)
		require.NotNil(t, rec.Deliveries[0].Destination)
		require.Equal(t, "conn_1", rec.Deliveries[0].Destination.ConnectionID)
	}
}

func TestWorkflow_SnapshotFailureFailsRun(t *testing.T) {
	cfg := &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", KeyPrefix: "p/", Region: "us-east-1"}}
	dest := scheduledtask.DestinationFromJobConfig("conn_1", cfg, types.SecretProviderS3)
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, ConnectionID: "conn_1", JobConfig: cfg,
		Destinations: []types.ExportDestination{dest}, EmailRecipients: []string{"a@x.com"},
	}, nil, nil)
	r.recordErr = errors.New("db down")
	r.run()

	require.Error(t, r.env.GetWorkflowError())
	require.Equal(t, 0, r.recordedBeforeComplete)
	require.Equal(t, types.TaskStatusFailed, r.statuses[len(r.statuses)-1].Status)
	require.Len(t, r.emailIn, 1)
	require.True(t, r.emailIn[0].FileDelivered)
	require.Equal(t, types.TaskStatusFailed, r.emailIn[0].RunStatus)
	require.Equal(t, 3, r.emailIn[0].RecordCount)
	require.Equal(t, 1, r.emailIn[0].DestinationCount)
	require.Empty(t, r.emailIn[0].FailedDestinations)
}

func TestWorkflow_ManagedCopyKeepsFileDelivery(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{Interval: types.ScheduledTaskIntervalDaily, ManagedCopy: true}, nil, nil)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Empty(t, r.destIn)
	require.Len(t, r.recorded[0].Deliveries, 1)
	require.Equal(t, types.ExportDeliveryTypeFlexprice, r.recorded[0].Deliveries[0].Type)
}

func TestWorkflow_Orphaned(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, ConnectionID: "conn_1", Orphaned: true,
	}, nil, nil)
	r.run()

	require.Error(t, r.env.GetWorkflowError())
	require.Empty(t, r.destIn)
	last := r.statuses[len(r.statuses)-1]
	require.Equal(t, types.TaskStatusFailed, last.Status)
	require.Equal(t, "This export has no destination. Add one to run it.", last.Error)
	require.Equal(t, "This export has no destination. Add one to run it.", r.recorded[0].Deliveries[0].Detail)
}

func TestWorkflow_HeavyTimeoutScales(t *testing.T) {
	tests := []struct {
		name  string
		count int
		want  time.Duration
	}{
		{"none", 0, 30 * time.Minute},
		{"one", 1, 30 * time.Minute},
		{"two", 2, 40 * time.Minute},
		{"three", 3, 50 * time.Minute},
		{"capped", 6, types.ExportWorkflowTimeout - IngestionLag - runTailReserve},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dests []types.ExportDestination
			for i := 0; i < tt.count; i++ {
				dests = append(dests, s3Dest(fmt.Sprintf("c%d", i), fmt.Sprintf("b%d", i)))
			}
			r := newDeliveryRun(export.ScheduledTaskDetails{Interval: types.ScheduledTaskIntervalDaily, Destinations: dests}, nil, nil)
			r.env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
				if info.ActivityType.Name == "ExportDataToDestinations" || info.ActivityType.Name == "ExportData" {
					require.Equal(t, tt.want, info.StartToCloseTimeout)
				}
			})
			r.run()

			require.NoError(t, r.env.GetWorkflowError())
			require.Equal(t, tt.count > 1, len(r.destIn) == 1)
		})
	}
}

func TestWorkflow_PreChangeVersionUsesExportData(t *testing.T) {
	r := newDeliveryRun(export.ScheduledTaskDetails{
		Interval: types.ScheduledTaskIntervalDaily, ConnectionID: "conn_1",
		JobConfig: &types.S3JobConfig{ExportStorage: types.ExportStorage{Bucket: "b", KeyPrefix: "p/"}},
	}, nil, nil)
	r.env.OnGetVersion("export-multi-destination", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	r.run()

	require.NoError(t, r.env.GetWorkflowError())
	require.Empty(t, r.destIn)
	require.Len(t, r.recorded[0].Deliveries, 1)
	require.Equal(t, "b/p/", r.recorded[0].Deliveries[0].Target)
}
