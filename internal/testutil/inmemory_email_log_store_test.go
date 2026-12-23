package testutil

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// A console reply is sent by its own request, so the dispatcher never lists one, as the repository does not.
func TestInMemoryEmailLogListQueuedLeavesConsoleRepliesOut(t *testing.T) {
	f := newEmailThreadStoreFixture(t)
	ids := map[types.EmailTemplateKey]string{}
	for _, key := range []types.EmailTemplateKey{types.EmailTemplateDunningReply, types.EmailTemplateInvoicePaymentReminder} {
		e := &emaillog.EmailLog{
			ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: "env_thread", TemplateKey: key,
			DeliveryStatus: types.EmailDeliveryStatusQueued, BaseModel: types.GetDefaultBaseModel(f.ctx),
		}
		require.NoError(t, f.logs.Create(f.ctx, e))
		ids[key] = e.ID
	}

	queued, err := f.logs.ListQueued(f.ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{ids[types.EmailTemplateInvoicePaymentReminder]}, lo.Map(queued, func(e *emaillog.EmailLog, _ int) string { return e.ID }))
}

// Writes by id see only the environment in ctx, and an idempotency key held by an inbound row is taken, as the
// repository's scoped updates and the key's unique index across directions make them.
func TestInMemoryEmailLogWritesKeepTheirScope(t *testing.T) {
	f := newEmailThreadStoreFixture(t)
	other := types.SetEnvironmentID(f.ctx, "env_other")
	e := &emaillog.EmailLog{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), EnvironmentID: "env_thread", Provider: types.EmailProviderResend,
		Direction: types.EmailDirectionInbound, IdempotencyKey: lo.ToPtr("key-1"), BaseModel: types.GetDefaultBaseModel(f.ctx),
	}
	require.NoError(t, f.logs.Create(f.ctx, e))

	dup := *e
	dup.ID, dup.Direction = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG), types.EmailDirectionOutbound
	require.True(t, ierr.IsAlreadyExists(f.logs.Create(f.ctx, &dup)), "the key is taken whatever the direction")

	switched := *e
	switched.Provider = types.EmailProviderNylas
	require.True(t, ierr.IsNotFound(f.logs.SwitchSender(other, &switched)))
	require.True(t, ierr.IsNotFound(f.logs.Update(other, &switched)))
	stored, err := f.logs.Get(f.ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailProviderResend, stored.Provider)
}
