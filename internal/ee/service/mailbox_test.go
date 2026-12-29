package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func envCtx(tenantID, env string) context.Context {
	return types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), env)
}

// routeMailboxReplies turns on mailbox reminders for the test, as the Nylas webhook layer does.
func routeMailboxReplies(t *testing.T) {
	t.Helper()

	routed := MailboxRepliesRouted
	MailboxRepliesRouted = true

	t.Cleanup(func() { MailboxRepliesRouted = routed })
}

func senderTestMailboxes(t *testing.T, repo connection.Repository, webhookSecret string) (MailboxService, *config.Configuration) {
	t.Helper()
	routeMailboxReplies(t)

	cfg := &config.Configuration{}
	cfg.Email.Provider = string(types.EmailProviderResend)
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.WebhookSecret = "key", webhookSecret
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: "https://api.us.nylas.com"})
	require.NoError(t, err)

	return NewMailboxService(client, repo, nil, nil, cfg, logger.NewNoopLogger()), cfg
}

func connectedTestMailbox(ctx context.Context, t *testing.T, repo connection.Repository, id, owner string) {
	t.Helper()

	c := &connection.Connection{
		ID: id, ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc"}},
		Metadata:            map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	if owner != "" {
		c.BillingEntityID = lo.ToPtr(owner)
	}

	require.NoError(t, repo.Create(ctx, c))
}

// The sender follows the billing entity scope: only the entity's own mailbox, and an unowned one only while no
// connection is owned.
func TestDefaultNylasSender_NeverUsesAnotherEntitysMailbox(t *testing.T) {
	ctx := envCtx("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	s, _ := senderTestMailboxes(t, repo, "whsec")

	connectedTestMailbox(ctx, t, repo, "conn_shared", "")

	got, err := s.DefaultSender(ctx)
	require.NoError(t, err)
	require.Equal(t, "conn_shared", got.ID, "without billing entities, the environment's mailbox serves every invoice")

	connectedTestMailbox(ctx, t, repo, "conn_entity_b", "be_b")

	got, err = s.DefaultSender(types.SetBillingEntityID(ctx, "be_a"))
	require.NoError(t, err)
	require.Nil(t, got, "entity A's invoice goes from neither entity B's mailbox nor an unowned one")

	got, err = s.DefaultSender(ctx)
	require.NoError(t, err)
	require.Nil(t, got, "with no entity in scope and an owned mailbox, none is picked")

	got, err = s.DefaultSender(types.SetBillingEntityID(ctx, "be_b"))
	require.NoError(t, err)
	require.Equal(t, "conn_entity_b", got.ID, "an entity's own mailbox")
}

// Until playbooks choose the sender, reminders go from the first mailbox connected that can still send.
func TestDefaultNylasSender_UsesTheFirstConnectedMailbox(t *testing.T) {
	ctx := envCtx("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	start := time.Now().Add(-time.Hour)
	mailbox := func(id, status string, connectedAt time.Time) {
		base := types.GetDefaultBaseModel(ctx)
		base.CreatedAt = connectedAt
		require.NoError(t, repo.Create(ctx, &connection.Connection{
			ID: id, ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
			EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc"}},
			Metadata:            map[string]interface{}{types.MailboxMetaSenderStatus: status}, BaseModel: base,
		}))
	}
	mailbox("conn_second", "connected", start.Add(2*time.Minute))
	mailbox("conn_first", "connected", start.Add(time.Minute))
	mailbox("conn_expired", "reauth_required", start)
	mailbox("conn_removing", string(types.MailboxStatusDisconnected), start)

	s, _ := senderTestMailboxes(t, repo, "whsec")

	got, err := s.DefaultSender(ctx)
	require.NoError(t, err)
	require.Equal(t, "conn_first", got.ID, "the earliest connected mailbox that can send, whatever the list order")
}

// Reminders stay on the shared sender whenever a mailbox could not send them or its replies would go unread.
func TestDefaultNylasSender_StaysOnTheSharedSenderUnlessRepliesAreReceived(t *testing.T) {
	ctx := envCtx("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	connectedTestMailbox(ctx, t, repo, "conn_shared", "")

	s, cfg := senderTestMailboxes(t, repo, "whsec")
	got, err := s.DefaultSender(ctx)
	require.NoError(t, err)
	require.Equal(t, "conn_shared", got.ID, "every condition met")

	cases := map[string]func() MailboxService{
		"no webhook secret": func() MailboxService {
			s, _ := senderTestMailboxes(t, repo, "")
			return s
		},
		"replies not routed yet": func() MailboxService {
			MailboxRepliesRouted = false
			return s
		},
		"no nylas client": func() MailboxService {
			return NewMailboxService(nil, repo, nil, nil, cfg, logger.NewNoopLogger())
		},
		"local email provider": func() MailboxService {
			s, cfg := senderTestMailboxes(t, repo, "whsec")
			cfg.Email.Provider = string(types.EmailProviderLocal)

			return s
		},
	}
	for name, mailboxes := range cases {
		t.Run(name, func(t *testing.T) {
			routeMailboxReplies(t)

			got, err := mailboxes().DefaultSender(ctx)
			require.NoError(t, err)
			require.Nil(t, got, "the reminder stays on the shared sender")
		})
	}
}

// staleConnectionReads answers Get with an older copy of each connection, as a lagging replica or cache entry does.
type staleConnectionReads struct {
	*testutil.InMemoryConnectionStore
	stale map[string]*connection.Connection
}

func (r *staleConnectionReads) Get(ctx context.Context, id string) (*connection.Connection, error) {
	if c, ok := r.stale[id]; ok {
		return c, nil
	}

	return r.InMemoryConnectionStore.Get(ctx, id)
}

func TestNylasGrant_ReadsTheReconnectedMailboxPastAStaleCopy(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	ctx := testutil.SetupContext()
	conn := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-new", nil)
	expired := *conn
	expired.Metadata = lo.Assign(map[string]interface{}{}, conn.Metadata, map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)})
	s.mailboxes.connections = &staleConnectionReads{InMemoryConnectionStore: repo, stale: map[string]*connection.Connection{conn.ID: &expired}}

	_, grantID, err := s.mailboxes.Grant(ctx, conn.ID)
	require.NoError(t, err, "the primary shows the mailbox connected again")
	require.Equal(t, "grant-new", grantID)

	// Expired on the primary while the stale copy still shows it connected: reported lost.
	connected := *conn
	s.mailboxes.connections = &staleConnectionReads{InMemoryConnectionStore: repo, stale: map[string]*connection.Connection{conn.ID: &connected}}
	require.NoError(t, repo.Update(ctx, &expired))
	_, _, err = s.mailboxes.Grant(ctx, conn.ID)
	require.True(t, ierr.IsInvalidOperation(err), "got %v", err)
}

// Settling an invoice closes its dunning threads; one still owing keeps them open, even with a payment reported as
// succeeded, and another invoice's thread is never touched. Billing hands every paid invoice over
// (TestPaymentHandsTheUpdatedInvoiceToCollections).
