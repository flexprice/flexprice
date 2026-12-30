package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// threadLookupFixture records a dunning thread with the same provider thread id in two mailboxes, each in its own
// tenant and holding its own grant.
func threadLookupFixture(t *testing.T) (*emailThreadService, map[string]string) {
	t.Helper()
	log := logger.NewNoopLogger()
	enc, err := security.NewEncryptionService(&config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "lookup-test-key"}}, log)
	require.NoError(t, err)

	logs := testutil.NewInMemoryEmailLogStore()
	conns := testutil.NewInMemoryConnectionStore()
	threads := testutil.NewInMemoryEmailThreadStore(logs)
	svc := &emailThreadService{ServiceParams{
		Logger:            log,
		DB:                testutil.NewMockPostgresClient(log),
		EncryptionService: enc,
		ConnectionRepo:    conns,
		EmailLogRepo:      logs,
		EmailThreadRepo:   threads,
	}}
	threadOf := map[string]string{}

	for _, m := range []struct{ tenant, env, conn, grant, thread string }{
		{"tenant_a", "env_a", "conn_a", "grant-a", "thread_a"},
		{"tenant_b", "env_b", "conn_b", "grant-b", "thread_b"},
	} {
		ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), m.tenant), m.env)
		require.NoError(t, conns.Create(ctx, &connection.Connection{
			ID: m.conn, Name: m.conn, ProviderType: types.SecretProviderNylas, EnvironmentID: m.env,
			Metadata:  map[string]interface{}{"grant_hash": svc.EncryptionService.Hash(m.grant), "email_address": m.conn + "@mail.test"},
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		require.NoError(t, threads.Create(ctx, &emailthread.EmailThread{
			ID: m.thread, EnvironmentID: m.env, EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_" + m.tenant,
			ConnectionID: lo.ToPtr(m.conn), Provider: types.EmailProviderNylas, ProviderThreadID: "shared-provider-thread",
			ThreadStatus: types.EmailThreadStatusOpen, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		threadOf[m.grant] = m.thread
	}

	return svc, threadOf
}

func TestFindNylasThreadPicksTheThreadWhoseMailboxHoldsTheGrant(t *testing.T) {
	svc, threadOf := threadLookupFixture(t)
	for _, grant := range []string{"grant-a", "grant-b"} {
		match, err := svc.findNylasThread(context.Background(), grant, "shared-provider-thread")
		require.NoError(t, err)
		require.NotNil(t, match)
		require.Equal(t, threadOf[grant], match.ThreadID, "the thread in the mailbox holding %s", grant)
	}
}

func TestFindNylasThreadRefusesAThreadHeldByNoMailboxWithTheGrant(t *testing.T) {
	svc, _ := threadLookupFixture(t)
	match, err := svc.findNylasThread(context.Background(), "grant-unknown", "shared-provider-thread")
	require.Nil(t, match)
	require.Error(t, err)
	require.True(t, ierr.IsValidation(err), "a thread no mailbox of the grant holds is a validation error, got %v", err)
	require.ErrorIs(t, err, errThreadNotHeld)
}

// listCounting is a connection store that runs beforeList ahead of each List, numbered from 1.
type listCounting struct {
	connection.Repository
	lists      int
	beforeList func(n int)
}

func (r *listCounting) List(ctx context.Context, filter *types.ConnectionFilter) ([]*connection.Connection, error) {
	r.lists++
	if r.beforeList != nil {
		r.beforeList(r.lists)
	}

	return r.Repository.List(ctx, filter)
}

func noGrantThreadWait(t *testing.T) {
	t.Helper()

	wait := grantThreadRetryWait
	grantThreadRetryWait = 0

	t.Cleanup(func() { grantThreadRetryWait = wait })
}

// A thread no mailbox of the grant holds is looked up once more, and then the message is acknowledged and ignored
// rather than failed, so Nylas does not redeliver it for days.
func TestRecordNylasMessage_IgnoresAThreadNotHeldByItsGrantAfterOneRetry(t *testing.T) {
	noGrantThreadWait(t)
	svc, _ := threadLookupFixture(t)
	conns := &listCounting{Repository: svc.ConnectionRepo}
	svc.ConnectionRepo = conns

	msg := &nylas.Message{ID: "msg-1", GrantID: "grant-unknown", ThreadID: "shared-provider-thread"}
	require.NoError(t, svc.recordNylasMessage(context.Background(), msg, false, false))
	require.Equal(t, 2, conns.lists, "looked up once and retried once")
}

// A reconnect installing the grant while the message arrives is caught by the retry.
func TestFindGrantThread_FindsTheThreadOnItsRetry(t *testing.T) {
	noGrantThreadWait(t)
	svc, threadOf := threadLookupFixture(t)
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
	conns := &listCounting{Repository: svc.ConnectionRepo}
	conns.beforeList = func(n int) {
		if n != 2 {
			return
		}

		conn, err := conns.Repository.Get(ctx, "conn_a")
		require.NoError(t, err)

		conn.Metadata["grant_hash"] = svc.EncryptionService.Hash("grant-new")
		require.NoError(t, conns.Repository.Update(ctx, conn))
	}
	svc.ConnectionRepo = conns

	match, err := svc.findGrantThread(context.Background(), "grant-new", "shared-provider-thread")
	require.NoError(t, err)
	require.NotNil(t, match)
	require.Equal(t, threadOf["grant-a"], match.ThreadID)
}

func TestFindNylasThreadIgnoresMailOutsideDunningThreads(t *testing.T) {
	svc, _ := threadLookupFixture(t)
	match, err := svc.findNylasThread(context.Background(), "grant-a", "unrelated-provider-thread")
	require.NoError(t, err)
	require.Nil(t, match)
}
