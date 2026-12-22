package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestDefaultNylasSender_NeverUsesAnotherEntitysMailbox(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	mailbox := func(id, owner string) {
		c := &connection.Connection{
			ID: id, ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
			EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc"}},
			Metadata:            map[string]interface{}{"is_default": true, "sender_status": "connected"},
			BaseModel:           types.GetDefaultBaseModel(ctx),
		}
		if owner != "" {
			c.BillingEntityID = lo.ToPtr(owner)
		}
		require.NoError(t, repo.Create(ctx, c))
	}
	mailbox("conn_entity_b", "be_b")
	p := ServiceParams{ConnectionRepo: repo, Config: &config.Configuration{}}
	p.Config.Email.Nylas.APIKey = "key"
	p.Config.Email.Nylas.WebhookSecret = "whsec"

	got, err := defaultNylasSender(types.SetBillingEntityID(ctx, "be_a"), p)
	require.NoError(t, err)
	require.Nil(t, got, "entity A's invoice must not go from entity B's mailbox")

	mailbox("conn_shared", "")
	got, err = defaultNylasSender(types.SetBillingEntityID(ctx, "be_a"), p)
	require.NoError(t, err)
	require.Equal(t, "conn_shared", got.ID, "an environment-wide mailbox serves every entity")

	got, err = defaultNylasSender(types.SetBillingEntityID(ctx, "be_b"), p)
	require.NoError(t, err)
	require.Equal(t, "conn_entity_b", got.ID, "an entity's own default wins")
}

func TestDefaultNylasSender_NeedsAWebhookSecretToReceiveReplies(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	require.NoError(t, repo.Create(ctx, &connection.Connection{
		ID: "conn_shared", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc"}},
		Metadata:            map[string]interface{}{"is_default": true, "sender_status": "connected"},
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}))
	p := ServiceParams{ConnectionRepo: repo, Config: &config.Configuration{}}
	p.Config.Email.Nylas.APIKey = "key"

	got, err := defaultNylasSender(ctx, p)
	require.NoError(t, err)
	require.Nil(t, got, "without a webhook secret, reminders stay on the shared sender")
}

func TestMailboxUsable_NeedsAWebhookSecretToReceiveReplies(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	p := ServiceParams{ConnectionRepo: testutil.NewInMemoryConnectionStore(), Config: &config.Configuration{}}
	p.Config.Email.Nylas.APIKey = "key"
	s := &emailNotificationService{ServiceParams: p}
	e := &emaillog.EmailLog{ConnectionID: lo.ToPtr("conn_gone")}

	err := s.mailboxUsable(ctx, e)
	require.True(t, ierr.IsInvalidOperation(err), "a queued mailbox email moves to the shared sender: %v", err)

	p.Config.Email.Nylas.WebhookSecret = "secret"
	require.True(t, ierr.IsNotFound(s.mailboxUsable(ctx, e)), "with the secret, the mailbox itself is checked next")
}

// A replayed send or webhook finds the thread recorded first and adds no second mapping; a thread first recorded once
// the invoice is paid starts closed.
func TestRecordInvoiceThread_MapsTheProviderThreadOnce(t *testing.T) {
	tests := []struct {
		name       string
		payment    types.PaymentStatus
		wantStatus types.EmailThreadStatus
	}{
		{name: "owed invoice opens the thread", payment: types.PaymentStatusPending, wantStatus: types.EmailThreadStatusOpen},
		{name: "paid invoice records the thread closed", payment: types.PaymentStatusSucceeded, wantStatus: types.EmailThreadStatusClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := reminderCtxFor("tenant_a", "env_a")
			invoices := testutil.NewInMemoryInvoiceStore()
			require.NoError(t, invoices.Create(ctx, &invoice.Invoice{
				ID: "inv_1", InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: tt.payment,
				EnvironmentID: "env_a", BaseModel: types.GetDefaultBaseModel(ctx),
			}))
			threads := testutil.NewInMemoryEmailThreadStore(testutil.NewInMemoryEmailLogStore())
			mappings := testutil.NewInMemoryEntityIntegrationMappingStore()
			p := ServiceParams{InvoiceRepo: invoices, EmailThreadRepo: threads, EntityIntegrationMappingRepo: mappings}

			record := func() string {
				id, err := recordInvoiceThread(ctx, p, &emailthread.EmailThread{
					ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), EntityType: types.SystemEntityTypeInvoice,
					EntityID: "inv_1", ConnectionID: lo.ToPtr("conn_1"), Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-1",
				})
				require.NoError(t, err)
				return id
			}
			threadID := record()
			require.Equal(t, threadID, record(), "a replay reuses the thread")

			got, err := mappings.List(ctx, types.NewNoLimitEntityIntegrationMappingFilter())
			require.NoError(t, err)
			require.Len(t, got, 1, "a replay adds no second mapping")
			require.Equal(t, types.IntegrationEntityTypeEmailThread, got[0].EntityType)
			require.Equal(t, threadID, got[0].EntityID)
			require.Equal(t, string(types.EmailProviderNylas), got[0].ProviderType)
			require.Equal(t, "pthread-1", got[0].ProviderEntityID)
			require.Equal(t, "conn_1", lo.FromPtr(got[0].ConnectionID))

			listed, err := threads.ListByInvoice(ctx, "inv_1")
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, tt.wantStatus, listed[0].Thread.ThreadStatus)
		})
	}
}
