package cron

import (
	"context"
	"errors"
	"slices"
	"time"

	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service/billingjournal"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

type RevenueRecognitionActivities struct {
	recognitionService revrecsvc.RevenueRecognitionService
	billingJournal     billingjournal.BillingJournalService
	settingsRepo       settings.Repository
	logger             *logger.Logger
}

func NewRevenueRecognitionActivities(
	recognitionService revrecsvc.RevenueRecognitionService,
	billingJournal billingjournal.BillingJournalService,
	settingsRepo settings.Repository,
	log *logger.Logger,
) *RevenueRecognitionActivities {
	return &RevenueRecognitionActivities{
		recognitionService: recognitionService,
		billingJournal:     billingJournal,
		settingsRepo:       settingsRepo,
		logger:             log,
	}
}

// ReconcileBillingActivity posts the billing entries missed since in.Since in every environment the input selects that
// has revenue recognition on; a zero Since reposts all history.
func (a *RevenueRecognitionActivities) ReconcileBillingActivity(ctx context.Context, in cronModels.RecognizeRevenueActivityInput) error {
	defer heartbeat.Start(ctx, time.Minute)()

	configs, err := settings.RevenueRecognitionEnvironments(ctx, a.settingsRepo, in.TenantID, in.EnvironmentID)
	if err != nil {
		return err
	}

	var errs []error
	for _, cfg := range configs {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, cfg.TenantID), cfg.EnvironmentID)
		err := a.billingJournal.Reconcile(envCtx, in.Since, domainJournal.Scope{ContractID: in.ContractID, CustomerID: in.CustomerID})
		if err != nil {
			a.logger.Error(envCtx, "billing journal reconcile failed", "error", err, "since", in.Since,
				"tenant_id", cfg.TenantID, "environment_id", cfg.EnvironmentID, "contract_id", in.ContractID, "customer_id", in.CustomerID)
			errs = append(errs, err)
		}
	}
	return unitFailures(errors.Join(errs...))
}

func (a *RevenueRecognitionActivities) RecognizeRevenueActivity(ctx context.Context, in cronModels.RecognizeRevenueActivityInput) error {
	// Billing entries posted by the reconcile just before may not have reached the replica yet.
	ctx = types.WithForceWriter(ctx)
	if in.Recalculate {
		ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)
		// Recalculation has no resume cursor, so it heartbeats on a timer for its whole run.
		defer heartbeat.Start(ctx, time.Minute)()
		err := a.recognitionService.Recalculate(ctx, revrecsvc.RecalculateRequest{
			Scope: domainJournal.Scope{ContractID: in.ContractID, CustomerID: in.CustomerID},
			AsOf:  in.AsOf,
		})
		if err != nil {
			a.logger.Error(ctx, "revenue recognition recalculation failed", "error", err, "as_of", in.AsOf,
				"tenant_id", in.TenantID, "environment_id", in.EnvironmentID, "contract_id", in.ContractID, "customer_id", in.CustomerID)
		}
		return unitFailures(err)
	}

	err := a.recognitionService.RunRecognition(ctx, revrecsvc.RecognitionRunRequest{
		Since:         in.Since,
		AsOf:          in.AsOf,
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		Scope:         domainJournal.Scope{ContractID: in.ContractID, CustomerID: in.CustomerID},
		Resume:        heartbeatCursor(ctx),
		OnProgress:    func(c revrecsvc.RecognitionCursor) { activity.RecordHeartbeat(ctx, c) },
	})
	if err != nil {
		a.logger.Error(ctx, "revenue recognition run failed", "error", err, "since", in.Since, "as_of", in.AsOf,
			"tenant_id", in.TenantID, "environment_id", in.EnvironmentID, "contract_id", in.ContractID, "customer_id", in.CustomerID)
	}
	return unitFailures(err)
}

func (a *RevenueRecognitionActivities) BackfillRevenueActivity(ctx context.Context, in cronModels.BackfillRevenueActivityInput) error {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)

	defer heartbeat.Start(ctx, time.Minute)()

	err := a.recognitionService.Backfill(ctx)
	if err != nil {
		a.logger.Error(ctx, "revenue recognition backfill failed", "error", err, "tenant_id", in.TenantID, "environment_id", in.EnvironmentID)
	}
	return unitFailures(err)
}

// unitFailures stops Temporal retrying an activity whose failures are all unit failures, since a retry redoes them all
// and fails the same way; the next run retries them. An error with any other failure in it is retried.
func unitFailures(err error) error {
	if err == nil || !onlyUnitFailures(err) {
		return err
	}
	return temporal.NewNonRetryableApplicationError("revenue recognition units failed", "UnitFailures", err)
}

// onlyUnitFailures reports whether every failure joined in err is marked with ErrUnitFailed.
func onlyUnitFailures(err error) bool {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		if slices.Contains(children, domainJournal.ErrUnitFailed) {
			return true
		}
		for _, child := range children {
			if !onlyUnitFailures(child) {
				return false
			}
		}
		return len(children) > 0
	case interface{ Unwrap() error }:
		return onlyUnitFailures(e.Unwrap())
	}
	return false
}

func heartbeatCursor(ctx context.Context) *revrecsvc.RecognitionCursor {
	var recorded revrecsvc.RecognitionCursor
	if !activity.HasHeartbeatDetails(ctx) || activity.GetHeartbeatDetails(ctx, &recorded) != nil {
		return nil
	}
	return &recorded
}
