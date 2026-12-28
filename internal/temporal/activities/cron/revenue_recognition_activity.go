package cron

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/ee/service"
	accountingsvc "github.com/flexprice/flexprice/internal/ee/service/accounting"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

type RevenueRecognitionActivities struct {
	recognitionService revrecsvc.RevenueRecognitionService
	billing            billingsvc.BillingAccountingService
	accounting         accountingsvc.AccountingService
	settings           service.SettingsService
	logger             *logger.Logger
}

func NewRevenueRecognitionActivities(
	recognitionService revrecsvc.RevenueRecognitionService,
	billing billingsvc.BillingAccountingService,
	accounting accountingsvc.AccountingService,
	settings service.SettingsService,
	log *logger.Logger,
) *RevenueRecognitionActivities {
	return &RevenueRecognitionActivities{
		recognitionService: recognitionService,
		billing:            billing,
		accounting:         accounting,
		settings:           settings,
		logger:             log,
	}
}

// billingLookback: the daily run re-reads a week of billing, so a failed post is retried for a week.
const billingLookback = 7 * 24 * time.Hour

// RecognizeRevenueActivity posts changed billing and recalculates revenue in every enabled environment the input selects.
func (a *RevenueRecognitionActivities) RecognizeRevenueActivity(ctx context.Context, in cronModels.RevenueRecognitionInput) error {
	defer heartbeat.Start(ctx, time.Minute)()

	targets, err := a.enabledTargets(ctx, in)
	if err != nil {
		return err
	}

	var errs []error
	for _, cfg := range targets {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, cfg.TenantID), cfg.EnvironmentID)
		req := accountingsvc.HandleEventsRequest{Scope: domainJournal.Scope{ContractID: in.ContractID, CustomerID: in.CustomerID}}
		if req.Scope.IsEmpty() {
			req.Scope.EnvironmentID = cfg.EnvironmentID
		}
		// Only the daily run names no environment; a run someone starts covers all of its scope's history.
		if in.EnvironmentID == "" {
			req.Since = clock.Now().Add(-billingLookback)
		}

		// A failed list does not stop the revenue run.
		var listErr error
		req.Events, listErr = a.billing.EventsSince(envCtx, req.Since, req.Scope)
		err := errors.Join(listErr, a.accounting.HandleEvents(envCtx, req))
		if err != nil {
			a.logger.Error(envCtx, "revenue recognition run failed", "error", err, "since", req.Since,
				"tenant_id", cfg.TenantID, "environment_id", cfg.EnvironmentID, "contract_id", in.ContractID, "customer_id", in.CustomerID)
			errs = append(errs, err)
		}
	}
	return unitFailures(errors.Join(errs...))
}

// enabledTargets is the enabled environments the input selects. A run that names its environment reads only that
// environment's setting, so another tenant's failure cannot stop it.
func (a *RevenueRecognitionActivities) enabledTargets(ctx context.Context, in cronModels.RevenueRecognitionInput) ([]types.TenantEnvironment, error) {
	if in.TenantID != "" && in.EnvironmentID != "" {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)
		enabled, err := a.settings.IsFeatureEnabled(envCtx, types.FeatureFlagRevRec)
		if err != nil || !enabled {
			return nil, err
		}
		return []types.TenantEnvironment{{TenantID: in.TenantID, EnvironmentID: in.EnvironmentID}}, nil
	}

	all, err := a.settings.ListEnabledEnvironments(ctx, types.FeatureFlagRevRec)
	if err != nil || in.TenantID == "" {
		return all, err
	}
	return slices.DeleteFunc(all, func(target types.TenantEnvironment) bool { return target.TenantID != in.TenantID }), nil
}

// BackfillRevenueActivity syncs contracts and POBs, then posts all billing and recalculates all revenue.
func (a *RevenueRecognitionActivities) BackfillRevenueActivity(ctx context.Context, in cronModels.BackfillRevenueActivityInput) error {
	defer heartbeat.Start(ctx, time.Minute)()
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)

	syncErr := a.recognitionService.Backfill(ctx)
	req := accountingsvc.HandleEventsRequest{Scope: domainJournal.Scope{EnvironmentID: in.EnvironmentID}}
	var listErr error
	req.Events, listErr = a.billing.EventsSince(ctx, req.Since, req.Scope)

	err := errors.Join(syncErr, listErr, a.accounting.HandleEvents(ctx, req))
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
