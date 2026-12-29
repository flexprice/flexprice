package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// storesConnections creates connections straight in the repository, encrypting the grant as ConnectionService does.
type storesConnections struct {
	ConnectionService
	repo       connection.Repository
	encryption security.EncryptionService
}

func (c storesConnections) CreateConnection(ctx context.Context, req dto.CreateConnectionRequest) (*dto.ConnectionResponse, error) {
	secret := req.EncryptedSecretData
	if secret.Nylas != nil {
		encrypted, err := c.encryption.Encrypt(secret.Nylas.GrantID)
		if err != nil {
			return nil, err
		}

		secret.Nylas = &types.NylasConnectionMetadata{GrantID: encrypted}
	}

	conn := &connection.Connection{
		ID: types.GenerateUUIDWithPrefix("conn"), Name: req.Name, ProviderType: req.ProviderType,
		EnvironmentID: types.GetEnvironmentID(ctx), EncryptedSecretData: secret, Metadata: req.Metadata,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}

	return nil, c.repo.Create(ctx, conn)
}

func oauthTestService() *emailSenderService {
	cfg := &config.Configuration{}
	cfg.Email.Nylas.ClientSecret = "client-secret"
	cfg.Email.Nylas.RedirectURL = "https://console.test/integrations"
	cfg.CustomerPortal.URL = "https://portal.test/customer-portal"

	return &emailSenderService{mailboxes: &mailboxService{config: cfg}, config: cfg, logger: logger.NewNoopLogger(), now: clock.Now}
}

func oauthState(t *testing.T, s *emailSenderService, userID string) string {
	token, err := s.signEmailOAuthState(emailOAuthState{
		TenantID: "tenant_a", EnvironmentID: "env_a", UserID: userID,
		Provider: types.MailboxProviderGoogle, IssuedAt: clock.Now().Unix(),
	})
	require.NoError(t, err)

	return token
}

func emailSenderStoreTestService(t *testing.T) (*emailSenderService, *testutil.InMemoryConnectionStore) {
	t.Helper()

	log := logger.NewNoopLogger()
	cfg := &config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"}}
	cfg.Email.Nylas.APIKey = "api-key"
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	repo := testutil.NewInMemoryConnectionStore()
	mailboxes := NewMailboxService(nil, repo, testutil.NewMockPostgresClient(log), enc, cfg, log)

	return NewEmailSenderService(mailboxes, storesConnections{repo: repo, encryption: enc}, cfg, log).(*emailSenderService), repo
}

// Nylas returns the browser to the configured redirect URL as given, since Nylas matches it exactly.
func TestStartEmailSenderOAuth_ReturnsTheBrowserToTheConfiguredRedirectURL(t *testing.T) {
	s := oauthTestService()
	s.config.Email.Nylas.ClientID, s.config.Email.Nylas.WebhookSecret = "client-id", "webhook-secret"
	s.config.Email.Nylas.RedirectURL = "https://console.test/integrations?tab=email"
	s.mailboxes.client = testNylasClient(t, "")

	resp, err := s.StartEmailSenderOAuth(testutil.SetupContext(), &dto.StartEmailSenderOAuthRequest{Provider: types.MailboxProviderGoogle})
	require.NoError(t, err)
	u, err := url.Parse(resp.AuthorizationURL)
	require.NoError(t, err)
	require.Equal(t, "https://console.test/integrations?tab=email", u.Query().Get("redirect_uri"))
}

func TestCompleteEmailSenderOAuth_RefusesAnAuthorizationStartedByAnotherSession(t *testing.T) {
	s := oauthTestService()
	state := oauthState(t, s, "user_a")
	at := func(tenant, env, user string) context.Context {
		return types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), tenant), env), user)
	}

	for name, ctx := range map[string]context.Context{
		"another user":        at("tenant_a", "env_a", "user_b"),
		"another tenant":      at("tenant_b", "env_a", "user_a"),
		"another environment": at("tenant_a", "env_b", "user_a"),
	} {
		_, err := s.CompleteEmailSenderOAuth(ctx, &dto.CompleteEmailSenderOAuthRequest{Code: "code-1", State: state})
		require.True(t, ierr.IsPermissionDenied(err), name)
	}
}

