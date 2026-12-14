package banktransaction

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
)

// statementIdentifyBatch is how many lines one IdentifyStatementLines call asks the AI about.
const statementIdentifyBatch = 200

// describeTimeout bounds the Temporal read behind a list, drawer or progress answer: the run state is display-only.
const describeTimeout = 2 * time.Second

// StatementWorkflows starts and reads the statement classification workflows.
type StatementWorkflows interface {
	StartWorkflow(ctx context.Context, options models.StartWorkflowOptions, workflow types.TemporalWorkflowType, args ...interface{}) (models.WorkflowRun, error)
	DescribeWorkflowExecution(ctx context.Context, workflowID, runID string) (interface{}, error)
}

// statementRuns is how a bank-transaction service reaches the statement classification workflows.
type statementRuns struct {
	// workflows is set by tests; nil uses the global Temporal service.
	workflows StatementWorkflows
}

// temporal is the workflow client to use, nil while Temporal is off.
func (r *statementRuns) temporal() StatementWorkflows {
	if r.workflows != nil {
		return r.workflows
	}
	if global := temporalservice.GetGlobalTemporalService(); global != nil {
		return global
	}
	return nil
}

// importRun is a statement file's classification workflow while it runs; startedAt and lines are zero when its memo
// could not be read.
type importRun struct {
	startedAt time.Time
	lines     int
}

// IdentifyStatementLines asks the AI about the next batch of the file's PENDING, unclassified lines whose customer is
// not known yet, storing each line's customer as soon as its answer is in. It returns how many it asked about; a retry
// continues with the lines still unknown.
func (s *paymentMatchingService) IdentifyStatementLines(ctx context.Context, fileSHA256 string) (int, error) {
	ctx = types.WithForceWriter(ctx)
	open, err := s.pendingLines(ctx)
	if err != nil {
		return 0, err
	}
	var batch []*bankline.BankTransaction
	for _, line := range open {
		if lo.FromPtr(line.FileSHA256) != fileSHA256 || line.ClassifiedAt != nil || s.identified(line) {
			continue
		}
		batch = append(batch, line)
		if len(batch) == statementIdentifyBatch {
			break
		}
	}
	if len(batch) == 0 {
		return 0, nil
	}
	run, err := s.newClassifyRun(ctx, open, nil)
	if err != nil {
		return 0, err
	}
	if err := s.identifyWithAI(ctx, run, batch, true); err != nil {
		return 0, err
	}
	return len(batch), nil
}

// ClassifyStatement matches the file's PENDING lines classified since the run started, or not at all, to invoices,
// reusing the AI answers stored with them, and auto-applies the certain ones. A retry classifies the same lines again;
// auto-apply confirms only PENDING lines, so never one twice.
func (s *paymentMatchingService) ClassifyStatement(ctx context.Context, fileSHA256 string, since time.Time) error {
	open, err := s.pendingLines(types.WithForceWriter(ctx))
	if err != nil {
		return err
	}
	var lineIDs []string
	for _, line := range open {
		if lo.FromPtr(line.FileSHA256) == fileSHA256 && (line.ClassifiedAt == nil || !line.ClassifiedAt.Before(since)) {
			lineIDs = append(lineIDs, line.ID)
		}
	}
	if len(lineIDs) == 0 {
		return nil
	}
	err = s.classify(ctx, classifyScope{lineIDs: lineIDs, autoApply: true})
	return err
}

// identified reports a line whose customer stage is stored.
func (s *paymentMatchingService) identified(line *bankline.BankTransaction) bool {
	return line.MatchEvidence != nil && line.MatchEvidence.CustomerSignals != nil
}

// classifyImported classifies the lines an import created or Resume reset: in a Temporal workflow, one per file, that a
// second start joins; while Temporal is off, before answering. A failure is logged; Resume picks it up.
func (s *paymentImportService) classifyImported(ctx context.Context, fileSHA256 string, lineIDs []string) {
	temporal := s.temporal()
	if temporal == nil {
		if err := s.matching.classify(ctx, classifyScope{lineIDs: lineIDs, useAI: true, storeCustomerStage: true, autoApply: true}); err != nil {
			s.Logger.Error(ctx, "failed to classify bank transactions after a statement import", "error", err, "file_sha256", fileSHA256)
		}
		return
	}

	input := models.BankStatementClassificationWorkflowInput{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		FileSHA256:    fileSHA256,
		StartedAt:     clock.Now(),
		Lines:         len(lineIDs),
	}
	_, err := temporal.StartWorkflow(ctx, models.StartWorkflowOptions{
		ID:        input.WorkflowID(),
		TaskQueue: types.TemporalBankStatementClassificationWorkflow.TaskQueueName(),
		Memo:      map[string]interface{}{models.BankStatementMemoStartedAt: input.StartedAt, models.BankStatementMemoLines: input.Lines},
	}, types.TemporalBankStatementClassificationWorkflow, input)
	if err != nil {
		s.Logger.Error(ctx, "failed to start a statement import's classification", "error", err, "file_sha256", fileSHA256)
	}
}

// runningImport is the file's classification workflow while it runs, else nil. The run state is display-only, so a
// Temporal read that fails or times out is logged and the file shown as not running.
func (r *statementRuns) runningImport(ctx context.Context, log *logger.Logger, fileSHA256 string) *importRun {
	temporal := r.temporal()
	if temporal == nil {
		return nil
	}
	workflowID := models.BankStatementClassificationWorkflowID(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), fileSHA256)
	describeCtx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()
	resp, err := temporal.DescribeWorkflowExecution(describeCtx, workflowID, "")
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		return nil
	}
	if err != nil {
		log.Error(ctx, "failed to read a statement import's classification run", "error", err, "file_sha256", fileSHA256)
		return nil
	}
	desc, ok := resp.(*workflowservice.DescribeWorkflowExecutionResponse)
	if !ok || desc.GetWorkflowExecutionInfo().GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		return nil
	}
	run := &importRun{}
	fields := desc.GetWorkflowExecutionInfo().GetMemo().GetFields()
	dataConverter := converter.GetDefaultDataConverter()
	if payload, ok := fields[models.BankStatementMemoStartedAt]; ok {
		_ = dataConverter.FromPayload(payload, &run.startedAt)
	}
	if payload, ok := fields[models.BankStatementMemoLines]; ok {
		_ = dataConverter.FromPayload(payload, &run.lines)
	}
	return run
}

// processingFiles are the environment's statement files with unclassified lines whose classification workflow runs.
func (s *paymentMatchingService) processingFiles(ctx context.Context) ([]string, error) {
	if s.temporal() == nil {
		return nil, nil
	}
	filter := types.NewNoLimitBankTransactionFilter()
	filter.ReconciliationStatuses = []types.BankTransactionStatus{types.BankTransactionStatusPending}
	filter.Unclassified = true
	lines, err := s.BankTransactionRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	files := lo.Uniq(lo.Compact(lo.Map(lines, func(l *bankline.BankTransaction, _ int) string { return lo.FromPtr(l.FileSHA256) })))
	var processing []string
	for _, fileSHA256 := range files {
		if s.runningImport(ctx, s.Logger, fileSHA256) != nil {
			processing = append(processing, fileSHA256)
		}
	}
	return processing, nil
}

func (s *paymentMatchingService) RematchCustomers(ctx context.Context, customerIDs []string) error {
	// A line its import has not classified yet is left to the import, which asks the AI first.
	return s.classify(ctx, classifyScope{customerIDs: customerIDs, autoApply: true, classifiedOnly: true})
}
