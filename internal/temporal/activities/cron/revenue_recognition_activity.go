package cron

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service/recognition"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

type RevenueRecognitionActivities struct {
	recognitionService recognition.RecognitionService
	logger             *logger.Logger
}

func NewRevenueRecognitionActivities(recognitionService recognition.RecognitionService, log *logger.Logger) *RevenueRecognitionActivities {
	return &RevenueRecognitionActivities{recognitionService: recognitionService, logger: log}
}

func (a *RevenueRecognitionActivities) RecognizeRevenueActivity(ctx context.Context, in cronModels.RecognizeRevenueActivityInput) error {
	if in.Recalculate {
		ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)
		// Recalculation has no resume cursor, so it heartbeats on a timer for its whole run.
		defer heartbeat.Start(ctx, time.Minute)()
		err := a.recognitionService.Recalculate(ctx, recognition.RecalculateRequest{
			Scope: recognition.Scope{ContractID: in.ContractID, CustomerID: in.CustomerID},
			AsOf:  in.AsOf,
		})
		if err != nil {
			a.logger.Error(ctx, "revenue recognition recalculation failed", "error", err, "as_of", in.AsOf,
				"tenant_id", in.TenantID, "environment_id", in.EnvironmentID, "contract_id", in.ContractID, "customer_id", in.CustomerID)
		}
		return err
	}

	err := a.recognitionService.RunRecognition(ctx, recognition.RecognitionRunRequest{
		Since:         in.Since,
		AsOf:          in.AsOf,
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		Scope:         recognition.Scope{ContractID: in.ContractID, CustomerID: in.CustomerID},
		Resume:        heartbeatCursor(ctx),
		OnProgress:    func(c recognition.RecognitionCursor) { activity.RecordHeartbeat(ctx, c) },
	})
	if err != nil {
		a.logger.Error(ctx, "revenue recognition run failed", "error", err, "since", in.Since, "as_of", in.AsOf,
			"tenant_id", in.TenantID, "environment_id", in.EnvironmentID, "contract_id", in.ContractID, "customer_id", in.CustomerID)
	}
	return err
}

func (a *RevenueRecognitionActivities) BackfillRevenueActivity(ctx context.Context, in cronModels.BackfillRevenueActivityInput) error {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)

	err := a.recognitionService.Backfill(ctx, recognition.BackfillRequest{
		AsOf:       in.AsOf,
		Resume:     heartbeatCursor(ctx),
		OnProgress: func(c recognition.RecognitionCursor) { activity.RecordHeartbeat(ctx, c) },
	})
	if err != nil {
		a.logger.Error(ctx, "revenue recognition backfill failed", "error", err, "tenant_id", in.TenantID, "environment_id", in.EnvironmentID)
	}
	return err
}

func heartbeatCursor(ctx context.Context) *recognition.RecognitionCursor {
	var recorded recognition.RecognitionCursor
	if !activity.HasHeartbeatDetails(ctx) || activity.GetHeartbeatDetails(ctx, &recorded) != nil {
		return nil
	}
	return &recorded
}
