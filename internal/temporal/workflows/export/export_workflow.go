package export

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	"github.com/flexprice/flexprice/internal/email"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/temporal/activities/export"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const orphanedMessage = "This export has no destination. Add one to run it."

const completeFailedMessage = "The file was delivered but the run status could not be saved"

var temporalScheduledStartTimeKey = temporal.NewSearchAttributeKeyTime("TemporalScheduledStartTime")

// runTailReserve covers status, email and delivery writes.
const runTailReserve = 35 * time.Minute

// IngestionLag delays scheduled runs after window end.
const IngestionLag = 15 * time.Minute

// ExecuteExportWorkflowInput represents input for the export workflow
type ExecuteExportWorkflowInput struct {
	ScheduledTaskID string
	TenantID        string
	EnvID           string
	UserID          string // User who triggered the workflow (empty for scheduled runs)
	// Optional custom time range for force runs
	CustomStartTime *time.Time
	CustomEndTime   *time.Time
	// Optional customer filter for force runs; empty means every customer.
	CustomerExternalIDs []string
}

// ExecuteExportWorkflowOutput represents output from the export workflow
type ExecuteExportWorkflowOutput struct {
	TaskID      string
	FileURL     string
	RecordCount int
	Success     bool
}

// ExecuteExportWorkflow performs the complete export workflow
// This is the single unified workflow that:
// 1. Fetches scheduled task configuration
// 2. Creates a task record
// 3. Exports the data
// 4. Updates both task and scheduled task statuses
func ExecuteExportWorkflow(ctx workflow.Context, input ExecuteExportWorkflowInput) (*ExecuteExportWorkflowOutput, error) {
	logger := workflow.GetLogger(ctx)
	logger.Info("Starting export workflow",
		"scheduled_task_id", input.ScheduledTaskID,
		"tenant_id", input.TenantID,
		"env_id", input.EnvID)

	// Activity options for lightweight operations (fetching config, updating status)
	lightweightActivityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 2,
		},
	}

	heavyActivityOptions := heavyOptions(30 * time.Minute)

	// 5 x 1m + 15s backoff = 5.25m per terminal write.
	terminalActivityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    1 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    5,
		},
	}

	// Activity instances
	var scheduledTaskActivity export.ScheduledTaskActivity
	var taskActivity export.TaskActivity
	var exportActivity export.ExportActivity

	// ================================================================================
	// STEP 1: Fetch Scheduled Task Details
	// ================================================================================
	logger.Info("Step 1: Fetching scheduled task details")
	ctx = workflow.WithActivityOptions(ctx, lightweightActivityOptions)

	// Get the scheduled execution time (not the actual start time)
	// This is the exact time the schedule wanted to run (e.g., 11:00:00)
	// vs actual start time which might be 11:00:00.040005991
	workflowInfo := workflow.GetInfo(ctx)
	executionTime := workflowInfo.WorkflowStartTime

	// If this workflow was triggered by a schedule, extract the scheduled time
	// from search attributes: TemporalScheduledStartTime
	typedSearchAttrs := workflow.GetTypedSearchAttributes(ctx)
	scheduledTime, ok := typedSearchAttrs.GetTime(temporalScheduledStartTimeKey)
	if ok && !scheduledTime.IsZero() {
		executionTime = scheduledTime
		logger.Info("Using scheduled execution time from search attributes",
			"scheduled_time", scheduledTime,
			"actual_start_time", workflowInfo.WorkflowStartTime)
	}

	logger.Info("Using execution time for interval boundaries", "execution_time", executionTime)

	var taskDetails export.ScheduledTaskDetails
	err := workflow.ExecuteActivity(ctx, scheduledTaskActivity.GetScheduledTaskDetails, export.GetScheduledTaskDetailsInput{
		ScheduledTaskID:       input.ScheduledTaskID,
		TenantID:              input.TenantID,
		EnvID:                 input.EnvID,
		WorkflowExecutionTime: executionTime,         // Pass scheduled execution time
		CustomStartTime:       input.CustomStartTime, // Pass custom time range for force runs
		CustomEndTime:         input.CustomEndTime,
	}).Get(ctx, &taskDetails)
	if err != nil {
		logger.Error("Failed to get scheduled task details", "error", err)
		return nil, fmt.Errorf("failed to get scheduled task: %w", err)
	}

	// Check if task is enabled
	if !taskDetails.Enabled {
		logger.Info("Scheduled task is disabled, skipping execution")
		return &ExecuteExportWorkflowOutput{
			Success: true,
		}, nil
	}

	logger.Info("Scheduled task details retrieved",
		"entity_type", taskDetails.EntityType,
		"start_time", taskDetails.StartTime,
		"end_time", taskDetails.EndTime)

	// ================================================================================
	// STEP 2: Use Workflow ID as Task ID
	// ================================================================================
	// IMPORTANT: The task ID must be the same as the workflow ID
	// For force runs: triggerForceRun generates a task ID and uses it as workflow ID
	// For scheduled runs: Temporal generates the workflow ID automatically
	// In both cases, we use the workflow ID as the task ID for consistency
	workflowID := workflow.GetInfo(ctx).WorkflowExecution.ID
	taskID := workflowID
	logger.Debug("Task ID set from workflow ID", "task_id", taskID, "workflow_id", workflowID)

	// ================================================================================
	// STEP 3: Create Task Record
	// ================================================================================
	logger.Info("Step 3: Creating task in database")
	createTaskInput := export.CreateTaskInput{
		TaskID:          taskID,
		WorkflowID:      workflowID,
		ScheduledTaskID: input.ScheduledTaskID,
		TenantID:        taskDetails.TenantID,
		EnvID:           taskDetails.EnvID,
		UserID:          input.UserID, // Use user ID from input (empty for scheduled runs)
		EntityType:      taskDetails.EntityType,
		StartTime:       taskDetails.StartTime,
		EndTime:         taskDetails.EndTime,
	}

	var createTaskOutput export.CreateTaskOutput
	err = workflow.ExecuteActivity(ctx, taskActivity.CreateTask, createTaskInput).Get(ctx, &createTaskOutput)
	if err != nil {
		logger.Error("Failed to create task", "error", err)
		return nil, fmt.Errorf("failed to create task: %w", err)
	}

	logger.Info("Task created in database", "task_id", taskID)

	lagVersion := workflow.GetVersion(ctx, "export-ingestion-lag", workflow.DefaultVersion, 1)
	if lagVersion >= 1 && ok && taskDetails.HasSchedule {
		// Let late events land first.
		if wait := taskDetails.EndTime.Add(IngestionLag).Sub(workflow.Now(ctx)); wait > 0 && wait <= IngestionLag {
			if err := workflow.Sleep(ctx, wait); err != nil {
				return nil, err
			}
		}
	}

	// ================================================================================
	// STEP 4: Update Task to Processing
	// ================================================================================
	logger.Info("Step 4: Updating task to processing")
	updateStatusInput := export.UpdateTaskStatusInput{
		TaskID:   taskID,
		TenantID: taskDetails.TenantID,
		EnvID:    taskDetails.EnvID,
		UserID:   input.UserID,
		Status:   types.TaskStatusProcessing,
	}
	err = workflow.ExecuteActivity(ctx, taskActivity.UpdateTaskStatus, updateStatusInput).Get(ctx, nil)
	if err != nil {
		logger.Error("Failed to update task status", "error", err)
		// Continue anyway - task creation succeeded
	}

	// ================================================================================
	// STEP 5: Export Data (Query + CSV + S3 Upload)
	// ================================================================================
	logger.Info("Step 5: Exporting data")

	exportInput := export.ExportDataInput{
		EntityType:          types.ScheduledTaskEntityType(taskDetails.EntityType),
		ConnectionID:        taskDetails.ConnectionID,
		TenantID:            taskDetails.TenantID,
		EnvID:               taskDetails.EnvID,
		StartTime:           taskDetails.StartTime,
		EndTime:             taskDetails.EndTime,
		JobConfig:           taskDetails.JobConfig,
		CustomerExternalIDs: input.CustomerExternalIDs,
		ManagedCopy:         taskDetails.ManagedCopy,
		TaskID:              taskID,
		SourceConfig:        taskDetails.SourceConfig,
	}

	var exportOutput export.ExportDataOutput
	var deliveries []types.ExportDelivery

	multiDestination := workflow.GetVersion(ctx, "export-multi-destination", workflow.DefaultVersion, 1) == 1
	destinations := taskDetails.Destinations
	switch {
	case multiDestination && taskDetails.Orphaned:
		err = temporal.NewNonRetryableApplicationError(orphanedMessage, export.ErrTypeValidation, nil)
	case multiDestination && len(destinations) > 1:
		ctx = workflow.WithActivityOptions(ctx, multiDestinationOptions(len(destinations)))

		var out export.ExportDataToDestinationsOutput
		err = workflow.ExecuteActivity(ctx, exportActivity.ExportDataToDestinations, export.ExportDataToDestinationsInput{
			ExportDataInput: exportInput,
			Destinations:    destinations,
		}).Get(ctx, &out)
		exportOutput = out.ExportDataOutput
		deliveries = out.Deliveries
	default:
		ctx = workflow.WithActivityOptions(ctx, heavyActivityOptions)
		err = workflow.ExecuteActivity(ctx, exportActivity.ExportData, exportInput).Get(ctx, &exportOutput)
	}

	snapshotFailed := false
	if err == nil && multiDestination {
		if len(destinations) == 1 && !taskDetails.ManagedCopy && len(deliveries) == 0 {
			deliveries = singleDestinationDelivery(ctx, destinations[0], exportOutput.FileURL)
		}
		err = recordFileDeliveries(ctx, &taskDetails, taskID, deliveries)
		snapshotFailed = err != nil
	}

	// Variables for tracking final status
	var success bool

	if err != nil {
		logger.Error("Export failed", "error", err)

		ctx = workflow.WithActivityOptions(ctx, terminalActivityOptions)
		failInput := export.UpdateTaskStatusInput{
			TaskID:   taskID,
			TenantID: taskDetails.TenantID,
			EnvID:    taskDetails.EnvID,
			UserID:   input.UserID,
			Status:   types.TaskStatusFailed,
			Error:    runFailureMessage(err),
		}
		_ = workflow.ExecuteActivity(ctx, taskActivity.UpdateTaskStatus, failInput).Get(ctx, nil)

		fileErr, recordCount := err, 0
		if snapshotFailed {
			fileErr, recordCount = nil, exportOutput.RecordCount
		}
		deliverRun(ctx, &taskDetails, taskID, types.TaskStatusFailed, recordCount, fileErr, deliveries)

		success = false
	} else {
		logger.Info("Export completed",
			"file_url", exportOutput.FileURL,
			"record_count", exportOutput.RecordCount)

		// ================================================================================
		// STEP 6: Complete Task
		// ================================================================================
		logger.Info("Step 6: Completing task")
		ctx = workflow.WithActivityOptions(ctx, terminalActivityOptions)

		completeInput := export.CompleteTaskInput{
			TaskID:      taskID,
			TenantID:    taskDetails.TenantID,
			EnvID:       taskDetails.EnvID,
			UserID:      input.UserID,
			FileURL:     exportOutput.FileURL,
			RecordCount: exportOutput.RecordCount,
			FileSize:    exportOutput.FileSizeBytes,
			Metadata:    exportOutput.Metadata,
		}

		err = workflow.ExecuteActivity(ctx, taskActivity.CompleteTask, completeInput).Get(ctx, nil)
		if err != nil {
			logger.Error("Failed to complete task", "error", err)
			if workflow.GetVersion(ctx, "export-terminal-status", workflow.DefaultVersion, 1) == 1 {
				runErr := errors.New(completeFailedMessage)
				failInput := export.UpdateTaskStatusInput{
					TaskID:   taskID,
					TenantID: taskDetails.TenantID,
					EnvID:    taskDetails.EnvID,
					UserID:   input.UserID,
					Status:   types.TaskStatusFailed,
					Error:    completeFailedMessage,
				}
				statusErr := workflow.ExecuteActivity(ctx, taskActivity.UpdateTaskStatus, failInput).Get(ctx, nil)
				var appErr *temporal.ApplicationError
				alreadyCompleted := errors.As(statusErr, &appErr) && appErr.Type() == export.TaskAlreadyCompletedErrType
				if !alreadyCompleted {
					// File landed; only the status write failed.
					deliverRun(ctx, &taskDetails, taskID, types.TaskStatusFailed, exportOutput.RecordCount, nil, deliveries)
					return &ExecuteExportWorkflowOutput{TaskID: taskID}, runErr
				}
				logger.Info("Task already completed; delivering as completed", "task_id", taskID)
			}
		}

		success = true

		deliverRun(ctx, &taskDetails, taskID, types.TaskStatusCompleted, exportOutput.RecordCount, nil, deliveries)

		logger.Info("Export workflow completed successfully", "task_id", taskID)
	}

	// Return the final result
	if !success {
		return &ExecuteExportWorkflowOutput{
			TaskID:  taskID,
			Success: false,
		}, fmt.Errorf("export workflow failed")
	}

	return &ExecuteExportWorkflowOutput{
		TaskID:      taskID,
		FileURL:     exportOutput.FileURL,
		RecordCount: exportOutput.RecordCount,
		Success:     true,
	}, nil
}

