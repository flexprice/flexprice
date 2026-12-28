package testutil

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func newTestEmailLog(ctx context.Context, key types.EmailTemplateKey) *emaillog.EmailLog {
	return &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), TemplateKey: key, Trigger: types.EmailTriggerManual,
		DeliveryStatus: types.EmailDeliveryStatusQueued, BaseModel: types.GetDefaultBaseModel(ctx),
	}
}

func emailLogIDs(logs []*emaillog.EmailLog) []string {
	return lo.Map(logs, func(e *emaillog.EmailLog, _ int) string { return e.ID })
}

// A console reply is sent by its own request, and an email waiting out a retry is held back until its wait ends or
// it is a day old, as in the repository.
func TestInMemoryEmailLogListQueued(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_log"), "env_log")
	logs := NewInMemoryEmailLogStore()
	reply := newTestEmailLog(ctx, types.EmailTemplateDunningReply)
	ready := newTestEmailLog(ctx, types.EmailTemplateInvoicePaymentReminder)
	waiting := newTestEmailLog(ctx, types.EmailTemplateInvoicePaymentReminder)
	waiting.NextAttemptAt = lo.ToPtr(clock.Now().Add(time.Hour))
	stale := newTestEmailLog(ctx, types.EmailTemplateInvoicePaymentReminder)
	stale.NextAttemptAt, stale.CreatedAt = lo.ToPtr(clock.Now().Add(time.Hour)), clock.Now().Add(-25*time.Hour)
	for _, e := range []*emaillog.EmailLog{reply, ready, waiting, stale} {
		require.NoError(t, logs.Create(ctx, e))
	}

	queued, err := logs.ListQueued(ctx, 10)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{ready.ID, stale.ID}, emailLogIDs(queued))
}

// Create fills the environment from ctx before checking the idempotency key, and Update sees only the tenant and
// environment in ctx, as the repository does.
func TestInMemoryEmailLogWritesKeepTheirScope(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_log"), "env_log")
	logs := NewInMemoryEmailLogStore()
	e := newTestEmailLog(ctx, types.EmailTemplateInvoiceFinalized)
	e.Provider, e.Direction, e.IdempotencyKey = types.EmailProviderResend, types.EmailDirectionInbound, lo.ToPtr("key-1")
	require.NoError(t, logs.Create(ctx, e))
	require.Equal(t, "env_log", e.EnvironmentID)

	dup := newTestEmailLog(ctx, types.EmailTemplateInvoiceFinalized)
	dup.IdempotencyKey = lo.ToPtr("key-1")
	require.True(t, ierr.IsAlreadyExists(logs.Create(ctx, dup)), "the key is taken whatever the direction")

	moved := *e
	moved.Provider, moved.DeliveryStatus = types.EmailProviderNylas, types.EmailDeliveryStatusSent
	require.True(t, ierr.IsNotFound(logs.Update(types.SetEnvironmentID(ctx, "env_other"), &moved)))
	require.True(t, ierr.IsNotFound(logs.Update(context.Background(), &moved)), "an unscoped ctx sees nothing")
	stored, err := logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, e.DeliveryStatus, stored.DeliveryStatus)

	moved.ProviderMessageID = nil
	require.NoError(t, logs.Update(ctx, &moved))
	stored, err = logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusSent, stored.DeliveryStatus)
	require.Equal(t, types.EmailProviderResend, stored.Provider, "the provider is fixed once queued")
	require.Equal(t, types.EmailDirectionInbound, stored.Direction)
}

// The conversation filters select a thread's messages in both directions and any status, and the cross-tenant flag
// drops the scope.
func TestInMemoryEmailLogConversationFilters(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_log"), "env_log")
	logs := NewInMemoryEmailLogStore()
	sent := clock.Now()
	in := newTestEmailLog(ctx, types.EmailTemplateCustomerReply)
	in.Direction, in.EmailThreadID, in.SentAt, in.ProviderMessageID = types.EmailDirectionInbound, lo.ToPtr("thr_1"), &sent, lo.ToPtr("m1")
	archived := newTestEmailLog(ctx, types.EmailTemplateMailboxMessage)
	archived.EmailThreadID, archived.SentAt, archived.Status = lo.ToPtr("thr_1"), &sent, types.StatusArchived
	pending := newTestEmailLog(ctx, types.EmailTemplateInvoiceFinalized)
	pending.PendingProviderThreadID, pending.Metadata = lo.ToPtr("pt_1"), types.Metadata{"flag": "true"}
	for _, e := range []*emaillog.EmailLog{in, archived, pending} {
		require.NoError(t, logs.Create(ctx, e))
	}

	got, err := logs.List(ctx, &types.EmailLogFilter{QueryFilter: types.NewNoLimitQueryFilter(), EmailThreadIDs: []string{"thr_1"}, AllDirections: true, SentOnly: true})
	require.NoError(t, err)
	require.Equal(t, []string{in.ID}, emailLogIDs(got))
	got, err = logs.List(ctx, &types.EmailLogFilter{QueryFilter: types.NewNoLimitQueryFilter(), EmailThreadIDs: []string{"thr_1"}, AllDirections: true, AnyStatus: true})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{in.ID, archived.ID}, emailLogIDs(got))

	other := types.SetTenantID(ctx, "tenant_other")
	got, err = logs.List(other, &types.EmailLogFilter{QueryFilter: types.NewNoLimitQueryFilter(), HasPendingProviderThread: true})
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = logs.List(other, &types.EmailLogFilter{QueryFilter: types.NewNoLimitQueryFilter(), HasPendingProviderThread: true, AcrossTenants: true, MetadataTrue: []string{"flag"}})
	require.NoError(t, err)
	require.Equal(t, []string{pending.ID}, emailLogIDs(got))
	n, err := logs.Count(ctx, &types.EmailLogFilter{QueryFilter: types.NewNoLimitQueryFilter(), MetadataNotTrue: []string{"flag"}})
	require.NoError(t, err)
	require.Equal(t, 0, n, "the only published outbound email sets the flag")
}

// Emails stored at the same instant are ordered by id, as the repository orders them, not by when they were stored.
func TestInMemoryEmailLogListBreaksTimeTiesByID(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_log"), "env_log")
	logs := NewInMemoryEmailLogStore()
	at := clock.Now()
	z, a := newTestEmailLog(ctx, types.EmailTemplateInvoicePaymentReminder), newTestEmailLog(ctx, types.EmailTemplateInvoicePaymentReminder)
	z.ID, a.ID = "log_z", "log_a"
	z.CreatedAt, a.CreatedAt = at, at
	require.NoError(t, logs.Create(ctx, z)) // stored first
	require.NoError(t, logs.Create(ctx, a))

	filter := types.NewEmailLogFilter()
	filter.QueryFilter.Limit = lo.ToPtr(1)
	got, err := logs.List(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, "log_z", got[0].ID, "descending: the larger id first")
}