func TestCompleteEmailSenderOAuth_RefusesStatesWhenNoSecretIsConfigured(t *testing.T) {
	s := oauthTestService()
	s.config.Email.Nylas.ClientSecret = ""
	forged, err := s.signEmailOAuthState(emailOAuthState{
		TenantID: "tenant_a", EnvironmentID: "env_a", UserID: "user_a",
		Provider: types.MailboxProviderGoogle, IssuedAt: clock.Now().Unix(),
	})
	require.NoError(t, err)

	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a"), "user_a")
	_, err = s.CompleteEmailSenderOAuth(ctx, &dto.CompleteEmailSenderOAuthRequest{Code: "code-1", State: forged})
	require.True(t, ierr.IsValidation(err), "a state signed with the empty key is refused")
}

func TestStartEmailSenderOAuth_RefusesAnIncompleteNylasConfiguration(t *testing.T) {
	complete := func() *emailSenderService {
		s := oauthTestService()
		s.mailboxes.client = testNylasClient(t, "")
		s.config.Email.Nylas.ClientID = "client-id"
		s.config.Email.Nylas.WebhookSecret = "webhook-secret"

		return s
	}
	req := &dto.StartEmailSenderOAuthRequest{Provider: types.MailboxProviderGoogle}

	_, err := complete().StartEmailSenderOAuth(testutil.SetupContext(), req)
	require.NoError(t, err)

	local := complete()
	local.config.Email.Nylas.RedirectURL = "http://localhost:3000/integrations"
	_, err = local.StartEmailSenderOAuth(testutil.SetupContext(), req)
	require.NoError(t, err, "a loopback redirect URL stays allowed for development")

	noClient := complete()
	noClient.mailboxes.client = nil
	_, err = noClient.StartEmailSenderOAuth(testutil.SetupContext(), req)
	require.True(t, ierr.IsInvalidOperation(err), "no Nylas API key, so no client")

	for name, unset := range map[string]func(*config.NylasEmailConfig){
		"no redirect URL": func(c *config.NylasEmailConfig) { c.RedirectURL = "" },
		// Nylas sends the code and state to the console, so that hop must not be readable in transit.
		"plain http redirect URL": func(c *config.NylasEmailConfig) { c.RedirectURL = "http://console.test/integrations" },
	} {
		s := complete()
		unset(&s.config.Email.Nylas)
		_, err := s.StartEmailSenderOAuth(testutil.SetupContext(), req)
		require.True(t, ierr.IsInvalidOperation(err), name)
	}
}