// Never fails the run.
func deliverRun(ctx workflow.Context, details *export.ScheduledTaskDetails, taskID string, status types.TaskStatus, recordCount int, fileErr error, fileResults []types.ExportDelivery) {
	if workflow.GetVersion(ctx, "export-deliveries", workflow.DefaultVersion, 1) != 1 {
		return
	}
	logger := workflow.GetLogger(ctx)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	})
	var delivery export.DeliveryActivity

	deliveries := fileDeliveries(ctx, details, fileErr, fileResults)
	fileCount := len(deliveries)

	emailAllowed := details.Interval != types.ScheduledTaskIntervalHourly
	if workflow.GetVersion(ctx, "export-email-intervals", workflow.DefaultVersion, 1) == 1 {
		emailAllowed = details.Interval.SupportsEmail()
	}
	if len(details.EmailRecipients) > 0 && emailAllowed {
		var out export.SendExportEmailsOutput
		emailCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 5 * time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: export.EmailSendAttempts},
		})
		err := workflow.ExecuteActivity(emailCtx, delivery.SendExportEmails, export.SendExportEmailsInput{
			TaskID:             taskID,
			ScheduledTaskID:    details.ScheduledTaskID,
			TenantID:           details.TenantID,
			EnvID:              details.EnvID,
			ExportName:         details.Name,
			EntityType:         details.EntityType,
			Interval:           details.Interval,
			Recipients:         details.EmailRecipients,
			RunStatus:          status,
			WindowStart:        details.StartTime,
			WindowEnd:          details.EndTime,
			RecordCount:        recordCount,
			FileDelivered:      fileErr == nil,
			DestinationCount:   fileCount,
			FailedDestinations: failedTargets(deliveries[:fileCount]),
		}).Get(emailCtx, &out)
		if err != nil {
			logger.Error("Failed to send export emails", "error", err, "task_id", taskID)
			for _, addr := range details.EmailRecipients {
				deliveries = append(deliveries, types.ExportDelivery{
					Type:   types.ExportDeliveryTypeEmail,
					Target: email.MaskAddress(addr),
					Status: types.ExportDeliveryStatusFailed,
					Detail: "email step failed",
					At:     workflow.Now(ctx),
				})
			}
		} else {
			deliveries = append(deliveries, out.Deliveries...)
		}
	}

	err := workflow.ExecuteActivity(ctx, delivery.RecordDeliveries, export.RecordDeliveriesInput{
		TaskID:     taskID,
		TenantID:   details.TenantID,
		EnvID:      details.EnvID,
		Deliveries: deliveries,
	}).Get(ctx, nil)
	if err != nil {
		logger.Error("Failed to record deliveries", "error", err, "task_id", taskID)
	}
}

