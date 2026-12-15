package banktransaction

import (
	"context"
	"time"

	banktransactionsvc "github.com/flexprice/flexprice/internal/ee/service/banktransaction"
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
	return a.bankTransactions.ClassifyFile(ctx, input.FileSHA256)
}

// RematchBankTransactions rematches the pending lines of the customers whose invoices changed. A rematch is best
// effort: the workflow logs a failure and goes on.
func (a *ClassificationActivities) RematchBankTransactions(ctx context.Context, input models.BankTransactionRematchWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), errTypeBankStatementClassification, err)
	}
	ctx = types.SetTenantID(ctx, input.TenantID)
	ctx = types.WithForceWriter(types.SetEnvironmentID(ctx, input.EnvironmentID))
	defer heartbeat.Start(ctx, 10*time.Second)()
	return a.bankTransactions.Rematch(ctx, input.InvoiceIDs)
}