// Nylas issues a new grant ID only after the old grant was deleted, so a different grant replaces the stored one.
func TestStoreEmailSender_ReplacesTheGrantOfAConnectedMailboxOnlyWhenItDiffers(t *testing.T) {
	nylasAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"email":"AR@flex.test","name":"AR"}}`))
	}))
	defer nylasAPI.Close()

	for name, tc := range map[string]struct {
		authorized string
		wantResult types.MailboxConnectResult
	}{
		"same grant":      {authorized: "grant-old", wantResult: types.MailboxAlreadyConnected},
		"different grant": {authorized: "grant-new", wantResult: types.MailboxConnected},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo := emailSenderStoreTestService(t)
			ctx := testutil.SetupContext()
			encrypted, err := s.mailboxes.encryption.Encrypt("grant-old")
			require.NoError(t, err)

			stored := &connection.Connection{
				ID: types.GenerateUUIDWithPrefix("conn"), Name: "ar@flex.test", ProviderType: types.SecretProviderNylas,
				EnvironmentID:       types.GetEnvironmentID(ctx),
				EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encrypted}},
				Metadata: map[string]interface{}{
					"email_address": "ar@flex.test", types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected),
					"grant_hash": s.mailboxes.encryption.Hash("grant-old"),
				},
				BaseModel: types.GetDefaultBaseModel(ctx),
			}
			require.NoError(t, repo.Create(ctx, stored))

			result, err := s.storeEmailSender(ctx, testNylasClient(t, nylasAPI.URL), tc.authorized, clock.Now().UTC().Format(time.RFC3339), emailOAuthState{Provider: types.MailboxProviderGoogle})
			require.NoError(t, err)
			require.Equal(t, tc.wantResult, result)

			after, err := repo.Get(ctx, stored.ID)
			require.NoError(t, err)
			grantID, err := s.mailboxes.encryption.Decrypt(after.EncryptedSecretData.Nylas.GrantID)
			require.NoError(t, err)
			require.Equal(t, tc.authorized, grantID, "the stored grant is the one just authorized")
			require.Equal(t, s.mailboxes.encryption.Hash(tc.authorized), after.Metadata["grant_hash"])
			require.NotEmpty(t, after.Metadata[types.MailboxMetaAuthorizedAt], "every authorization is stamped, the same grant's too")
		})
	}
}

// storedMailbox stores a connected mailbox holding grantID in ctx's tenant and environment.
func storedMailbox(ctx context.Context, t *testing.T, s *emailSenderService, repo *testutil.InMemoryConnectionStore, email, grantID string, meta map[string]interface{}) *connection.Connection {
	t.Helper()

	encrypted, err := s.mailboxes.encryption.Encrypt(grantID)
	require.NoError(t, err)

	metadata := map[string]interface{}{"email_address": email, types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected), "grant_hash": s.mailboxes.encryption.Hash(grantID)}
	for k, v := range meta {
		metadata[k] = v
	}

	conn := &connection.Connection{
		ID: types.GenerateUUIDWithPrefix("conn"), Name: email, ProviderType: types.SecretProviderNylas,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encrypted}},
		Metadata:            metadata, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, repo.Create(ctx, conn))

	return conn
}

// fakeNylas answers grant revokes with revokeStatus and counts them; every other request fails.
func fakeNylas(t *testing.T, revokeStatus *int) (*httptest.Server, *int) {
	t.Helper()

	revokes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			revokes++

			w.WriteHeader(*revokeStatus)

			return
		}

		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	return srv, &revokes
}

// A revoke that fails keeps the mailbox, so removing it again retries the revoke instead of leaving the grant live.
func TestDeleteEmailSender_KeepsTheMailboxWhenTheRevokeFails(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	status := http.StatusInternalServerError
	srv, revokes := fakeNylas(t, &status)
	s.mailboxes.client = testNylasClient(t, srv.URL)
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", nil)

	require.Error(t, s.DeleteEmailSender(ctx, mailbox.ID))
	kept, err := repo.Get(ctx, mailbox.ID)
	require.NoError(t, err, "the mailbox is still there to remove again")
	require.Equal(t, string(types.MailboxStatusDisconnected), kept.Metadata[types.MailboxMetaSenderStatus], "nothing sends from it meanwhile")

	status = http.StatusOK

	require.NoError(t, s.DeleteEmailSender(ctx, mailbox.ID))
	_, err = repo.Get(ctx, mailbox.ID)
	require.True(t, ierr.IsNotFound(err), "removed once the revoke succeeds")
	require.Equal(t, 2, *revokes)
}

// A redirect URL that is not https stops only new mailboxes connecting: removing a connected mailbox still revokes its
// grant, since the client is built from the same configuration.
func TestDeleteEmailSender_RevokesTheGrantWhenTheRedirectURLIsNotHTTPS(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	status := http.StatusOK
	srv, revokes := fakeNylas(t, &status)
	s.config.Email.Nylas.APIKey = "api-key"
	s.config.Email.Nylas.BaseURL = srv.URL
	s.config.Email.Nylas.RedirectURL = "http://console.test/integrations"
	s.mailboxes.client = nylas.NewClient(s.config, logger.NewNoopLogger())
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", nil)

	require.NoError(t, s.DeleteEmailSender(ctx, mailbox.ID))
	_, err := repo.Get(ctx, mailbox.ID)
	require.True(t, ierr.IsNotFound(err))
	require.Equal(t, 1, *revokes, "the grant is revoked, not left live at Nylas")
}

// A grant another environment still holds is not revoked, and the mailbox is removed without it.
func TestDeleteEmailSender_LeavesAGrantHeldElsewhere(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	status := http.StatusOK
	srv, revokes := fakeNylas(t, &status)
	s.mailboxes.client = testNylasClient(t, srv.URL)
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", nil)
	storedMailbox(types.SetEnvironmentID(ctx, "env_other"), t, s, repo, "ar@flex.test", "grant-1", nil)

	require.NoError(t, s.DeleteEmailSender(ctx, mailbox.ID))
	_, err := repo.Get(ctx, mailbox.ID)
	require.True(t, ierr.IsNotFound(err))
	require.Zero(t, *revokes, "the other environment's mailbox keeps working")
}

// When a new grant cannot be stored, it is revoked unless a mailbox already holds it, since a rollback does not
// undo the authorization at Nylas.
func TestConnectEmailSender_RevokesAGrantItCouldNotStore(t *testing.T) {
	for name, tc := range map[string]struct {
		heldByAMailbox bool
		wantRevokes    int
	}{
		"unheld grant":            {wantRevokes: 1},
		"grant held by a mailbox": {heldByAMailbox: true, wantRevokes: 0},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo := emailSenderStoreTestService(t)
			revokes := 0
			// The code exchange succeeds and the mailbox lookup fails, so the grant is never stored.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					_, _ = w.Write([]byte(`{"grant_id":"grant-new"}`))
				case r.Method == http.MethodDelete:
					revokes++
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer srv.Close()

			s.mailboxes.client = testNylasClient(t, srv.URL)

			ctx := testutil.SetupContext()
			if tc.heldByAMailbox {
				storedMailbox(types.SetEnvironmentID(ctx, "env_other"), t, s, repo, "ar@flex.test", "grant-new", nil)
			}

			_, err := s.connectEmailSender(ctx, "code-1", emailOAuthState{Provider: types.MailboxProviderGoogle})
			require.Error(t, err)
			require.Equal(t, tc.wantRevokes, revokes)
		})
	}
}

// A grant Nylas deletes after issuing it, while the mailbox is still being stored, is newer than the authorization, so
// its deletion asks for the mailbox to be reconnected instead of being ignored.
func TestConnectEmailSender_AGrantDeletedWhileBeingStoredAsksForReconnection(t *testing.T) {
	for name, reconnect := range map[string]bool{"new mailbox": false, "same grant reconnected": true} {
		t.Run(name, func(t *testing.T) {
			s, repo := emailSenderStoreTestService(t)
			ctx := testutil.SetupContext()

			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }

			var deletedAt time.Time
			// Nylas deletes the grant while it is read, a second after the sign-in began, dating the event in whole
			// seconds as its webhooks do, and the store goes on in a later second than the deletion.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					_, _ = w.Write([]byte(`{"grant_id":"grant-1"}`))
					return
				}

				deletedAt = now.Add(time.Second)
				now = deletedAt.Add(time.Second)
				_, _ = w.Write([]byte(`{"data":{"email":"ar@flex.test","name":"AR"}}`))
			}))
			defer srv.Close()

			s.mailboxes.client = testNylasClient(t, srv.URL)

			if reconnect {
				storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", map[string]interface{}{
					types.MailboxMetaAuthorizedAt: now.Add(-time.Hour).Format(time.RFC3339),
				})
			}

			_, err := s.connectEmailSender(ctx, "code-1", emailOAuthState{Provider: types.MailboxProviderGoogle})
			require.NoError(t, err)
			require.NoError(t, s.mailboxes.MarkGrantDisconnected(context.Background(), "grant-1", deletedAt))

			conns, err := repo.List(ctx, types.NewNoLimitConnectionFilter())
			require.NoError(t, err)
			require.Len(t, conns, 1)
			require.Equal(t, types.MailboxStatusReauthRequired, conns[0].MailboxStatus())
		})
	}
}

// archiveFails is a connection store whose archive fails, as a commit lost after Nylas applied the revoke would.
type archiveFails struct {
	*testutil.InMemoryConnectionStore
	fail bool
}

func (a *archiveFails) Delete(ctx context.Context, c *connection.Connection) error {
	if a.fail {
		return ierr.NewError("archive failed").Mark(ierr.ErrDatabase)
	}

	return a.InMemoryConnectionStore.Delete(ctx, c)
}

// A revoke cannot roll back with the database, so a removal whose archive fails after the revoke leaves a mailbox
// that reads as disconnected, not one that reads as connected; removing it again finishes.
func TestDeleteEmailSender_AnArchiveFailedAfterTheRevokeLeavesNoConnectedMailbox(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	store := &archiveFails{InMemoryConnectionStore: repo, fail: true}
	s.mailboxes.connections = store
	status := http.StatusOK
	srv, revokes := fakeNylas(t, &status)
	s.mailboxes.client = testNylasClient(t, srv.URL)
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", nil)

	require.Error(t, s.DeleteEmailSender(ctx, mailbox.ID))
	require.Equal(t, 1, *revokes)

	stored, err := repo.Get(ctx, mailbox.ID)
	require.NoError(t, err)
	require.Equal(t, string(types.MailboxStatusDisconnected), stored.Metadata[types.MailboxMetaSenderStatus])

	store.fail = false

	require.NoError(t, s.DeleteEmailSender(ctx, mailbox.ID))
	_, err = repo.Get(ctx, mailbox.ID)
	require.True(t, ierr.IsNotFound(err))
	require.Equal(t, 2, *revokes, "the retry revokes again, which Nylas answers for a grant already gone")
}

// A mailbox waiting to be reconnected still holds its grant, so removing it revokes the grant.
func TestDeleteEmailSender_RevokesTheGrantOfAMailboxAwaitingReconnection(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	status := http.StatusOK
	srv, revokes := fakeNylas(t, &status)
	s.mailboxes.client = testNylasClient(t, srv.URL)
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusReauthRequired)})

	require.NoError(t, s.DeleteEmailSender(ctx, mailbox.ID))
	require.Equal(t, 1, *revokes)
}

// A sign-in finishing while a removal is under way would have its grant revoked by that removal, so it is refused and
// the mailbox stays marked for removal.
func TestStoreEmailSender_RefusesAMailboxBeingRemoved(t *testing.T) {
	nylasAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"email":"ar@flex.test","name":"AR"}}`))
	}))
	defer nylasAPI.Close()

	s, repo := emailSenderStoreTestService(t)
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusDisconnected)})

	_, err := s.storeEmailSender(ctx, testNylasClient(t, nylasAPI.URL), "grant-1", clock.Now().UTC().Format(time.RFC3339), emailOAuthState{Provider: types.MailboxProviderGoogle})
	require.True(t, ierr.IsVersionConflict(err), "refused: %v", err)
	kept, err := repo.Get(ctx, mailbox.ID)
	require.NoError(t, err)
	require.Equal(t, string(types.MailboxStatusDisconnected), kept.Metadata[types.MailboxMetaSenderStatus])
}

