package testutil

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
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
