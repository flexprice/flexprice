//go:build pgintegration

package ent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
)

type deletionFixture struct {
	ctx       context.Context
	client    postgres.IClient
	repo      events.DeletionRequestRepository
	requestID string
}

func newDeletionFixture(t *testing.T, startedAt time.Time, customers ...string) *deletionFixture {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)
	t.Cleanup(func() { _ = client.Close() })

	run := strings.ReplaceAll(types.GenerateUUID(), "-", "")[:12]
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_pg_"+run), "env_pg_"+run), "user_test")
	t.Cleanup(func() {
		_, err := client.Writer(context.Background()).ExecContext(context.Background(),
			"DELETE FROM event_deletion_requests WHERE tenant_id = ANY($1)", pq.Array([]string{types.GetTenantID(ctx)}))
		require.NoError(t, err)
	})

	f := &deletionFixture{
		ctx:       ctx,
		client:    client,
		repo:      entrepo.NewEventDeletionRequestRepository(client, log),
		requestID: "req_" + run,
	}

	periodStart := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	rows := make([]*events.DeletionRequest, 0, len(customers))
	for _, customer := range customers {
		rows = append(rows, &events.DeletionRequest{
			ID:                 "evtdel_" + run + "_" + customer,
			RequestID:          f.requestID,
			ExternalCustomerID: customer + "_" + run,
			PeriodStart:        periodStart,
			PeriodEnd:          periodStart.Add(24 * time.Hour),
			DeletionStatus:     types.EventDeletionStatusDeleting,
			StartedAt:          startedAt.Truncate(time.Microsecond),
		})
	}
	require.NoError(t, f.repo.CreateBulk(ctx, rows))

	return f
}

func (f *deletionFixture) claimedAt(t *testing.T) []*time.Time {
	t.Helper()
	rows, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)

	claimed := make([]*time.Time, 0, len(rows))
	for _, row := range rows {
		claimed = append(claimed, row.ClaimedAt)
	}

	return claimed
}

func TestClaim_AllOrNothing(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "a", "b")
	rows, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NoError(t, f.repo.MarkTerminal(f.ctx, []string{rows[0].ID}, types.EventDeletionStatusFailed, types.EventDeletionReasonMutationFailed))

	ok, err := f.repo.Claim(f.ctx, f.requestID, time.Now().Add(-time.Hour))

	require.NoError(t, err)
	require.False(t, ok)
	for _, claimed := range f.claimedAt(t) {
		require.Nil(t, claimed)
	}
}

func TestClaim_ReclaimIsTrue(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "a", "b")

	first, err := f.repo.Claim(f.ctx, f.requestID, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	second, err := f.repo.Claim(f.ctx, f.requestID, time.Now().Add(-time.Hour))
	require.NoError(t, err)

	require.True(t, first)
	require.True(t, second)
	for _, claimed := range f.claimedAt(t) {
		require.NotNil(t, claimed)
	}
}

func TestClaim_RefusesRowsOlderThanAbandonAge(t *testing.T) {
	f := newDeletionFixture(t, time.Now().Add(-61*time.Minute), "a", "b")

	ok, err := f.repo.Claim(f.ctx, f.requestID, time.Now().Add(-time.Hour))

	require.NoError(t, err)
	require.False(t, ok)
	for _, claimed := range f.claimedAt(t) {
		require.Nil(t, claimed)
	}
}

func TestUpdateProgress_WritesOnlyNonNilFields(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "a")
	step := types.EventDeletionStepRecording
	rows := uint64(7)

	require.NoError(t, f.repo.UpdateProgress(f.ctx, f.requestID, &events.DeletionProgress{
		Step:              &step,
		ManifestRows:      &rows,
		IncrementAttempts: true,
	}))
	require.NoError(t, f.repo.UpdateProgress(f.ctx, f.requestID, &events.DeletionProgress{IncrementAttempts: true}))

	got, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, step, got[0].Step)
	require.Equal(t, rows, got[0].ManifestRows)
	require.Equal(t, 2, got[0].Attempts)
}

func TestClaim_ReclaimsWhenAnotherRowIsAlreadyClaimed(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "a", "b")
	rows, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	_, err = f.client.Writer(f.ctx).ExecContext(f.ctx,
		"UPDATE event_deletion_requests SET claimed_at = now() WHERE id = $1", rows[0].ID)
	require.NoError(t, err)

	ok, err := f.repo.Claim(f.ctx, f.requestID, time.Now().Add(-time.Hour))

	require.NoError(t, err)
	require.True(t, ok)
	for _, claimed := range f.claimedAt(t) {
		require.NotNil(t, claimed)
	}
}