// reconnectsAfterMark plays a reconnect that commits between the removal's two transactions: once the mailbox is
// marked disconnected, it reads as connected again.
type reconnectsAfterMark struct {
	*testutil.InMemoryConnectionStore
}

func (r reconnectsAfterMark) Update(ctx context.Context, c *connection.Connection) error {
	if err := r.InMemoryConnectionStore.Update(ctx, c); err != nil || c.Metadata[types.MailboxMetaSenderStatus] != string(types.MailboxStatusDisconnected) {
		return err
	}

	again := *c
	again.Metadata = lo.Assign(map[string]interface{}{}, c.Metadata, map[string]interface{}{types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)})

	return r.InMemoryConnectionStore.Update(ctx, &again)
}

// A mailbox reconnected after the removal marked it is neither revoked nor archived: the removal is refused instead.
func TestDeleteEmailSender_LeavesAMailboxReconnectedMidRemoval(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	s.mailboxes.connections = reconnectsAfterMark{InMemoryConnectionStore: repo}
	status := http.StatusOK
	srv, revokes := fakeNylas(t, &status)
	s.mailboxes.client = testNylasClient(t, srv.URL)
	ctx := testutil.SetupContext()
	mailbox := storedMailbox(ctx, t, s, repo, "ar@flex.test", "grant-1", nil)

	err := s.DeleteEmailSender(ctx, mailbox.ID)
	require.True(t, ierr.IsVersionConflict(err), "refused: %v", err)
	require.Zero(t, *revokes, "the reconnected grant stays live")

	kept, err := repo.Get(ctx, mailbox.ID)
	require.NoError(t, err)
	require.Equal(t, "connected", kept.Metadata[types.MailboxMetaSenderStatus])
}