// recordFileDeliveries saves snapshots before completion.
func recordFileDeliveries(ctx workflow.Context, details *export.ScheduledTaskDetails, taskID string, deliveries []types.ExportDelivery) error {
	if len(deliveries) == 0 {
		return nil
	}

	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts:    5,
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2,
		},
	})
	var delivery export.DeliveryActivity
	err := workflow.ExecuteActivity(ctx, delivery.RecordDeliveries, export.RecordDeliveriesInput{
		TaskID:     taskID,
		TenantID:   details.TenantID,
		EnvID:      details.EnvID,
		Deliveries: deliveries,
	}).Get(ctx, nil)
	if err != nil {
		workflow.GetLogger(ctx).Error("Failed to record file deliveries", "error", err, "task_id", taskID)
	}
	return err
}

// singleDestinationDelivery derives the written object from the file URL.
func singleDestinationDelivery(ctx workflow.Context, dest types.ExportDestination, fileURL string) []types.ExportDelivery {
	_, _, key, err := storage.ParseFileURL(fileURL)
	if err != nil {
		return nil
	}
	return []types.ExportDelivery{
		scheduledtask.NewDestinationDelivery(dest, key, types.ExportDeliveryStatusDelivered, "", workflow.Now(ctx)),
	}
}

func fileDeliveries(ctx workflow.Context, details *export.ScheduledTaskDetails, runErr error, results []types.ExportDelivery) []types.ExportDelivery {
	if runErr != nil || len(results) == 0 {
		return []types.ExportDelivery{fileDelivery(ctx, details, runErr)}
	}
	return results
}

