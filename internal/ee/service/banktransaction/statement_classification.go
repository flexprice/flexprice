package banktransaction

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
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

// bankTransactionTemporal is the Temporal service the bank-transaction workflows start on; nil while Temporal is off.
var bankTransactionTemporal = temporalservice.GetGlobalTemporalService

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
	temporal := bankTransactionTemporal()
	if temporal == nil {
		matching := NewPaymentMatchingService(s.ServiceParams, s.matcher).(*paymentMatchingService)
		if err := matching.classify(ctx, classifyScope{lineIDs: lineIDs, useAI: true, storeCustomerStage: true, autoApply: true}); err != nil {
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

// runningImport is the file's classification workflow while it runs, else nil.
func runningImport(ctx context.Context, fileSHA256 string) (*importRun, error) {
	temporal := bankTransactionTemporal()
	if temporal == nil {
		return nil, nil
	}
	workflowID := models.BankStatementClassificationWorkflowID(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), fileSHA256)
	resp, err := temporal.DescribeWorkflowExecution(ctx, workflowID, "")
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		return nil, nil
	}
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Could not read the import's classification run").Mark(ierr.ErrInternal)
	}
	desc, ok := resp.(*workflowservice.DescribeWorkflowExecutionResponse)
	if !ok || desc.GetWorkflowExecutionInfo().GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		return nil, nil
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
	return run, nil
}

// processingFiles are the environment's statement files with unclassified lines whose classification workflow runs.
func (s *paymentMatchingService) processingFiles(ctx context.Context) ([]string, error) {
	if bankTransactionTemporal() == nil {
		return nil, nil
	}
	files, err := s.BankTransactionRepo.UnclassifiedFiles(ctx)
	if err != nil {
		return nil, err
	}
	var processing []string
	for _, fileSHA256 := range files {
		run, err := runningImport(ctx, fileSHA256)
		if err != nil {
			return nil, err
		}
		if run != nil {
			processing = append(processing, fileSHA256)
		}
	}
	return processing, nil
}

func (s *paymentMatchingService) RematchCustomers(ctx context.Context, customerIDs []string) error {
	return s.classify(ctx, classifyScope{customerIDs: customerIDs, autoApply: true})
}