func testNylasClient(t *testing.T, baseURL string) nylas.Client {
	t.Helper()

	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "api-key", BaseURL: baseURL}
	client := nylas.NewClient(cfg, logger.NewNoopLogger())
	require.NotNil(t, client)

	return client
}

// A code Nylas refuses is the user's to restart; Nylas failing or the grant gone is a 503. Each has one
// classification and the hint for the step that failed.
func TestConnectEmailSender_ReportsOneClassificationForNylasFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		tokenStatus, grantStatus int
		wantRejected             bool
		wantHint                 string
	}{
		"code refused":      {tokenStatus: http.StatusBadRequest, wantRejected: true, wantHint: "The sign-in expired or was already used; connect the mailbox again"},
		"nylas unavailable": {tokenStatus: http.StatusBadGateway, wantHint: "Could not complete mailbox authorization; try again shortly"},
		"grant missing":     {tokenStatus: http.StatusOK, grantStatus: http.StatusNotFound, wantHint: "Could not read the connected mailbox; try connecting it again"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v3/connect/token" {
					w.WriteHeader(tc.tokenStatus)
					_, _ = w.Write([]byte(`{"grant_id":"grant-1"}`))

					return
				}

				w.WriteHeader(tc.grantStatus)
			}))
			defer srv.Close()

			s, _ := emailSenderStoreTestService(t)
			s.mailboxes.client = testNylasClient(t, srv.URL)

			_, err := s.connectEmailSender(testutil.SetupContext(), "code-1", emailOAuthState{Provider: types.MailboxProviderGoogle})
			require.Equal(t, tc.wantRejected, ierr.IsValidation(err), "validation: %v", err)
			require.Equal(t, !tc.wantRejected, ierr.IsServiceUnavailable(err), "unavailable: %v", err)
			require.False(t, ierr.IsNotFound(err), "not found: %v", err)
			require.Equal(t, tc.wantHint, ierr.Hint(err))
		})
	}
}

