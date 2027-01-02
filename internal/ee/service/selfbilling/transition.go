package selfbilling

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/settings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// trialExpiryGrace allows for core's trial-end cron, which converts a trial within minutes. Still
// trialing after that means conversion is failing, e.g. no billing address for tax.
const trialExpiryGrace = time.Hour

// suspensionReason says why a tenant was suspended; it is sent with the tenant_suspended alert.
type suspensionReason string

const (
	suspensionReasonTrialExpired          suspensionReason = "trial_expired"
	suspensionReasonPaymentIncomplete     suspensionReason = "payment_incomplete"
	suspensionReasonSubscriptionCancelled suspensionReason = "subscription_cancelled"
	suspensionReasonAdminSuspended        suspensionReason = "admin_suspended"
)

// TenantStatusChange is an operator's request to move a tenant to Status. TrialDays and PlanID shape the fresh
// Flexprice Cloud trial of a move to trialing; zero values mean the plan's own trial length and the default plan.
type TenantStatusChange struct {
	Status    types.TenantInternalStatus
	TrialDays int
	PlanID    string
}

func (c TenantStatusChange) customTrial() bool {
	return c.TrialDays > 0 || c.PlanID != ""
}

// SetTenantStatus updates a tenant's internal status from the admin API, syncing its Flexprice Cloud
// subscription first inside a transaction so the local status only changes once Cloud succeeds.
func (s *selfBillingService) SetTenantStatus(ctx context.Context, tenantID string, change TenantStatusChange) (_ *tenant.Tenant, err error) {
	defer func() { s.logRemoteFailure(ctx, "set_tenant_status", tenantID, err) }()

	target := change.Status
	if err := target.Validate(); err != nil {
		return nil, err
	}
	if s.Config.Billing.Enabled && !s.Config.Billing.IsSelfBillingEnabled() {
		return nil, errMisconfigured
	}

	if types.GetTenantID(ctx) == "" {
		ctx = types.SetTenantID(ctx, tenantID)
	}

	var (
		prev         types.TenantInternalStatus
		updated      *tenant.Tenant
		trialCreated bool
	)

	err = s.DB.WithTx(ctx, func(ctx context.Context) error {
		// Cloud's create-subscription takes no idempotency key, so two changes for one tenant must not interleave.
		if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Key: "tenant_status:" + tenantID}); err != nil {
			return err
		}

		t, err := s.TenantRepo.GetForUpdate(ctx, tenantID)
		if err != nil {
			return err
		}
		prev = t.InternalStatus
		if prev == target {
			if change.customTrial() {
				return ierr.NewError("tenant is already trialing").
					WithHint("trial_days and plan_id apply only when a suspended tenant moves to trialing").
					Mark(ierr.ErrValidation)
			}
			updated = t
			return nil
		}
		// Reject cross-scope status writes before touching the shared row: skipping Cloud sync here
		// would let the owning deployment's next hourly sync revert the local change.
		if s.Config != nil && !s.Config.Billing.MatchesTenantScope(t.BillingScope) {
			return ierr.NewError("tenant belongs to another billing scope").
				WithHint("Manage this tenant's status from the deployment that owns its billing scope").
				WithReportableDetails(map[string]any{"tenant_id": tenantID, "billing_scope": t.BillingScope}).
				Mark(ierr.ErrInvalidOperation)
		}
		if prev == types.TenantInternalStatusActive && target == types.TenantInternalStatusTrialing {
			return ierr.NewError("cannot transition active tenant back to trialing").
				WithHint("Only transitions to suspended are allowed from active").
				Mark(ierr.ErrValidation)
		}

		trialCreated, err = s.syncRemoteForStatusChange(ctx, t, prev, change)
		if err != nil {
			return err
		}

		next := tenant.NewBuilder(t).WithInternalStatus(target).Build()
		if err := s.TenantRepo.Update(ctx, next); err != nil {
			return err
		}
		next.UpdatedAt = clock.Now()

		if target == types.TenantInternalStatusActive {
			if err := s.raiseProductionLimit(ctx); err != nil {
				return err
			}
			if err := s.ensureProductionEnv(ctx); err != nil {
				return err
			}
		}

		updated = next
		return nil
	})
	if err != nil {
		return nil, err
	}

	if prev != target {
		s.Logger.Info(ctx, "admin updated tenant status",
			"tenant_id", tenantID,
			"from", prev,
			"to", target,
			"trial_days", change.TrialDays,
			"plan_id", change.PlanID,
			"cloud_synced", s.billsTenant(updated),
		)

		event, reason := adminStatusAlert(target)
		trialPlanID := ""
		if event == alertTrialStarted {
			if !trialCreated {
				return updated, nil
			}
			trialPlanID = lo.CoalesceOrEmpty(change.PlanID, s.Config.Billing.DefaultPlanID)
		}

		s.notify(ctx, alert{
			Event:      event,
			TenantID:   updated.ID,
			TenantName: updated.Name,
			Email:      updated.BillingDetails.Email,
			FromStatus: prev,
			ToStatus:   target,
			Reason:     reason,
			TrialDays:  change.TrialDays,
			PlanID:     trialPlanID,
		})
	}

	return updated, nil
}

