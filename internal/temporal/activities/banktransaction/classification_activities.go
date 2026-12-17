package banktransaction

import (
	"context"
	"time"

	banktransactionsvc "github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

const errTypeBankStatementClassification = "BankStatementClassificationError"

type ClassificationActivities struct {
	bankTransactions banktransactionsvc.BankTransactionService
}

func NewClassificationActivities(bankTransactions banktransactionsvc.BankTransactionService) *ClassificationActivities {
	return &ClassificationActivities{bankTransactions: bankTransactions}
}

// ClassifyBankStatement classifies the file's pending, unclassified lines. A retry picks up where it stopped: lines
// already classified are skipped.
func (a *ClassificationActivities) ClassifyBankStatement(ctx context.Context, input models.BankStatementClassificationWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeBankStatementClassification, err)
	}
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)
	ctx = types.WithForceWriter(types.SetUserID(ctx, input.UserID))
	defer heartbeat.Start(ctx, 10*time.Second)()
	err := a.bankTransactions.ClassifyFile(ctx, input.FileSHA256)
	// An AI provider without credit, a refused key or a refused request fails the same way on every retry.
	if ierr.IsServiceUnavailable(err) || ierr.IsInvalidOperation(err) {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeBankStatementClassification, err)
	}
	return err
}

// MarkBankStatementSuggestionFailed leaves the file's lines still unclassified to a person, marked suggestion_failed.
func (a *ClassificationActivities) MarkBankStatementSuggestionFailed(ctx context.Context, input models.BankStatementClassificationWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeBankStatementClassification, err)
	}
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.SetEnvironmentID(ctx, input.EnvironmentID)
	ctx = types.WithForceWriter(types.SetUserID(ctx, input.UserID))
	return a.bankTransactions.MarkSuggestionFailed(ctx, input.FileSHA256)
}
