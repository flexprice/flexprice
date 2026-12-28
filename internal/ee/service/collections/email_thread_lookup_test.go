package collections

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// threadLookupFixture records a dunning thread with the same provider thread id in two mailboxes, each in its own
// tenant and holding its own grant.
func threadLookupFixture(t *testing.T) (*reminderService, map[string]string) {
	t.Helper()
	f := newReminderFixture(t, reminderCtxFor("tenant_a", "env_a"))
	svc := &reminderService{ServiceParams: f.params(nil)}
	threadOf := map[string]string{}
	for _, m := range []struct{ tenant, env, conn, grant, thread string }{
		{"tenant_a", "env_a", "conn_a", "grant-a", "thread_a"},
		{"tenant_b", "env_b", "conn_b", "grant-b", "thread_b"},
	} {
		ctx := reminderCtxFor(m.tenant, m.env)
		require.NoError(t, f.conns.Create(ctx, &connection.Connection{
			ID: m.conn, Name: m.conn, ProviderType: types.SecretProviderNylas, EnvironmentID: m.env,
			Metadata:  map[string]interface{}{"grant_hash": svc.EncryptionService.Hash(m.grant), "email_address": m.conn + "@mail.test"},
			BaseModel: types.GetDefaultBaseModel(ctx),
		}))
		require.NoError(t, f.threads.Create(ctx, &emailthread.EmailThread{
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
}

func TestFindNylasThreadIgnoresMailOutsideDunningThreads(t *testing.T) {
	svc, _ := threadLookupFixture(t)
	match, err := svc.findNylasThread(context.Background(), "grant-a", "unrelated-provider-thread")
	require.NoError(t, err)
	require.Nil(t, match)
}