// syncRemoteForStatusChange moves the tenant's Flexprice Cloud subscription to match the change and reports whether it
// created a trial.
func (s *selfBillingService) syncRemoteForStatusChange(ctx context.Context, t *tenant.Tenant, from types.TenantInternalStatus, change TenantStatusChange) (bool, error) {
	tenantID := t.ID
	if !s.billsTenant(t) {
		if change.customTrial() {
			return false, ierr.NewError("trial_days and plan_id need Flexprice Cloud").
				WithHint("This tenant is not synced to Flexprice Cloud; omit trial_days and plan_id to change its status locally").
				Mark(ierr.ErrInvalidOperation)
		}
		return false, nil
	}

	extID := s.extID(tenantID)

	switch change.Status {
	case types.TenantInternalStatusActive:
		if from != types.TenantInternalStatusTrialing && from != types.TenantInternalStatusSuspended {
			return false, nil
		}
		sub, err := s.client.LatestSubscription(ctx, extID)
		if err != nil || sub == nil {
			return false, err
		}
		if sub.status == types.SubscriptionStatusTrialing {
			return false, s.client.ActivateTrial(ctx, sub.id)
		}
		return false, nil

	case types.TenantInternalStatusSuspended:
		sub, err := s.client.LatestSubscription(ctx, extID)
		if err != nil || sub == nil {
			return false, err
		}
		if sub.status != types.SubscriptionStatusCancelled {
			return false, s.client.CancelSubscription(ctx, sub.id, string(suspensionReasonAdminSuspended))
		}
		return false, nil

	case types.TenantInternalStatusTrialing:
		if from != types.TenantInternalStatusSuspended {
			return false, nil
		}
		return s.restartTrial(ctx, t, change)
	}

	return false, nil
}

