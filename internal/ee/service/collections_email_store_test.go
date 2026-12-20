package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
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
	e := &emaillog.EmailLog{Metadata: map[string]string{emailMetaNylasConnectionID: "conn_gone"}}

	err := s.mailboxUsable(ctx, e)
	require.True(t, ierr.IsInvalidOperation(err), "a queued mailbox email moves to the shared sender: %v", err)

	p.Config.Email.Nylas.WebhookSecret = "secret"
	require.True(t, ierr.IsNotFound(s.mailboxUsable(ctx, e)), "with the secret, the mailbox itself is checked next")
}
