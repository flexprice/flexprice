package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// rematchBankTransactions asks the environment's rematch workflow to suggest splits again for its customer's pending
// bank lines, after the invoice is finalized or voided: after the commit, off the request path, best effort.
func rematchBankTransactions(ctx context.Context, params ServiceParams, invoiceID string) {
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))
	start := func() {
		asyncCtx, cancel := context.WithTimeout(detached, 30*time.Second)
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					params.Logger.Error(asyncCtx, "panic while requesting a bank transaction rematch", "error", fmt.Sprintf("%v", r), "invoice_id", invoiceID)
				}
			}()
			if err := signalBankTransactionRematch(asyncCtx, params, temporalservice.GetGlobalTemporalService(), invoiceID); err != nil {
				params.Logger.Error(asyncCtx, "failed to request a bank transaction rematch", "error", err, "invoice_id", invoiceID)
			}
		}()
	}
	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

// signalBankTransactionRematch signals the invoice to the environment's rematch workflow, starting it when none is
// open. An environment with no pending bank line, or without Temporal, starts nothing.
func signalBankTransactionRematch(ctx context.Context, params ServiceParams, temporal temporalservice.TemporalService, invoiceID string) error {
	if temporal == nil || params.BankTransactionRepo == nil {
		return nil
	}
	filter := &types.BankTransactionFilter{
		QueryFilter:            types.NewDefaultQueryFilter(),
		ReconciliationStatuses: []types.BankTransactionStatus{types.BankTransactionStatusPending},
	}
	filter.Limit = lo.ToPtr(1)
	pending, err := params.BankTransactionRepo.List(ctx, filter)
	if err != nil || len(pending) == 0 {
		return err
	}
	in := models.BankTransactionRematchWorkflowInput{TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx)}
	_, err = temporal.SignalWithStartWorkflow(ctx, models.BankTransactionRematchSignal, invoiceID, models.StartWorkflowOptions{
		ID:        in.WorkflowID(),
		TaskQueue: types.TemporalBankTransactionRematchWorkflow.TaskQueueName(),
	}, types.TemporalBankTransactionRematchWorkflow, in)
	return err
}