func failedTargets(deliveries []types.ExportDelivery) []string {
	if len(deliveries) < 2 {
		return nil
	}

	var failed []string
	for _, d := range deliveries {
		if d.Status != types.ExportDeliveryStatusDelivered {
			failed = append(failed, d.Target)
		}
	}
	return failed
}

// One attempt so the run's tail always fits the workflow timeout.
func multiDestinationOptions(destinationCount int) workflow.ActivityOptions {
	timeout := 30*time.Minute + time.Duration(destinationCount-1)*10*time.Minute
	timeout = min(timeout, types.ExportWorkflowTimeout-IngestionLag-runTailReserve)

	opts := heavyOptions(timeout)
	opts.RetryPolicy.MaximumAttempts = 1
	return opts
}

func heavyOptions(timeout time.Duration) workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: timeout,
		HeartbeatTimeout:    2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    30 * time.Second,
			BackoffCoefficient: 1.0,
			MaximumAttempts:    2,
		},
	}
}

func fileDelivery(ctx workflow.Context, details *export.ScheduledTaskDetails, runErr error) types.ExportDelivery {
	d := types.NewFileDelivery(details.ConnectionID, details.JobConfig, workflow.Now(ctx))
	if runErr != nil {
		d.Status = types.ExportDeliveryStatusFailed
		d.Detail = runFailureMessage(runErr)
	}
	return d
}

const (
	runTimedOutMessage = "The export took too long and was stopped"
	runFailedMessage   = "The export failed"
)

// User-facing; full error stays in logs.
func runFailureMessage(err error) string {
	if temporal.IsTimeoutError(err) || errors.Is(err, context.DeadlineExceeded) {
		return runTimedOutMessage
	}
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) {
		return runFailedMessage
	}
	switch appErr.Type() {
	case export.ErrTypeTimedOut:
		return runTimedOutMessage
	case export.ErrTypeViewDeleted, export.ErrTypeDestinationWrite, export.ErrTypeValidation:
		return appErr.Message()
	}
	return runFailedMessage
}
