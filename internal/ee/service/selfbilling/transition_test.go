package selfbilling

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var activeSub = &remoteSubscription{id: "sub_us:t1", status: types.SubscriptionStatusActive}

func TestTargetStatus(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	sub := func(status types.SubscriptionStatus) *remoteSubscription {
		return &remoteSubscription{id: "s", status: status}
	}
	trialEndedAt := func(trialEnd time.Time) *remoteSubscription {
		return &remoteSubscription{id: "s", status: types.SubscriptionStatusTrialing, trialEnd: &trialEnd}
	}
	activeEndedAt := func(trialEnd time.Time) *remoteSubscription {
		return &remoteSubscription{id: "s", status: types.SubscriptionStatusActive, trialEnd: &trialEnd}
	}
	trialing, active, suspended := types.TenantInternalStatusTrialing, types.TenantInternalStatusActive, types.TenantInternalStatusSuspended

	tests := []struct {
		name       string
		current    types.TenantInternalStatus
		sub        *remoteSubscription
		want       types.TenantInternalStatus
		wantReason suspensionReason
	}{
		{"no_subscription_keeps_trialing", trialing, nil, trialing, ""},
		{"no_subscription_keeps_active", active, nil, active, ""},
		{"no_subscription_keeps_suspended", suspended, nil, suspended, ""},
		{"trialing_subscription_keeps_trialing", trialing, sub(types.SubscriptionStatusTrialing), trialing, ""},
		{"paid_activates_trialing", trialing, sub(types.SubscriptionStatusActive), active, ""},
		{"paid_restores_suspended", suspended, sub(types.SubscriptionStatusActive), active, ""},
		{"paid_keeps_active", active, sub(types.SubscriptionStatusActive), active, ""},
		{"unpaid_trial_end_suspends", trialing, sub(types.SubscriptionStatusIncomplete), suspended, suspensionReasonPaymentIncomplete},
		{"cancelled_trial_suspends", trialing, sub(types.SubscriptionStatusCancelled), suspended, suspensionReasonSubscriptionCancelled},
		{"active_never_suspended_on_cancel", active, sub(types.SubscriptionStatusCancelled), active, ""},
		{"active_never_suspended_on_unpaid", active, sub(types.SubscriptionStatusIncomplete), active, ""},
		{"suspended_stays_on_cancel", suspended, sub(types.SubscriptionStatusCancelled), suspended, ""},
		{"paused_ignored", trialing, sub(types.SubscriptionStatusPaused), trialing, ""},
		{"trial_not_yet_ended_keeps_trialing", trialing, trialEndedAt(now.Add(24 * time.Hour)), trialing, ""},
		{"trial_ended_within_grace_keeps_trialing", trialing, trialEndedAt(now.Add(-30 * time.Minute)), trialing, ""},
		{"trial_ended_exactly_at_grace_keeps_trialing", trialing, trialEndedAt(now.Add(-trialExpiryGrace)), trialing, ""},
		{"trial_expired_past_grace_suspends", trialing, trialEndedAt(now.Add(-2 * time.Hour)), suspended, suspensionReasonTrialExpired},
		{"expired_trial_never_suspends_active", active, trialEndedAt(now.Add(-48 * time.Hour)), active, ""},
		{"expired_trial_keeps_suspended", suspended, trialEndedAt(now.Add(-48 * time.Hour)), suspended, ""},
		{"converted_after_expiry_activates", trialing, activeEndedAt(now.Add(-48 * time.Hour)), active, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, reason := targetStatus(tt.current, tt.sub, now)
			assert.Equal(t, tt.want, status)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

func TestUpdateTenantStatus_ActiveUnlocksProduction(t *testing.T) {
	tests := []struct {
		name          string
		from          types.TenantInternalStatus
		prodLimit     int // 0 = leave the default
		wantProdLimit int
	}{
		{"trialing_to_active", types.TenantInternalStatusTrialing, 0, 1},
		{"suspended_to_active", types.TenantInternalStatusSuspended, 0, 1},
		{"already_active_is_repaired", types.TenantInternalStatusActive, 0, 1},
		{"higher_limit_kept", types.TenantInternalStatusTrialing, 3, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeClient()
			fc.subs["us:t1"] = activeSub
			s, d := newTestService(fc)
			seedTenant(t, d, "t1", tt.from)
			ctx := tenantCtx("t1")
			if tt.prodLimit > 0 {
				_, err := s.settings.UpdateSettingByKey(ctx, types.SettingKeyTenantConfig, &dto.UpdateSettingRequest{
					Value: map[string]interface{}{"production": tt.prodLimit},
				})
				require.NoError(t, err)
			}

			for i := 0; i < 2; i++ {
				got, err := d.tenants.GetByID(ctx, "t1")
				require.NoError(t, err)
				status, err := s.updateTenantStatus(ctx, got, activeSub)
				require.NoError(t, err)
				assert.Equal(t, types.TenantInternalStatusActive, status)
			}

			got, err := d.tenants.GetByID(ctx, "t1")
			require.NoError(t, err)
			assert.Equal(t, types.TenantInternalStatusActive, got.InternalStatus)

			setting, err := s.settings.GetSettingByKeyUnchecked(ctx, types.SettingKeyTenantConfig)
			require.NoError(t, err)
			assert.EqualValues(t, tt.wantProdLimit, setting.Value["production"])
			assert.Equal(t, 1, productionEnvs(t, d, "t1"))
		})
	}
}

// racingEnvStore inserts a production environment right after the first count, as a concurrent activation would.
type racingEnvStore struct {
	*testutil.InMemoryEnvironmentStore
	counts int
}

func (r *racingEnvStore) CountByType(ctx context.Context, envType types.EnvironmentType) (int, error) {
	r.counts++
	n, err := r.InMemoryEnvironmentStore.CountByType(ctx, envType)
	if r.counts == 1 {
		winner := &environment.Environment{
			ID:        "env_winner",
			Name:      "Production",
			Type:      types.EnvironmentProduction,
			BaseModel: types.GetDefaultBaseModel(ctx),
		}
		if cerr := r.InMemoryEnvironmentStore.Create(ctx, winner); cerr != nil {
			return 0, cerr
		}
	}
	return n, err
}

func TestUpdateTenantStatus_EnvCreationRaceTreatedAsDone(t *testing.T) {
	fc := newFakeClient()
	fc.subs["us:t1"] = activeSub
	s, d := newTestService(fc)
	seedTenant(t, d, "t1", types.TenantInternalStatusTrialing)
	racing := &racingEnvStore{InMemoryEnvironmentStore: d.envs}
	s.EnvironmentRepo = racing
	s.envs = service.NewEnvironmentService(racing, service.NewEnvAccessService(s.Config), s.settings, s.ServiceParams)

	tn, err := d.tenants.GetByID(context.Background(), "t1")
	require.NoError(t, err)
	_, err = s.updateTenantStatus(tenantCtx("t1"), tn, activeSub)
	require.NoError(t, err)

	// The first read saw 0, CreateEnvironment's limit check refused ours, the recount found the winner.
	assert.Equal(t, 3, racing.counts)
	assert.Equal(t, 1, productionEnvs(t, d, "t1"))

	got, err := d.tenants.GetByID(context.Background(), "t1")
	require.NoError(t, err)
	assert.Equal(t, types.TenantInternalStatusActive, got.InternalStatus)
}

func TestUpdateTenantStatus_NotActiveLeavesProductionLocked(t *testing.T) {
	fc := newFakeClient()
	sub := &remoteSubscription{id: "sub_us:t1", status: types.SubscriptionStatusIncomplete}
	fc.subs["us:t1"] = sub
	s, d := newTestService(fc)
	seedTenant(t, d, "t1", types.TenantInternalStatusTrialing)
	tn, err := d.tenants.GetByID(context.Background(), "t1")
	require.NoError(t, err)

	status, err := s.updateTenantStatus(tenantCtx("t1"), tn, sub)
	require.NoError(t, err)

	assert.Equal(t, types.TenantInternalStatusSuspended, status)
	assert.Equal(t, 0, productionEnvs(t, d, "t1"))
}

// staleGetByIDTenantStore returns a cached snapshot from GetByID while GetForUpdate reads the latest store row,
// mirroring another pod whose L1 cache still holds pre-activation status after admin activated the tenant.
type staleGetByIDTenantStore struct {
	*testutil.InMemoryTenantStore
	cached *tenant.Tenant
}

func (s *staleGetByIDTenantStore) GetByID(_ context.Context, _ string) (*tenant.Tenant, error) {
	return s.cached, nil
}

func TestUpdateTenantStatus_StaleReadNeverSuspendsActiveTenant(t *testing.T) {
	fc := newFakeClient()
	s, d := newTestService(fc)
	sink := newAlertSink(t, s)
	seedTenant(t, d, "t1", types.TenantInternalStatusActive)
	stale := &tenant.Tenant{
		ID:             "t1",
		Name:           "t1",
		Status:         types.StatusPublished,
		InternalStatus: types.TenantInternalStatusTrialing,
	}
	s.TenantRepo = &staleGetByIDTenantStore{InMemoryTenantStore: d.tenants, cached: stale}
	fc.summaries["us:t1"] = &remoteSummary{
		subscription: &remoteSubscription{id: "sub_us:t1", status: types.SubscriptionStatusIncomplete},
	}

	got, err := s.Summary(tenantCtx("t1"), "t1")
	require.NoError(t, err)
	assert.Equal(t, types.TenantInternalStatusActive, got.Status)

	stored, err := d.tenants.GetForUpdate(context.Background(), "t1")
	require.NoError(t, err)
	assert.Equal(t, types.TenantInternalStatusActive, stored.InternalStatus)
	assert.Empty(t, sink.waitFor(t, 0))
}

func TestUpdateTenantStatus_StaleRemoteReadNeverOverridesAdminTransition(t *testing.T) {
	tests := []struct {
		name      string
		committed types.TenantInternalStatus
		staleSub  *remoteSubscription
		latestSub *remoteSubscription
	}{
		{
			name:      "restarted_trial_not_suspended_by_stale_cancelled",
			committed: types.TenantInternalStatusTrialing,
			staleSub:  &remoteSubscription{id: "sub_old", status: types.SubscriptionStatusCancelled},
			latestSub: &remoteSubscription{id: "sub_new", status: types.SubscriptionStatusTrialing},
		},
		{
			name:      "admin_suspension_not_reactivated_by_stale_active",
			committed: types.TenantInternalStatusSuspended,
			staleSub:  &remoteSubscription{id: "sub_old", status: types.SubscriptionStatusActive},
			latestSub: &remoteSubscription{id: "sub_old", status: types.SubscriptionStatusCancelled},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeClient()
			fc.subs["us:t1"] = tt.latestSub
			s, d := newTestService(fc)
			sink := newAlertSink(t, s)
			seedTenant(t, d, "t1", tt.committed)

			tn, err := d.tenants.GetByID(context.Background(), "t1")
			require.NoError(t, err)

			status, err := s.updateTenantStatus(tenantCtx("t1"), tn, tt.staleSub)
			require.NoError(t, err)
			assert.Equal(t, tt.committed, status)

			stored, err := d.tenants.GetForUpdate(context.Background(), "t1")
			require.NoError(t, err)
			assert.Equal(t, tt.committed, stored.InternalStatus)
			assert.Empty(t, fc.trialsEnded)
			assert.Empty(t, sink.waitFor(t, 0))
		})
	}
}

func TestUpdateTenantStatus_Alerts(t *testing.T) {
	sub := func(status types.SubscriptionStatus) *remoteSubscription {
		return &remoteSubscription{id: "sub_us:t1", status: status}
	}
	trialing, active, suspended := types.TenantInternalStatusTrialing, types.TenantInternalStatusActive, types.TenantInternalStatusSuspended

	expiredTrial := &remoteSubscription{
		id:       "sub_us:t1",
		status:   types.SubscriptionStatusTrialing,
		trialEnd: lo.ToPtr(time.Now().Add(-2 * trialExpiryGrace)),
	}

	tests := []struct {
		name       string
		from       types.TenantInternalStatus
		sub        *remoteSubscription
		wantEvent  alertEvent // empty = no alert
		wantTo     types.TenantInternalStatus
		wantReason suspensionReason
	}{
		{"trialing_to_active", trialing, sub(types.SubscriptionStatusActive), alertTenantActivated, active, ""},
		{"suspended_to_active", suspended, sub(types.SubscriptionStatusActive), alertTenantActivated, active, ""},
		{"trialing_to_suspended", trialing, sub(types.SubscriptionStatusIncomplete), alertTenantSuspended, suspended, suspensionReasonPaymentIncomplete},
		{"cancelled_to_suspended", trialing, sub(types.SubscriptionStatusCancelled), alertTenantSuspended, suspended, suspensionReasonSubscriptionCancelled},
		{"expired_trial_to_suspended", trialing, expiredTrial, alertTenantSuspended, suspended, suspensionReasonTrialExpired},
		{"active_unchanged", active, sub(types.SubscriptionStatusActive), "", active, ""},
		{"trialing_unchanged", trialing, sub(types.SubscriptionStatusTrialing), "", trialing, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newFakeClient()
			fc.subs["us:t1"] = tt.sub
			s, d := newTestService(fc)
			sink := newAlertSink(t, s)
			require.NoError(t, d.tenants.Create(context.Background(), &tenant.Tenant{
				ID:             "t1",
				Name:           "t1",
				Status:         types.StatusPublished,
				InternalStatus: tt.from,
				BillingDetails: tenant.TenantBillingDetails{Email: "a@acme.io"},
			}))
			tn, err := d.tenants.GetByID(context.Background(), "t1")
			require.NoError(t, err)

			status, err := s.updateTenantStatus(tenantCtx("t1"), tn, tt.sub)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTo, status)

			if tt.wantEvent == "" {
				assert.Empty(t, sink.waitFor(t, 0))
				return
			}

			got := sink.waitFor(t, 1)
			assert.Equal(t, alert{
				Event:      tt.wantEvent,
				TenantID:   "t1",
				TenantName: "t1",
				Email:      "a@acme.io",
				Region:     "us",
				FromStatus: tt.from,
				ToStatus:   tt.wantTo,
				Reason:     tt.wantReason,
				OccurredAt: got[0].OccurredAt,
			}, got[0])
		})
	}
}

