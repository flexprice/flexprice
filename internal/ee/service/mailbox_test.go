package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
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

func senderTestMailboxes(t *testing.T, repo connection.Repository, webhookSecret string) (MailboxService, *config.Configuration) {
	t.Helper()

	cfg := &config.Configuration{}
	cfg.Email.Provider = string(types.EmailProviderResend)
	cfg.Email.Nylas.APIKey, cfg.Email.Nylas.WebhookSecret = "key", webhookSecret
	client := testNylasClient(t, "https://api.us.nylas.com")

	return NewMailboxService(ServiceParams{
		Logger:         logger.NewNoopLogger(),
		Config:         cfg,
		ConnectionRepo: repo,
		NylasClient:    client,
	}), cfg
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

	got, err := s.defaultSender(ctx)
	require.NoError(t, err)
	require.Equal(t, "conn_shared", got.ID, "without billing entities, the environment's mailbox serves every invoice")

	connectedTestMailbox(ctx, t, repo, "conn_entity_b", "be_b")

	got, err = s.defaultSender(types.SetBillingEntityID(ctx, "be_a"))
	require.True(t, ierr.IsInvalidOperation(err), "entity A's invoice goes from neither entity B's mailbox nor an unowned one: %v", err)
	require.Nil(t, got)

	got, err = s.defaultSender(ctx)
	require.True(t, ierr.IsInvalidOperation(err), "with no entity in scope and an owned mailbox, none is picked: %v", err)
	require.Nil(t, got)

	got, err = s.defaultSender(types.SetBillingEntityID(ctx, "be_b"))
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

	got, err := s.defaultSender(ctx)
	require.NoError(t, err)
	require.Equal(t, "conn_first", got.ID, "the earliest connected mailbox that can send, whatever the list order")
}

// A reminder never falls back to the shared sender: without a mailbox that can send and have its replies received it
// is refused, regardless of email.provider.
func TestDefaultNylasSender_RefusesRemindersWithoutAMailboxThatCanSend(t *testing.T) {
	ctx := envCtx("tenant_a", "env_a")
	repo := testutil.NewInMemoryConnectionStore()
	connectedTestMailbox(ctx, t, repo, "conn_shared", "")

	for _, provider := range []string{"", string(types.EmailProviderLocal), string(types.EmailProviderResend)} {
		s, cfg := senderTestMailboxes(t, repo, "whsec")
		cfg.Email.Provider = provider
		got, err := s.defaultSender(ctx)
		require.NoError(t, err, "provider=%q", provider)
		require.Equal(t, "conn_shared", got.ID, "provider=%q: connected mailbox is picked independently of email.provider", provider)
	}

	_, cfg := senderTestMailboxes(t, repo, "whsec")

	reauthOnly := testutil.NewInMemoryConnectionStore()
	require.NoError(t, reauthOnly.Create(ctx, &connection.Connection{
		ID: "conn_expired", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "enc"}},
		Metadata:            map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)}, BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	refused := map[string]func() MailboxService{
		"no mailbox connected": func() MailboxService {
			s, _ := senderTestMailboxes(t, testutil.NewInMemoryConnectionStore(), "whsec")
			return s
		},
		"no mailbox connected under local provider": func() MailboxService {
			s, cfg := senderTestMailboxes(t, testutil.NewInMemoryConnectionStore(), "whsec")
			cfg.Email.Provider = string(types.EmailProviderLocal)
			return s
		},
		"only a mailbox that needs signing in again": func() MailboxService {
			s, _ := senderTestMailboxes(t, reauthOnly, "whsec")
			return s
		},
		"no webhook secret": func() MailboxService {
			s, _ := senderTestMailboxes(t, repo, "")
			return s
		},
		"no nylas client": func() MailboxService {
			return NewMailboxService(ServiceParams{
				Logger:         logger.NewNoopLogger(),
				Config:         cfg,
				ConnectionRepo: repo,
			})
		},
	}
	for name, mailboxes := range refused {
		t.Run(name, func(t *testing.T) {
			got, err := mailboxes().defaultSender(ctx)
			require.True(t, ierr.IsInvalidOperation(err), "refused, not sent from the shared sender: %v", err)
			require.Equal(t, "Connect a mailbox to send reminders. A connected mailbox that asks you to sign in again cannot send until you do.", ierr.DisplayMessage(err))
			require.Nil(t, got)
		})
	}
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

	svc := NewMailboxService(ServiceParams{
		Logger:            log,
		Config:            &config.Configuration{},
		ConnectionRepo:    &failsFirstGrantLock{Repository: conns},
		DB:                testutil.NewMockPostgresClient(log),
		EncryptionService: enc,
	})

	require.Error(t, svc.markGrantDisconnected(context.Background(), "grant-expired", time.Now()))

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

	svc := NewMailboxService(ServiceParams{
		Logger:            log,
		Config:            &config.Configuration{},
		ConnectionRepo:    conns,
		DB:                testutil.NewMockPostgresClient(log),
		EncryptionService: enc,
	})

	require.NoError(t, svc.markGrantDisconnected(context.Background(), "grant-expired", time.Now()))

	for id, want := range map[string]string{"conn_live": "reauth_required", "conn_removing": string(types.MailboxStatusDisconnected)} {
		c, err := conns.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, utils.MapString(c.Metadata, types.MailboxMetaSenderStatus), id)
	}
}

