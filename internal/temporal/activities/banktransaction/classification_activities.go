package banktransaction

import (
	"context"
	"time"

	cerrors "github.com/cockroachdb/errors"
	banktransactionsvc "github.com/flexprice/flexprice/internal/ee/service/banktransaction"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

const (
	errTypeBankTransactionClassification = "BankTransactionClassificationError"
	defaultFailureReason                 = "Bank transaction classification failed"
	heartbeatInterval                    = 10 * time.Second
)

// ClassificationActivities run the bank-transaction classification steps the workflows schedule.
type ClassificationActivities struct {
	matching banktransactionsvc.PaymentMatchingService
	logger   *logger.Logger
}

func NewClassificationActivities(matching banktransactionsvc.PaymentMatchingService, logger *logger.Logger) *ClassificationActivities {
	return &ClassificationActivities{matching: matching, logger: logger}
}

// IdentifyBankStatementLines asks the AI about the next batch of the file's lines whose customer is unknown.
func (a *ClassificationActivities) IdentifyBankStatementLines(ctx context.Context, input models.BankStatementClassificationWorkflowInput) (models.IdentifyBankStatementCustomersResult, error) {
	if err := input.Validate(); err != nil {
		return models.IdentifyBankStatementCustomersResult{}, temporal.NewNonRetryableApplicationError(reason(err), errTypeBankTransactionClassification, err)
	}
	ctx = withScope(ctx, input.TenantID, input.EnvironmentID, input.UserID)
	defer heartbeat.Start(ctx, heartbeatInterval)()

	identified, err := a.matching.IdentifyStatementLines(ctx, input.FileSHA256)
	if err != nil {
		a.logger.Error(ctx, "IdentifyBankStatementLines activity failed", "error", err, "file_sha256", input.FileSHA256)
		return models.IdentifyBankStatementCustomersResult{}, classificationError(err)
	}
	return models.IdentifyBankStatementCustomersResult{Identified: identified}, nil
}

// ClassifyBankStatement matches the file's lines to invoices and auto-applies the certain ones.
func (a *ClassificationActivities) ClassifyBankStatement(ctx context.Context, input models.BankStatementClassificationWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(reason(err), errTypeBankTransactionClassification, err)
	}
	ctx = withScope(ctx, input.TenantID, input.EnvironmentID, input.UserID)
	defer heartbeat.Start(ctx, heartbeatInterval)()

	if err := a.matching.ClassifyStatement(ctx, input.FileSHA256, input.StartedAt); err != nil {
		a.logger.Error(ctx, "ClassifyBankStatement activity failed", "error", err, "file_sha256", input.FileSHA256)
		return classificationError(err)
	}
	return nil
}

// RematchBankTransactions matches the customers' pending lines again after their invoices changed.
func (a *ClassificationActivities) RematchBankTransactions(ctx context.Context, input models.BankTransactionRematchWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return temporal.NewNonRetryableApplicationError(reason(err), errTypeBankTransactionClassification, err)
	}
	ctx = withScope(ctx, input.TenantID, input.EnvironmentID, "")
	defer heartbeat.Start(ctx, heartbeatInterval)()

	if err := a.matching.RematchCustomers(ctx, input.CustomerIDs); err != nil {
		a.logger.Error(ctx, "RematchBankTransactions activity failed", "error", err, "customers", len(input.CustomerIDs))
		return classificationError(err)
	}
	return nil
}

func withScope(ctx context.Context, tenantID, environmentID, userID string) context.Context {
	ctx = types.SetTenantID(ctx, tenantID)
	ctx = types.SetEnvironmentID(ctx, environmentID)
	if userID != "" {
		ctx = types.SetUserID(ctx, userID)
	}
	return types.WithForceWriter(ctx)
}

func classificationError(err error) error {
	if ierr.IsValidation(err) || ierr.IsNotFound(err) {
		return temporal.NewNonRetryableApplicationError(reason(err), errTypeBankTransactionClassification, err)
	}
	return temporal.NewApplicationErrorWithCause(reason(err), errTypeBankTransactionClassification, err)
}

func reason(err error) string {
	if hint := cerrors.FlattenHints(err); hint != "" {
		return hint
	}
	return defaultFailureReason
}