func TestSetTenantStatus(t *testing.T) {
	trialing, active, suspended := types.TenantInternalStatusTrialing, types.TenantInternalStatusActive, types.TenantInternalStatusSuspended

	t.Run("trialing to active activates remote trial and unlocks production", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_trial", planID: "plan_1", status: types.SubscriptionStatusTrialing}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: active})
		require.NoError(t, err)
		assert.Equal(t, active, got.InternalStatus)
		assert.False(t, got.UpdatedAt.IsZero())
		assert.Equal(t, []string{"sub_trial"}, fc.activatedSubs)
		assert.Empty(t, fc.cancelledSubs)
		assert.Equal(t, types.SubscriptionStatusActive, fc.subs["us:t1"].status)
		assert.Equal(t, 1, productionEnvs(t, d, "t1"))

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, active, stored.InternalStatus)

		alerts := sink.waitFor(t, 1)
		assert.Equal(t, alertTenantActivated, alerts[0].Event)
		assert.Equal(t, trialing, alerts[0].FromStatus)
		assert.Equal(t, active, alerts[0].ToStatus)
	})

	t.Run("trialing to active leaves tenant unchanged when remote fails", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_trial", planID: "plan_1", status: types.SubscriptionStatusTrialing}
		fc.activateErr = ierr.NewError("cloud down").Mark(ierr.ErrHTTPClient)
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: active})
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Equal(t, []string{"sub_trial"}, fc.activatedSubs)
		assert.Equal(t, 0, productionEnvs(t, d, "t1"))

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, trialing, stored.InternalStatus)
		assert.Empty(t, sink.waitFor(t, 0))
	})

	t.Run("active to suspended cancels remote subscription", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_active", planID: "plan_1", status: types.SubscriptionStatusActive}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", active)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: suspended})
		require.NoError(t, err)
		assert.Equal(t, suspended, got.InternalStatus)
		assert.Equal(t, []string{"sub_active|admin_suspended"}, fc.cancelledSubs)
		assert.Empty(t, fc.activatedSubs)
		assert.Equal(t, types.SubscriptionStatusCancelled, fc.subs["us:t1"].status)

		alerts := sink.waitFor(t, 1)
		assert.Equal(t, alertTenantSuspended, alerts[0].Event)
		assert.Equal(t, suspensionReasonAdminSuspended, alerts[0].Reason)
	})

	t.Run("trialing to suspended cancels remote trial", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_trial", planID: "plan_1", status: types.SubscriptionStatusTrialing}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: suspended})
		require.NoError(t, err)
		assert.Equal(t, suspended, got.InternalStatus)
		assert.Equal(t, []string{"sub_trial|admin_suspended"}, fc.cancelledSubs)
	})

	t.Run("suspend leaves tenant unchanged when remote cancel fails", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_active", planID: "plan_1", status: types.SubscriptionStatusActive}
		fc.cancelErr = ierr.NewError("cloud down").Mark(ierr.ErrHTTPClient)
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", active)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: suspended})
		require.Error(t, err)
		assert.Nil(t, got)

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, active, stored.InternalStatus)
	})

	t.Run("suspend skips remote cancel when already cancelled", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_done", planID: "plan_1", status: types.SubscriptionStatusCancelled}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", active)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: suspended})
		require.NoError(t, err)
		assert.Equal(t, suspended, got.InternalStatus)
		assert.Empty(t, fc.cancelledSubs)
	})

	t.Run("active to trialing is rejected", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_active", planID: "plan_1", status: types.SubscriptionStatusActive}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", active)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.Nil(t, got)
		assert.Empty(t, fc.activatedSubs)
		assert.Empty(t, fc.cancelledSubs)
		assert.Zero(t, fc.trialsStarted)
		assert.Empty(t, sink.waitFor(t, 0))

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, active, stored.InternalStatus)
	})

	t.Run("suspended to trialing creates a fresh remote trial when prior subscription is cancelled", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_old", planID: "plan_1", status: types.SubscriptionStatusCancelled}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, 1, fc.trialsStarted)
		assert.Equal(t, []trialInput{{extID: "us:t1"}}, fc.createdTrials)
		assert.Empty(t, fc.cancelledSubs)
		assert.Equal(t, types.SubscriptionStatusTrialing, fc.subs["us:t1"].status)

		alerts := sink.waitFor(t, 1)
		assert.Equal(t, alertTrialStarted, alerts[0].Event)
		assert.Equal(t, suspended, alerts[0].FromStatus)
		assert.Equal(t, trialing, alerts[0].ToStatus)
		assert.Zero(t, alerts[0].TrialDays)
		assert.Equal(t, s.Config.Billing.DefaultPlanID, alerts[0].PlanID)
	})

	t.Run("suspended to trialing creates the trial on the chosen plan", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_old", planID: "plan_1", status: types.SubscriptionStatusCancelled}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, PlanID: "plan_custom"})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []trialInput{{extID: "us:t1", planID: "plan_custom"}}, fc.createdTrials)

		alerts := sink.waitFor(t, 1)
		assert.Equal(t, alertTrialStarted, alerts[0].Event)
		assert.Equal(t, "plan_custom", alerts[0].PlanID)
	})

	t.Run("suspended to trialing replaces a running trial when a plan is chosen", func(t *testing.T) {
		trialEnd := time.Now().Add(48 * time.Hour)
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_running", planID: "plan_1", status: types.SubscriptionStatusTrialing, trialEnd: &trialEnd}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, PlanID: "plan_custom"})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []trialInput{{extID: "us:t1", planID: "plan_custom"}}, fc.createdTrials)
		assert.Equal(t, "sub_new_us:t1", fc.subs["us:t1"].id)
	})

	t.Run("suspended to trialing creates the trial with the chosen length", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_old", planID: "plan_1", status: types.SubscriptionStatusCancelled}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, TrialDays: 30})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []trialInput{{extID: "us:t1", trialDays: 30}}, fc.createdTrials)

		alerts := sink.waitFor(t, 1)
		assert.Equal(t, alertTrialStarted, alerts[0].Event)
		assert.Equal(t, 30, alerts[0].TrialDays)
	})

	t.Run("suspended to trialing keeps a running trial when no length is chosen", func(t *testing.T) {
		trialEnd := time.Now().Add(48 * time.Hour)
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_running", planID: "plan_1", status: types.SubscriptionStatusTrialing, trialEnd: &trialEnd}
		s, d := newTestService(fc)
		sink := newAlertSink(t, s)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Zero(t, fc.trialsStarted)
		assert.Equal(t, "sub_running", fc.subs["us:t1"].id)
		assert.Empty(t, sink.waitFor(t, 0))
	})

	t.Run("suspended to trialing on an unusable plan leaves the running trial alone", func(t *testing.T) {
		trialEnd := time.Now().Add(48 * time.Hour)
		fc := newFakeClient()
		fc.unusablePlans = map[string]bool{"plan_typo": true}
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_running", planID: "plan_1", status: types.SubscriptionStatusTrialing, trialEnd: &trialEnd}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, TrialDays: 14, PlanID: "plan_typo"})
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.Nil(t, got)
		assert.Empty(t, fc.trialsEnded)
		assert.Empty(t, fc.cancelledSubs)
		assert.Equal(t, "sub_running", fc.subs["us:t1"].id)

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, suspended, stored.InternalStatus)
	})

	t.Run("suspended to trialing replaces a running trial when a length is chosen", func(t *testing.T) {
		trialEnd := time.Now().Add(48 * time.Hour)
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_running", planID: "plan_1", status: types.SubscriptionStatusTrialing, trialEnd: &trialEnd}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, TrialDays: 7})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []string{"us:t1"}, fc.trialsEnded)
		assert.Equal(t, []trialInput{{extID: "us:t1", trialDays: 7}}, fc.createdTrials)
		assert.Equal(t, "sub_new_us:t1", fc.subs["us:t1"].id)
	})

	t.Run("suspended to trialing ends incomplete trial before creating a fresh trial", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_inc", planID: "plan_1", status: types.SubscriptionStatusIncomplete}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []string{"us:t1"}, fc.trialsEnded)
		assert.Equal(t, 1, fc.trialsStarted)
		assert.Equal(t, types.SubscriptionStatusTrialing, fc.subs["us:t1"].status)
	})

	t.Run("suspended to trialing replaces an expired trial subscription", func(t *testing.T) {
		expired := time.Now().Add(-2 * time.Hour)
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_expired", planID: "plan_1", status: types.SubscriptionStatusTrialing, trialEnd: &expired}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []string{"us:t1"}, fc.trialsEnded)
		assert.Equal(t, 1, fc.trialsStarted)
		assert.Equal(t, "sub_new_us:t1", fc.subs["us:t1"].id)
	})

	t.Run("suspended to trialing cancels existing live subscription discovered after legacy customer rekey", func(t *testing.T) {
		fc := newFakeClient()
		fc.onEnsure = func(extID string) {
			fc.subs[extID] = &remoteSubscription{id: "sub_legacy", planID: "plan_1", status: types.SubscriptionStatusActive}
		}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Equal(t, []string{"sub_legacy|admin_suspended"}, fc.cancelledSubs)
		assert.Equal(t, 1, fc.trialsStarted)
	})

	t.Run("suspended to trialing ensures customer when no remote subscription exists", func(t *testing.T) {
		fc := newFakeClient()
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Contains(t, fc.customers, "us:t1")
		assert.Equal(t, 1, fc.trialsStarted)
	})

	t.Run("suspended to trialing leaves tenant suspended when remote trial creation fails", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_old", planID: "plan_1", status: types.SubscriptionStatusCancelled}
		fc.createTrialErr = ierr.NewError("cloud down").Mark(ierr.ErrHTTPClient)
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Equal(t, 1, fc.trialsStarted)

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, suspended, stored.InternalStatus)
	})

	t.Run("same status is a no-op", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_trial", planID: "plan_1", status: types.SubscriptionStatusTrialing}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.NoError(t, err)
		assert.Equal(t, trialing, got.InternalStatus)
		assert.Empty(t, fc.activatedSubs)
		assert.Empty(t, fc.cancelledSubs)
	})

	t.Run("a trial length for an already trialing tenant is rejected", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_trial", planID: "plan_1", status: types.SubscriptionStatusTrialing}
		s, d := newTestService(fc)
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, TrialDays: 30})
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.Nil(t, got)
		assert.Zero(t, fc.trialsStarted)
	})

	t.Run("a trial length without Cloud sync is rejected", func(t *testing.T) {
		s, d := newTestService(nil)
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, TrialDays: 30})
		require.Error(t, err)
		assert.Nil(t, got)

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, suspended, stored.InternalStatus)
	})

	t.Run("self-billing enabled but incomplete refuses the change", func(t *testing.T) {
		s, d := newTestService(nil)
		s.Config.Billing.APIKey = ""
		seedTenant(t, d, "t1", suspended)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing})
		require.ErrorIs(t, err, errMisconfigured)
		assert.Nil(t, got)

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, suspended, stored.InternalStatus)
	})

	t.Run("self-billing disabled updates local status only", func(t *testing.T) {
		s, d := newTestService(nil)
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: active})
		require.NoError(t, err)
		assert.Equal(t, active, got.InternalStatus)
		assert.Equal(t, 1, productionEnvs(t, d, "t1"))
	})

	t.Run("billing tenant skips remote sync", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_trial", planID: "plan_1", status: types.SubscriptionStatusTrialing}
		s, d := newTestService(fc)
		s.Config.Billing.TenantID = "t1"
		seedTenant(t, d, "t1", trialing)

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: active})
		require.NoError(t, err)
		assert.Equal(t, active, got.InternalStatus)
		assert.Empty(t, fc.activatedSubs)
	})

	t.Run("foreign scope tenant is rejected without mutating local status or Cloud", func(t *testing.T) {
		fc := newFakeClient()
		fc.subs["us:t1"] = &remoteSubscription{id: "sub_active", planID: "plan_1", status: types.SubscriptionStatusActive}
		s, d := newTestService(fc)
		require.NoError(t, d.tenants.Create(context.Background(), &tenant.Tenant{
			ID:             "t1",
			Name:           "t1",
			Status:         types.StatusPublished,
			InternalStatus: active,
			BillingScope:   "partner",
		}))

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: suspended})
		require.Error(t, err)
		assert.True(t, ierr.IsInvalidOperation(err))
		assert.Nil(t, got)
		assert.Empty(t, fc.cancelledSubs)

		stored, err := d.tenants.GetByID(context.Background(), "t1")
		require.NoError(t, err)
		assert.Equal(t, active, stored.InternalStatus)
	})

	t.Run("foreign scope tenant with unchanged status is a no-op", func(t *testing.T) {
		fc := newFakeClient()
		s, d := newTestService(fc)
		require.NoError(t, d.tenants.Create(context.Background(), &tenant.Tenant{
			ID:             "t1",
			Name:           "t1",
			Status:         types.StatusPublished,
			InternalStatus: active,
			BillingScope:   "partner",
		}))

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: active})
		require.NoError(t, err)
		assert.Equal(t, active, got.InternalStatus)
		assert.Empty(t, fc.activatedSubs)
		assert.Empty(t, fc.cancelledSubs)
	})

	t.Run("foreign scope tenant rejects custom trial options", func(t *testing.T) {
		s, d := newTestService(newFakeClient())
		require.NoError(t, d.tenants.Create(context.Background(), &tenant.Tenant{
			ID:             "t1",
			Name:           "t1",
			Status:         types.StatusPublished,
			InternalStatus: suspended,
			BillingScope:   "partner",
		}))

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: trialing, TrialDays: 14})
		require.Error(t, err)
		assert.True(t, ierr.IsInvalidOperation(err))
		assert.Nil(t, got)
	})

	t.Run("invalid target status fails validation", func(t *testing.T) {
		s, _ := newTestService(newFakeClient())

		got, err := s.SetTenantStatus(context.Background(), "t1", TenantStatusChange{Status: "deleted"})
		require.Error(t, err)
		assert.True(t, ierr.IsValidation(err))
		assert.Nil(t, got)
	})

	t.Run("missing tenant returns error without calling remote", func(t *testing.T) {
		fc := newFakeClient()
		s, _ := newTestService(fc)

		got, err := s.SetTenantStatus(context.Background(), "tenant_missing", TenantStatusChange{Status: active})
		require.Error(t, err)
		assert.Nil(t, got)
		assert.Empty(t, fc.activatedSubs)
	})
}