// An expiry Nylas raised before the mailbox was authorized again, delivered late or redelivered, leaves it connected;
// one raised after that authorization still marks it.
func TestMarkGrantDisconnected_KeepsAMailboxAuthorizedAfterTheExpiry(t *testing.T) {
	log := logger.NewNoopLogger()
	enc, err := security.NewEncryptionService(&config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "grant-test-key"}}, log)
	require.NoError(t, err)

	authorizedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		expiredAt time.Time
		want      types.MailboxStatus
	}{
		"expired before the reauthorization": {authorizedAt.Add(-time.Hour), types.MailboxStatusConnected},
		"expired after the reauthorization":  {authorizedAt.Add(time.Hour), types.MailboxStatusReauthRequired},
	} {
		t.Run(name, func(t *testing.T) {
			conns := testutil.NewInMemoryConnectionStore()
			ctx := envCtx("tenant_a", "env_a")
			require.NoError(t, conns.Create(ctx, &connection.Connection{
				ID: "conn_a", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
				Metadata: map[string]interface{}{
					"grant_hash": enc.Hash("grant-expired"), types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
					types.MailboxMetaAuthorizedAt: authorizedAt.Format(time.RFC3339),
				},
				BaseModel: types.GetDefaultBaseModel(ctx),
			}))

			svc := NewMailboxService(ServiceParams{
				Logger:            log,
				Config:            &config.Configuration{},
				ConnectionRepo:    conns,
				DB:                testutil.NewMockPostgresClient(log),
				EncryptionService: enc,
			})
			require.NoError(t, svc.markGrantDisconnected(context.Background(), "grant-expired", tc.expiredAt))

			c, err := conns.Get(ctx, "conn_a")
			require.NoError(t, err)
			require.Equal(t, tc.want, c.MailboxStatus())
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

// A stale copy showing the mailbox being removed does not stop the locked, connected row being marked.
func TestMarkGrantDisconnected_ReadsTheLockedRowPastAStaleCopy(t *testing.T) {
	log := logger.NewNoopLogger()
	enc, err := security.NewEncryptionService(&config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "grant-test-key"}}, log)
	require.NoError(t, err)

	conns := testutil.NewInMemoryConnectionStore()
	ctx := envCtx("tenant_a", "env_a")
	live := &connection.Connection{
		ID: "conn_a", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		Metadata:  map[string]interface{}{"grant_hash": enc.Hash("grant-expired"), types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, conns.Create(ctx, live))

	stale := *live
	stale.Metadata = lo.Assign(map[string]interface{}{}, live.Metadata, map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusDisconnected)})
	reads := &staleConnectionReads{InMemoryConnectionStore: conns, stale: map[string]*connection.Connection{live.ID: &stale}}

	svc := NewMailboxService(ServiceParams{
		Logger:            log,
		Config:            &config.Configuration{},
		ConnectionRepo:    reads,
		DB:                testutil.NewMockPostgresClient(log),
		EncryptionService: enc,
	})
	require.NoError(t, svc.markGrantDisconnected(context.Background(), "grant-expired", time.Now()))

	c, err := conns.Get(ctx, live.ID)
	require.NoError(t, err)
	require.Equal(t, types.MailboxStatusReauthRequired, c.MailboxStatus())
}

func TestNylasGrant_ReadsTheReconnectedMailboxPastAStaleCopy(t *testing.T) {
	s, repo := mailboxStoreTestService(t)
	ctx := testutil.SetupContext()
	conn := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-new", nil)
	expired := *conn
	expired.Metadata = lo.Assign(map[string]interface{}{}, conn.Metadata, map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)})
	s.connections = &staleConnectionReads{InMemoryConnectionStore: repo, stale: map[string]*connection.Connection{conn.ID: &expired}}

	_, grantID, err := s.grant(ctx, conn.ID)
	require.NoError(t, err, "the primary shows the mailbox connected again")
	require.Equal(t, "grant-new", grantID)

	// Expired on the primary while the stale copy still shows it connected: reported lost.
	connected := *conn
	s.connections = &staleConnectionReads{InMemoryConnectionStore: repo, stale: map[string]*connection.Connection{conn.ID: &connected}}
	require.NoError(t, repo.Update(ctx, &expired))
	_, _, err = s.grant(ctx, conn.ID)
	require.True(t, ierr.IsInvalidOperation(err), "got %v", err)
}

// Settling an invoice closes its dunning threads; one still owing keeps them open, even with a payment reported as
// succeeded, and another invoice's thread is never touched. Billing hands every paid invoice over
// (TestPaymentHandsTheUpdatedInvoiceToCollections).
