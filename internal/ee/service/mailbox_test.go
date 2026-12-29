package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func envCtx(tenantID, env string) context.Context {
	return types.SetEnvironmentID(types.SetTenantID(context.Background(), tenantID), env)
}

func senderTestMailboxes(repo connection.Repository, webhookSecret string) interfaces.MailboxService {
	cfg := &config.Configuration{}
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.WebhookSecret = "key", webhookSecret

	return NewMailboxService(nil, repo, nil, nil, cfg, logger.NewNoopLogger())
}

func TestDefaultNylasSender_NeverUsesAnotherEntitysMailbox(t *testing.T) {
	ctx := envCtx("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	mailbox := func(id, owner string) {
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
	mailbox("conn_entity_b", "be_b")

	s := senderTestMailboxes(repo, "whsec")

	got, err := s.DefaultSender(types.SetBillingEntityID(ctx, "be_a"))
	require.NoError(t, err)
	require.Nil(t, got, "entity A's invoice must not go from entity B's mailbox")

	mailbox("conn_shared", "")

	got, err = s.DefaultSender(types.SetBillingEntityID(ctx, "be_a"))
	require.NoError(t, err)
	require.Equal(t, "conn_shared", got.ID, "an environment-wide mailbox serves every entity")

	got, err = s.DefaultSender(types.SetBillingEntityID(ctx, "be_b"))
	require.NoError(t, err)
	require.Equal(t, "conn_entity_b", got.ID, "an entity's own mailbox wins")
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

	s := senderTestMailboxes(repo, "whsec")

	got, err := s.DefaultSender(ctx)
	require.NoError(t, err)
	require.Equal(t, "conn_first", got.ID, "the earliest connected mailbox that can send, whatever the list order")
}

func TestDefaultNylasSender_NeedsAWebhookSecretToReceiveReplies(t *testing.T) {
	ctx := envCtx("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	require.NoError(t, repo.Create(ctx, &connection.Connection{
		ID: "conn_shared", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc"}},
		Metadata:            map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}))
	s := senderTestMailboxes(repo, "")

	got, err := s.DefaultSender(ctx)
	require.NoError(t, err)
	require.Nil(t, got, "without a webhook secret, reminders stay on the shared sender")
}

// failsFirstGrantLock fails the first grant lock it is asked for, as a transaction that loses its connection would.
type failsFirstGrantLock struct {
	connection.Repository
	failed bool
}

func (r *failsFirstGrantLock) GetForUpdate(ctx context.Context, id string) (*connection.Connection, error) {
	if !r.failed {
		r.failed = true
		return nil, ierr.NewError("connection lost").Mark(ierr.ErrDatabase)
	}

	return r.Repository.GetForUpdate(ctx, id)
}

// One mailbox failing to be marked does not keep the expired grant's other mailboxes connected; the failure is still
// returned so Nylas redelivers the notification.
func TestMarkGrantDisconnected_TriesEveryMailboxOfTheGrant(t *testing.T) {
	log := logger.NewNoopLogger()
	enc, err := security.NewEncryptionService(&config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "grant-test-key"}}, log)
	require.NoError(t, err)

	conns := testutil.NewInMemoryConnectionStore()

	for _, env := range []string{"env_a", "env_b"} {
		ctx := envCtx("tenant_a", env)
		require.NoError(t, conns.Create(ctx, &connection.Connection{
			ID: "conn_" + env, ProviderType: types.SecretProviderNylas, EnvironmentID: env,
			Metadata:  map[string]interface{}{"grant_hash": enc.Hash("grant-expired"), types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}

	svc := NewMailboxService(nil, &failsFirstGrantLock{Repository: conns}, testutil.NewMockPostgresClient(log), enc, &config.Configuration{}, log)

	require.Error(t, svc.MarkGrantDisconnected(context.Background(), "grant-expired"))

	statuses := []string{}

	for _, env := range []string{"env_a", "env_b"} {
		c, err := conns.Get(envCtx("tenant_a", env), "conn_"+env)
		require.NoError(t, err)

		statuses = append(statuses, utils.MapString(c.Metadata, types.MailboxMetaSenderStatus))
	}

	require.ElementsMatch(t, []string{"connected", "reauth_required"}, statuses, "the mailbox after the failed one is still marked")
}

// An expired grant marks its mailbox for reauthorization, except one being removed, which stays marked for removal.
func TestMarkGrantDisconnected_LeavesAMailboxBeingRemoved(t *testing.T) {
	log := logger.NewNoopLogger()
	enc, err := security.NewEncryptionService(&config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "grant-test-key"}}, log)
	require.NoError(t, err)

	conns := testutil.NewInMemoryConnectionStore()

	ctx := envCtx("tenant_a", "env_a")
	for id, status := range map[string]string{"conn_live": "connected", "conn_removing": string(types.MailboxStatusDisconnected)} {
		require.NoError(t, conns.Create(ctx, &connection.Connection{
			ID: id, ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
			Metadata:  map[string]interface{}{"grant_hash": enc.Hash("grant-expired"), types.MailboxMetaSenderStatus: status},
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}

	svc := NewMailboxService(nil, conns, testutil.NewMockPostgresClient(log), enc, &config.Configuration{}, log)

	require.NoError(t, svc.MarkGrantDisconnected(context.Background(), "grant-expired"))

	for id, want := range map[string]string{"conn_live": "reauth_required", "conn_removing": string(types.MailboxStatusDisconnected)} {
		c, err := conns.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, utils.MapString(c.Metadata, types.MailboxMetaSenderStatus), id)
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

	// Expired on the primary too: still reported lost.
	require.NoError(t, repo.Update(ctx, &expired))
	_, _, err = s.mailboxes.Grant(ctx, conn.ID)
	require.True(t, ierr.IsInvalidOperation(err), "got %v", err)
}

// Settling an invoice closes its dunning threads; one still owing keeps them open, even with a payment reported as
// succeeded, and another invoice's thread is never touched. Billing hands every paid invoice over
// (TestPaymentHandsTheUpdatedInvoiceToCollections).
