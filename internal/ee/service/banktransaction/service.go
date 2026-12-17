package banktransaction

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/ee/agents/services/suggestion"
	customersuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/customer"
	invoicesuggestion "github.com/flexprice/flexprice/internal/ee/agents/services/suggestion/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// classifyBatchSize is how many lines one classify call takes.
const classifyBatchSize = 100

// BankTransactionService imports bank statement lines and records what a person decides for each.
type BankTransactionService interface {
	// PreviewImport reads a statement file and says what importing it would do, row by row. Nothing is written.
	PreviewImport(ctx context.Context, req *bankline.StatementImportRequest) (*bankline.StatementImport, error)
	// ImportStatement writes the file's new credits as pending lines, once each across files, then starts suggesting
	// a customer and a split for them.
	ImportStatement(ctx context.Context, req *bankline.StatementImportRequest) (*bankline.StatementImport, error)
	// ClassifyFile suggests a customer and a split for every pending, unclassified line of a statement file.
	ClassifyFile(ctx context.Context, fileSHA256 string) error
	// Rematch suggests the split again for every classified pending line in the environment, and reports whether any
	// invoice changed while the pass ran.
	Rematch(ctx context.Context) (bool, error)
	// MarkSuggestionFailed classifies the pending, unclassified lines of a statement file as suggestion_failed, with
	// no suggestion, when suggesting for them failed: a person matches them from Needs review.
	MarkSuggestionFailed(ctx context.Context, fileSHA256 string) error
	// RetryMatching returns a statement file's suggestion_failed lines to matching and runs it for them again; with
	// allPending, every pending line no person handled, whatever matching made of it. It says how many lines it reset:
	// none while a run is still matching them. A file with nothing to match again is refused.
	RetryMatching(ctx context.Context, fileSHA256 string, allPending bool) (int, error)
	// Confirm pays split's invoices from a pending line for customerID and confirms the line. Confirmed is final.
	Confirm(ctx context.Context, id, customerID string, split []bankline.Line) (*bankline.BankTransaction, error)
	// Ignore sets a pending line aside for reason.
	Ignore(ctx context.Context, id, reason string) (*bankline.BankTransaction, error)
	// Reopen returns an ignored line to pending for reason.
	Reopen(ctx context.Context, id, reason string) (*bankline.BankTransaction, error)

	Get(ctx context.Context, id string) (*bankline.BankTransaction, error)
	// List returns a page of the lines under filter and how many lines the filter keeps in all.
	List(ctx context.Context, filter *types.BankTransactionFilter) ([]*bankline.BankTransaction, int, error)
	// Summary counts every tab under filter and totals the amounts per currency, never across currencies.
	Summary(ctx context.Context, filter *types.BankTransactionFilter) (*bankline.Summary, error)
	// ListImports lists the statement files lines came from, newest first, and how many there are.
	ListImports(ctx context.Context, filter *types.QueryFilter) ([]*bankline.StatementFile, int, error)
	// ImportProgress says how far the classification of a statement file's lines got; an unknown file is not found.
	ImportProgress(ctx context.Context, fileSHA256 string) (*bankline.ImportProgress, error)
}

type bankTransactionService struct {
	service.ServiceParams
	customers suggestion.SuggestionService[*customersuggestion.CustomerRequest]
	invoices  suggestion.SuggestionService[*invoicesuggestion.InvoiceRequest]
	parser    *statementParser
}

func NewBankTransactionService(
	params service.ServiceParams,
	customers suggestion.SuggestionService[*customersuggestion.CustomerRequest],
	invoices suggestion.SuggestionService[*invoicesuggestion.InvoiceRequest],
) BankTransactionService {
	return &bankTransactionService{ServiceParams: params, customers: customers, invoices: invoices, parser: &statementParser{}}
}

// requireCashApplicationEnabled refuses Cash application requests in an environment where its transactions feature is
// off: the environment's own setting wins, else the global default.
func requireCashApplicationEnabled(ctx context.Context, params service.ServiceParams) error {
	enabled, err := service.NewSettingsService(params).IsFeatureEnabled(ctx, types.FeatureFlagTransactions)
	if err != nil {
		return err
	}
	if !enabled {
		return ierr.NewError("cash application is not enabled").
			WithHint("Cash application is not enabled for this environment. Ask an administrator to turn it on in Settings.").
			WithReportableDetails(map[string]any{"feature": types.FeatureFlagTransactions}).
			Mark(ierr.ErrPermissionDenied)
	}
	return nil
}

func (s *bankTransactionService) ClassifyFile(ctx context.Context, fileSHA256 string) error {
	// The lines are listed once and classified in batches, so a line that stays unclassified is not listed again.
	lines, err := s.BankTransactionRepo.List(ctx, &types.BankTransactionFilter{
		QueryFilter:            types.NewNoLimitQueryFilter(),
		FileSHA256:             []string{fileSHA256},
		ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
		Unclassified:           true,
	})
	if err != nil {
		return err
	}
	for _, batch := range lo.Chunk(lines, classifyBatchSize) {
		if err := s.classify(ctx, lo.Map(batch, func(l *bankline.BankTransaction, _ int) string { return l.ID })); err != nil {
			return err
		}
	}
	return nil
}

// startClassification has the file's unclassified lines classified in the background, after their writes commit.
// Calling ClassifyFile here instead runs it inline.
func (s *bankTransactionService) startClassification(ctx context.Context, fileSHA256 string) error {
	temporal := temporalservice.GetGlobalTemporalService()
	if temporal == nil {
		return ierr.NewError("temporal service not available").Mark(ierr.ErrServiceUnavailable)
	}
	input := models.BankStatementClassificationWorkflowInput{FileSHA256: fileSHA256}
	_, err := temporal.ExecuteWorkflow(ctx, types.TemporalBankStatementClassificationWorkflow, input)
	return err
}

func (s *bankTransactionService) Ignore(ctx context.Context, id, reason string) (*bankline.BankTransaction, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	var out *bankline.BankTransaction
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch line.ReconciliationStatus {
		case types.BankTransactionStatusPending:
			out = bankline.NewBuilder(line).Ignore(strings.TrimSpace(reason), clock.Now()).Build()
			return s.BankTransactionRepo.Update(ctx, out)
		case types.BankTransactionStatusIgnored:
			out = line
			return nil
		default:
			return ierr.NewErrorf("bank transaction is %s", line.ReconciliationStatus).
				WithHint("Only a pending bank transaction can be ignored").
				WithReportableDetails(map[string]any{"bank_transaction_id": id, "status": line.ReconciliationStatus}).
				Mark(ierr.ErrVersionConflict)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *bankTransactionService) Reopen(ctx context.Context, id, reason string) (*bankline.BankTransaction, error) {
	if err := requireCashApplicationEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	var out *bankline.BankTransaction
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		line, err := s.BankTransactionRepo.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		switch line.ReconciliationStatus {
		case types.BankTransactionStatusIgnored:
			out = bankline.NewBuilder(line).Reopen(strings.TrimSpace(reason), clock.Now()).Build()
			return s.BankTransactionRepo.Update(ctx, out)
		case types.BankTransactionStatusPending:
			out = line
			return nil
		default:
			return ierr.NewErrorf("bank transaction is %s", line.ReconciliationStatus).
				WithHint("Only an ignored bank transaction can be reopened").
				WithReportableDetails(map[string]any{"bank_transaction_id": id, "status": line.ReconciliationStatus}).
				Mark(ierr.ErrVersionConflict)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