// grantLockBusy fails every grant lock, as one held by a removal revoking the grant would after its wait.
type grantLockBusy struct {
	postgres.IClient
}

func (c grantLockBusy) LockWithWait(ctx context.Context, req postgres.LockRequest) error {
	if strings.HasPrefix(req.Key, "nylas_grant:") {
		return ierr.NewError("lock wait timed out").Mark(ierr.ErrDatabase)
	}

	return c.IClient.LockWithWait(ctx, req)
}

// A grant being revoked holds its lock, so a sign-in for it waits and fails rather than storing a grant about to go.
func TestConnectEmailSender_WaitsForTheGrantLock(t *testing.T) {
	revokes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_, _ = w.Write([]byte(`{"grant_id":"grant-1"}`))
		case http.MethodDelete:
			revokes++
		default:
			_, _ = w.Write([]byte(`{"data":{"email":"ar@flex.test","name":"AR"}}`))
		}
	}))
	defer srv.Close()

	s, repo := emailSenderStoreTestService(t)
	s.mailboxes.client = testNylasClient(t, srv.URL)
	s.mailboxes.db = grantLockBusy{IClient: s.mailboxes.db}
	ctx := testutil.SetupContext()

	_, err := s.connectEmailSender(ctx, "code-1", emailOAuthState{Provider: types.MailboxProviderGoogle})
	require.True(t, ierr.IsServiceUnavailable(err), "got %v", err)
	require.Zero(t, revokes, "the removal holding the lock owns the revoke")

	stored, err := repo.List(ctx, types.NewNoLimitConnectionFilter())
	require.NoError(t, err)
	require.Empty(t, stored)
}

