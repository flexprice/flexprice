package service

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"go.temporal.io/api/serviceerror"
)

const bankTransactionRematchStartDelay = 5 * time.Second

// rematchTemporalService is overridable in tests.
var rematchTemporalService = temporalservice.GetGlobalTemporalService

// rematchBankTransactions starts the environment's rematch workflow after the commit, off the request path, best effort.
func rematchBankTransactions(ctx context.Context, params ServiceParams) {
	temporal := rematchTemporalService()
	if temporal == nil || params.BankTransactionRepo == nil {
		return
	}
	detached := types.WithoutDBTransaction(context.WithoutCancel(ctx))
	start := func() {
		asyncCtx, cancel := context.WithTimeout(detached, 30*time.Second)
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					params.Logger.Error(asyncCtx, "panic while requesting a bank transaction rematch", "error", fmt.Sprintf("%v", r))
				}
			}()
			if err := startBankTransactionRematch(asyncCtx, params, temporal); err != nil {
				params.Logger.Error(asyncCtx, "failed to request a bank transaction rematch", "error", err)
			}
		}()
	}
	if !types.RegisterPostCommit(ctx, start) {
		start()
	}
}

// startBankTransactionRematch starts the environment's rematch workflow with a short start delay so bursts coalesce.
// An environment without Cash application enabled, without pending bank lines, or without Temporal starts nothing.
func startBankTransactionRematch(ctx context.Context, params ServiceParams, temporal temporalservice.TemporalService) error {
	tenantID, envID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	if temporal == nil || params.BankTransactionRepo == nil || params.SettingsRepo == nil || params.Config == nil || tenantID == "" || envID == "" {
		return nil
	}
	enabled, err := NewSettingsService(params).IsFeatureEnabled(ctx, types.FeatureFlagTransactions)
	if err != nil || !enabled {
		return err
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
	in := models.BankTransactionRematchWorkflowInput{TenantID: tenantID, EnvironmentID: envID}
	_, err = temporal.StartWorkflow(ctx, models.StartWorkflowOptions{
		ID:                                       in.WorkflowID(),
		TaskQueue:                                types.TemporalBankTransactionRematchWorkflow.TaskQueueName(),
		StartDelay:                               bankTransactionRematchStartDelay,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, types.TemporalBankTransactionRematchWorkflow, in)
	if _, alreadyStarted := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); alreadyStarted {
		return nil
	}
	return err
}