// restartTrial gives a suspended tenant a trial on Flexprice Cloud and reports whether it created one. A trial that
// is still running is kept unless the change asks for a length or a plan.
func (s *selfBillingService) restartTrial(ctx context.Context, t *tenant.Tenant, change TenantStatusChange) (bool, error) {
	tenantID := t.ID
	extID := s.extID(tenantID)

	// Checked before anything is cancelled: Cloud rejecting the plan at create would leave the tenant with no trial.
	if change.PlanID != "" {
		usable, err := s.client.CanStartTrial(ctx, change.PlanID)
		if err != nil {
			return false, err
		}
		if !usable {
			return false, ierr.NewError("plan cannot start a trial on Flexprice Cloud").
				WithHintf("plan_id must be a plan on Flexprice Cloud with a %s monthly price; omit it to use the default plan", strings.ToUpper(s.Config.Billing.TrialCurrency())).
				WithReportableDetails(map[string]any{"plan_id": change.PlanID}).
				Mark(ierr.ErrValidation)
		}
	}

	sub, err := s.client.LatestSubscription(ctx, extID)
	if err != nil {
		return false, err
	}
	if sub == nil {
		in := customerInput{
			extID:    extID,
			name:     t.Name,
			email:    t.BillingDetails.Email,
			tenantID: tenantID,
		}
		if s.Config.Billing.TenantID != "" {
			in.legacyExtID = tenantID
		}
		if err := s.client.EnsureCustomer(ctx, in); err != nil {
			return false, err
		}
		// Re-check after EnsureCustomer in case a legacy customer was rekeyed and already has a subscription.
		sub, err = s.client.LatestSubscription(ctx, extID)
		if err != nil {
			return false, err
		}
	}

	runningTrial := sub != nil && sub.status == types.SubscriptionStatusTrialing && (sub.trialEnd == nil || sub.trialEnd.After(clock.Now()))
	if runningTrial && !change.customTrial() {
		return false, nil
	}

	if sub != nil && (sub.status == types.SubscriptionStatusIncomplete || sub.status == types.SubscriptionStatusTrialing) {
		if err := s.client.EndTrials(ctx, extID); err != nil {
			return false, err
		}
		sub, err = s.client.LatestSubscription(ctx, extID)
		if err != nil {
			return false, err
		}
	}
	if sub != nil && sub.status != types.SubscriptionStatusCancelled {
		if err := s.client.CancelSubscription(ctx, sub.id, string(suspensionReasonAdminSuspended)); err != nil {
			return false, err
		}
	}

	err = s.client.CreateTrial(ctx, trialInput{
		extID:     extID,
		planID:    change.PlanID,
		trialDays: change.TrialDays,
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

func adminStatusAlert(target types.TenantInternalStatus) (alertEvent, suspensionReason) {
	switch target {
	case types.TenantInternalStatusActive:
		return alertTenantActivated, ""
	case types.TenantInternalStatusSuspended:
		return alertTenantSuspended, suspensionReasonAdminSuspended
	default:
		return alertTrialStarted, ""
	}
}

// targetStatus is the status a tenant should have for its Flexprice Cloud subscription, and the
// reason when that is a suspension. A paid subscription activates the tenant; a trial that ended
// unpaid, was cancelled or never converted suspends it; an active tenant is never suspended.
func targetStatus(current types.TenantInternalStatus, sub *remoteSubscription, now time.Time) (types.TenantInternalStatus, suspensionReason) {
	if sub == nil {
		return current, ""
	}

	switch sub.status {
	case types.SubscriptionStatusActive:
		return types.TenantInternalStatusActive, ""

	case types.SubscriptionStatusIncomplete:
		if current == types.TenantInternalStatusTrialing {
			return types.TenantInternalStatusSuspended, suspensionReasonPaymentIncomplete
		}

	case types.SubscriptionStatusCancelled:
		if current == types.TenantInternalStatusTrialing {
			return types.TenantInternalStatusSuspended, suspensionReasonSubscriptionCancelled
		}

	case types.SubscriptionStatusTrialing:
		expired := sub.trialEnd != nil && now.After(sub.trialEnd.Add(trialExpiryGrace))
		if current == types.TenantInternalStatusTrialing && expired {
			return types.TenantInternalStatusSuspended, suspensionReasonTrialExpired
		}
	}
	return current, ""
}

// updateTenantStatus moves the tenant to its target status; an active tenant always gets a production environment. Safe to repeat.
func (s *selfBillingService) updateTenantStatus(ctx context.Context, t *tenant.Tenant, sub *remoteSubscription) (types.TenantInternalStatus, error) {
	ctx = types.SetTenantID(ctx, t.ID)

	var (
		current *tenant.Tenant
		next    types.TenantInternalStatus
		reason  suspensionReason
		changed bool
	)
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Serialize with SetTenantStatus and bypass L1/L2 cache so a stale read never suspends an activated tenant.
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: "tenant_status:" + t.ID}); err != nil {
			return err
		}

		fresh, err := s.TenantRepo.GetForUpdate(txCtx, t.ID)
		if err != nil {
			return err
		}
		current = fresh
		next, reason = targetStatus(fresh.InternalStatus, sub, clock.Now())
		if next == fresh.InternalStatus {
			return nil
		}

		// Re-read Cloud under the lock before transitioning from an earlier snapshot so a concurrent
		// admin suspension or trial restart is never overwritten with stale remote state.
		latest, err := s.client.LatestSubscription(txCtx, s.extID(t.ID))
		if err != nil {
			return err
		}
		sub = latest
		next, reason = targetStatus(fresh.InternalStatus, sub, clock.Now())
		if next == fresh.InternalStatus {
			return nil
		}

		updated := tenant.NewBuilder(fresh).WithInternalStatus(next).Build()
		if err := s.TenantRepo.Update(txCtx, updated); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return "", err
	}

	if changed {
		s.Logger.Info(ctx, "self-billing tenant status updated", "tenant_id", current.ID, "from", current.InternalStatus, "to", next, "reason", reason)

		event := alertTenantSuspended
		if next == types.TenantInternalStatusActive {
			event = alertTenantActivated
		}
		s.notify(ctx, alert{
			Event:      event,
			TenantID:   current.ID,
			TenantName: current.Name,
			Email:      current.BillingDetails.Email,
			FromStatus: current.InternalStatus,
			ToStatus:   next,
			Reason:     reason,
		})
	}

	if next != types.TenantInternalStatusActive {
		return next, nil
	}

	// A bought plan replaces the trial; one still running would otherwise end into an invoice.
	if sub != nil && sub.status == types.SubscriptionStatusActive {
		if err := s.client.EndTrials(ctx, s.extID(current.ID)); err != nil {
			return "", err
		}
	}

	if err := s.raiseProductionLimit(ctx); err != nil {
		return "", err
	}
	if err := s.ensureProductionEnv(ctx); err != nil {
		return "", err
	}
	return next, nil
}

// raiseProductionLimit allows at least one production environment and keeps a higher limit.
func (s *selfBillingService) raiseProductionLimit(ctx context.Context) error {
	setting, err := s.settings.GetSettingByKeyUnchecked(ctx, types.SettingKeyTenantConfig)
	if err != nil {
		return err
	}

	cfg, err := utils.ToStruct[settings.TenantConfig](setting.Value)
	if err == nil && cfg.Production >= 1 {
		return nil
	}

	_, err = s.settings.UpdateSettingByKey(ctx, types.SettingKeyTenantConfig, &dto.UpdateSettingRequest{
		Value: map[string]interface{}{"production": 1},
	})
	return err
}

func (s *selfBillingService) ensureProductionEnv(ctx context.Context) error {
	n, err := s.EnvironmentRepo.CountByType(ctx, types.EnvironmentProduction)
	if err != nil || n > 0 {
		return err
	}

	_, err = s.envs.CreateEnvironment(ctx, dto.CreateEnvironmentRequest{
		Name: types.EnvironmentProduction.DisplayTitle(),
		Type: string(types.EnvironmentProduction),
	})
	if err == nil {
		return nil
	}

	// A concurrent activation may have created it first, so the limit refused ours.
	if n, cerr := s.EnvironmentRepo.CountByType(ctx, types.EnvironmentProduction); cerr == nil && n > 0 {
		return nil
	}
	return err
}
