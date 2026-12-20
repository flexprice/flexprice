//go:build pgintegration

package ent

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// The in-memory store mirrors this predicate, but only real Postgres executes the sqljson
// Path/Or the guard actually depends on. Run with:
//
//	go test -tags pgintegration ./internal/repository/ent -run TestCheckoutConfigFilter_SubscriptionActions
func TestCheckoutConfigFilter_SubscriptionActions(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), "env_orfilter_test")
	repo := NewCheckoutSessionRepository(client, log)

	// Unique per run: cleanup soft-deletes (status=archived), so fixed ids would collide on
	// the primary key the second time this test is run against the same database.
	runID := types.GenerateUUIDWithPrefix("orfilter")
	subID := "subs_shared_" + runID
	customerID := "cust_" + runID
	base := types.GetDefaultBaseModel(ctx)

	mk := func(id string, action types.CheckoutAction, cfgJSON types.CheckoutConfiguration) *domainCheckout.CheckoutSession {
		return &domainCheckout.CheckoutSession{
			ID:              id,
			EnvironmentID:   types.GetEnvironmentID(ctx),
			CustomerID:      customerID,
			Action:          action,
			CheckoutStatus:  types.CheckoutStatusPending,
			PaymentProvider: types.CheckoutPaymentProviderRazorpay,
			Configuration:   domainCheckout.ToJSONBCheckoutConfiguration(cfgJSON),
			ExpiresAt:       time.Now().UTC().Add(time.Hour),
			BaseModel:       base,
		}
	}

	sessions := []*domainCheckout.CheckoutSession{
		mk("cs_create_"+runID, types.CheckoutActionCreateSubscription, types.CheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{SubscriptionID: subID},
		}),
		mk("cs_diff_"+runID, types.CheckoutActionCreateSubscription, types.CheckoutConfiguration{
			CreateSubscriptionParams: &types.CreateSubscriptionParams{SubscriptionID: "subs_other_" + runID},
		}),
		mk("cs_modify_"+runID, types.CheckoutActionModifySubscription, types.CheckoutConfiguration{
			ModifySubscriptionParams: &types.ModifySubscriptionParams{SubscriptionID: subID},
		}),
		mk("cs_addaddon_"+runID, types.CheckoutActionAddAddon, types.CheckoutConfiguration{
			AddAddonParams: &types.AddAddonParams{SubscriptionID: subID},
		}),
		mk("cs_other_"+runID, types.CheckoutActionAddAddon, types.CheckoutConfiguration{
			AddAddonParams: &types.AddAddonParams{SubscriptionID: "subs_unrelated_" + runID},
		}),
	}
	for _, s := range sessions {
		require.NoError(t, repo.Create(ctx, s))
	}
	t.Cleanup(func() {
		for _, s := range sessions {
			_ = repo.Delete(ctx, s.ID)
		}
	})

	filter := &types.CheckoutSessionFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		CustomerIDs:   []string{customerID},
		Configuration: &types.CheckoutConfigurationFilter{SubscriptionID: subID},
	}
	got, err := repo.List(ctx, filter)
	require.NoError(t, err)

	ids := lo.Map(got, func(s *domainCheckout.CheckoutSession, _ int) string { return s.ID })
	require.ElementsMatch(t, []string{"cs_create_" + runID, "cs_modify_" + runID, "cs_addaddon_" + runID}, ids)

	filter.Actions = []types.CheckoutAction{types.CheckoutActionCreateSubscription}
	filter.CheckoutStatuses = types.ActiveCheckoutStatuses()
	got, err = repo.List(ctx, filter)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "cs_create_"+runID, got[0].ID)

	otherEnv := types.SetEnvironmentID(ctx, types.GenerateUUID())
	got, err = repo.List(otherEnv, filter)
	require.NoError(t, err)
	require.Empty(t, got)
}

// A second connection must be unable to claim a session while its payment observation is being saved.
func TestCheckoutSessionObservationLock(t *testing.T) {
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	repo := NewCheckoutSessionRepository(client, log)

	ctx := types.SetEnvironmentID(types.SetTenantID(t.Context(), types.DefaultTenantID), types.GenerateUUID())
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      types.GenerateUUID(),
		Action:          types.CheckoutActionCreateSubscription,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		ExpiresAt:       time.Now().UTC().Add(time.Hour),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, repo.Create(ctx, session))
	t.Cleanup(func() { require.NoError(t, repo.Delete(context.WithoutCancel(ctx), session.ID)) })

	for _, other := range []context.Context{types.SetEnvironmentID(ctx, types.GenerateUUID()), types.SetTenantID(ctx, types.GenerateUUID())} {
		_, err := repo.GetForUpdate(other, session.ID)
		require.True(t, ierr.IsNotFound(err), "cross-scope lock returned %v", err)
	}

	var competingErr error
	err = client.WithTx(ctx, func(txCtx context.Context) error {
		if _, err := repo.GetForUpdate(txCtx, session.ID); err != nil {
			return err
		}
		_, competingErr = client.Writer(ctx).ExecContext(ctx,
			"SELECT id FROM checkout_sessions WHERE id = $1 AND tenant_id = $2 AND environment_id = $3 FOR UPDATE NOWAIT",
			session.ID, session.TenantID, session.EnvironmentID)
		return nil
	})
	require.NoError(t, err)
	var lockErr *pq.Error
	require.ErrorAs(t, competingErr, &lockErr)
	require.Equal(t, "lock_not_available", lockErr.Code.Name())

	// A closed session is work only while it carries an outstanding capture.
	claimed, err := repo.MarkTerminal(ctx, session.ID, types.CheckoutStatusExpired, nil, false)
	require.NoError(t, err)
	require.True(t, claimed)
	for _, other := range []context.Context{types.SetEnvironmentID(ctx, types.GenerateUUID()), types.SetTenantID(ctx, types.GenerateUUID())} {
		err := repo.UpdateProviderResult(other, session.ID, &types.CheckoutProviderResult{CapturePending: true})
		require.True(t, ierr.IsNotFound(err))
	}

	for _, capture := range []string{"pay_late", ""} {
		err = client.WithTx(ctx, func(txCtx context.Context) error {
			if _, err := repo.GetForUpdate(txCtx, session.ID); err != nil {
				return err
			}
			return repo.UpdateProviderResult(txCtx, session.ID, &types.CheckoutProviderResult{CapturePending: capture != "", ProviderPaymentIntentID: capture})
		})
		require.NoError(t, err)

		work, err := repo.ListExpiredCheckoutSessions(ctx, time.Now().UTC(), 1000, 0)
		require.NoError(t, err)
		found, ok := lo.Find(work, func(row *domainCheckout.CheckoutSession) bool { return row.ID == session.ID })
		require.Equal(t, capture != "", ok)
		if ok {
			require.Equal(t, capture, found.ProviderResult.ProviderPaymentIntentID)
			require.Equal(t, types.CheckoutStatusExpired, found.CheckoutStatus)
		}
	}
}
