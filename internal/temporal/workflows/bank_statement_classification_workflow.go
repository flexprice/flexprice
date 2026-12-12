package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	WorkflowBankStatementClassification = "BankStatementClassificationWorkflow"
	ActivityIdentifyBankStatementLines  = "IdentifyBankStatementLines"
	ActivityClassifyBankStatement       = "ClassifyBankStatement"

	// maxIdentifyRounds bounds the identify loop (500 rounds of 200 lines), so a batch that keeps returning lines can
	// never hold the workflow open; the rules then classify what the AI did not read.
	maxIdentifyRounds = 500
)

// BankStatementClassificationWorkflow classifies a statement file's lines: the AI reads them a batch at a time, each
// line's customer stored as soon as it is known, then the rules match every line to invoices and auto-apply confirms
// the certain ones. Progress is read from the rows.
func BankStatementClassificationWorkflow(ctx workflow.Context, input models.BankStatementClassificationWorkflowInput) error {
	logger := workflow.GetLogger(ctx)
	if err := input.Validate(); err != nil {
		logger.Error("Invalid workflow input", "error", err)
		return err
	}

	identifyCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 15 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    5,
		},
	})
	for round := 1; ; round++ {
		if round > maxIdentifyRounds {
			logger.Error("Identifying a statement file's customers did not finish; classifying by rules", "file_sha256", input.FileSHA256, "rounds", maxIdentifyRounds)
			break
		}
		var batch models.IdentifyBankStatementCustomersResult
		if err := workflow.ExecuteActivity(identifyCtx, ActivityIdentifyBankStatementLines, input).Get(ctx, &batch); err != nil {
			logger.Error("Identifying a statement file's customers failed", "file_sha256", input.FileSHA256, "error", err)
			return err
		}
		if batch.Identified == 0 {
			break
		}
	}

	classifyCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    5,
		},
	})
	if err := workflow.ExecuteActivity(classifyCtx, ActivityClassifyBankStatement, input).Get(ctx, nil); err != nil {
		logger.Error("Classifying a statement file failed", "file_sha256", input.FileSHA256, "error", err)
		return err
	}
	return nil
}