// txGrantLocks holds each grant lock until the transaction that took it ends, as Postgres's transaction-scoped
// advisory locks do, and reports on waiting when the lock is already held.
type txGrantLocks struct {
	postgres.IClient
	mu      sync.Mutex
	held    map[string]chan struct{}
	waiting chan struct{}
}

type txGrantLocksKey struct{}

func (c *txGrantLocks) slot(key string) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.held[key] == nil {
		c.held[key] = make(chan struct{}, 1)
	}

	return c.held[key]
}

func (c *txGrantLocks) WithTx(ctx context.Context, fn func(context.Context) error) error {
	if _, inTx := ctx.Value(txGrantLocksKey{}).(map[string]bool); inTx {
		return fn(ctx)
	}

	taken := map[string]bool{}

	defer func() {
		for key := range taken {
			<-c.slot(key)
		}
	}()

	return c.IClient.WithTx(context.WithValue(ctx, txGrantLocksKey{}, taken), fn)
}

func (c *txGrantLocks) LockWithWait(ctx context.Context, req postgres.LockRequest) error {
	taken, inTx := ctx.Value(txGrantLocksKey{}).(map[string]bool)
	if !inTx || taken[req.Key] || !strings.HasPrefix(req.Key, "nylas_grant:") {
		return c.IClient.LockWithWait(ctx, req)
	}

	select {
	case c.slot(req.Key) <- struct{}{}:
	default:
		c.waiting <- struct{}{}
		c.slot(req.Key) <- struct{}{}
	}

	taken[req.Key] = true

	return nil
}

// A deletion notified while its grant is being stored waits for the mailbox to be stored, then marks it, rather than
// finding no mailbox and leaving one connected to a deleted grant.
func TestConnectEmailSender_AGrantNotificationDuringStorageMarksTheStoredMailbox(t *testing.T) {
	s, repo := emailSenderStoreTestService(t)
	locks := &txGrantLocks{IClient: s.mailboxes.db, held: map[string]chan struct{}{}, waiting: make(chan struct{}, 1)}
	s.mailboxes.db = locks

	deletedAt := clock.Now().Add(time.Hour) // after the authorization, so only the holder lookup decides
	notified := make(chan error, 1)
	// The notification arrives while the grant is read, after the store took the grant's lock.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"grant_id":"grant-1"}`))
			return
		}

		go func() {
			notified <- s.mailboxes.MarkGrantDisconnected(context.Background(), "grant-1", deletedAt)
		}()

		select {
		case <-locks.waiting:
		case err := <-notified:
			notified <- err // it did not wait for the store
		}

		_, _ = w.Write([]byte(`{"data":{"email":"ar@flex.test","name":"AR"}}`))
	}))
	defer srv.Close()

	s.mailboxes.client = testNylasClient(t, srv.URL)
	ctx := testutil.SetupContext()

	_, err := s.connectEmailSender(ctx, "code-1", emailOAuthState{Provider: types.MailboxProviderGoogle})
	require.NoError(t, err)
	require.NoError(t, <-notified)

	conns, err := repo.List(ctx, types.NewNoLimitConnectionFilter())
	require.NoError(t, err)
	require.Len(t, conns, 1)
	require.Equal(t, types.MailboxStatusReauthRequired, conns[0].MailboxStatus())
}
