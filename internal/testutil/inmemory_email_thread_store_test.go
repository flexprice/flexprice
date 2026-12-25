package testutil

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func newTestThread(ctx context.Context, providerThreadID string) *emailthread.EmailThread {
	return &emailthread.EmailThread{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD), EntityType: types.SystemEntityTypeInvoice,
		EntityID: "inv_thread", ConnectionID: lo.ToPtr("conn_thread"), Provider: types.EmailProviderNylas,
		ProviderThreadID: providerThreadID, ThreadStatus: types.EmailThreadStatusOpen, BaseModel: types.GetDefaultBaseModel(ctx),
	}
}

// A connection's provider thread has one live thread, as the partial unique index keeps it.
func TestInMemoryEmailThreadCreateRefusesASecondLiveThread(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_thread"), "env_thread")
	threads := NewInMemoryEmailThreadStore(nil)
	first := newTestThread(ctx, "pthread")
	require.NoError(t, threads.Create(ctx, first))
	require.True(t, ierr.IsAlreadyExists(threads.Create(ctx, newTestThread(ctx, "pthread"))))

	first.Status = types.StatusArchived
	require.NoError(t, threads.Update(ctx, first))
	require.NoError(t, threads.Create(ctx, newTestThread(ctx, "pthread")), "an archived thread frees the provider thread")
}

// Reads and writes see only the tenant and environment in ctx unless the filter reads across tenants.
func TestInMemoryEmailThreadScopeAndFilters(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_thread"), "env_thread")
	other := types.SetEnvironmentID(ctx, "env_other")
	threads := NewInMemoryEmailThreadStore(nil)
	thr := newTestThread(ctx, "pthread")
	require.NoError(t, threads.Create(ctx, thr))

	_, err := threads.Get(other, thr.ID)
	require.True(t, ierr.IsNotFound(err))
	thr.ThreadStatus = types.EmailThreadStatusClosed
	require.True(t, ierr.IsNotFound(threads.Update(other, thr)))
	require.NoError(t, threads.Update(ctx, thr))

	filter := &types.EmailThreadFilter{QueryFilter: types.NewNoLimitQueryFilter(), ProviderThreadIDs: []string{"pthread"},
		ConnectionIDs: []string{"conn_thread"}, ThreadStatuses: []types.EmailThreadStatus{types.EmailThreadStatusClosed}}
	got, err := threads.List(other, filter)
	require.NoError(t, err)
	require.Empty(t, got)
	filter.AcrossTenants = true
	got, err = threads.List(other, filter)
	require.NoError(t, err)
	require.Len(t, got, 1)
	n, err := threads.Count(ctx, &types.EmailThreadFilter{EntityIDs: []string{"inv_thread"}, ThreadStatuses: []types.EmailThreadStatus{types.EmailThreadStatusOpen}})
	require.NoError(t, err)
	require.Equal(t, 0, n)
}
