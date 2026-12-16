//go:build pgintegration

package ent_test

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/samber/lo"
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

func (f *deletionFixture) idsByCustomer(t *testing.T) map[string]string {
	t.Helper()
	rows, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)

	ids := make(map[string]string, len(rows))
	for _, row := range rows {
		ids[strings.SplitN(row.ExternalCustomerID, "_", 2)[0]] = row.ID
	}

	return ids
}

func (f *deletionFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := f.client.Writer(f.ctx).ExecContext(f.ctx, query, args...)
	require.NoError(t, err)
}

func (f *deletionFixture) listCustomers(t *testing.T, filter *types.EventDeletionRequestFilter) []string {
	t.Helper()
	rows, err := f.repo.ListAll(f.ctx, filter)
	require.NoError(t, err)

	customers := make([]string, 0, len(rows))
	for _, row := range rows {
		customers = append(customers, strings.SplitN(row.ExternalCustomerID, "_", 2)[0])
	}
	sort.Strings(customers)

	return customers
}

func TestListAll_SchedulerFilters(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "fresh", "old", "errored", "due", "notdue", "rechecked")
	ids := f.idsByCustomer(t)

	f.exec(t, "UPDATE event_deletion_requests SET started_at = now() - interval '5 minutes' WHERE id = ANY($1)",
		pq.Array([]string{ids["old"], ids["errored"]}))
	f.exec(t, "UPDATE event_deletion_requests SET last_error = 'X' WHERE id = $1", ids["errored"])
	f.exec(t, "UPDATE event_deletion_requests SET deletion_status = 'COMPLETED', completed_at = now() - interval '2 hours' WHERE id = ANY($1)",
		pq.Array([]string{ids["due"], ids["rechecked"]}))
	f.exec(t, "UPDATE event_deletion_requests SET deletion_status = 'COMPLETED', completed_at = now() - interval '10 minutes' WHERE id = $1", ids["notdue"])
	f.exec(t, `UPDATE event_deletion_requests SET recheck = '{"checked_at":"2026-12-01T00:00:00Z","survivors":0,"reingested":0}' WHERE id = $1`, ids["rechecked"])

	deleting := types.NewNoLimitEventDeletionRequestFilter()
	deleting.DeletionStatus = types.EventDeletionStatusDeleting
	deleting.HasLastError = lo.ToPtr(false)
	deleting.StartedAtLT = lo.ToPtr(time.Now().Add(-30 * time.Second))
	require.Equal(t, []string{"old"}, f.listCustomers(t, deleting))

	withError := types.NewNoLimitEventDeletionRequestFilter()
	withError.HasLastError = lo.ToPtr(true)
	require.Equal(t, []string{"errored"}, f.listCustomers(t, withError))

	rechecks := types.NewNoLimitEventDeletionRequestFilter()
	rechecks.DeletionStatus = types.EventDeletionStatusCompleted
	rechecks.CompletedAtLT = lo.ToPtr(time.Now().Add(-time.Hour))
	rechecks.Rechecked = lo.ToPtr(false)
	require.Equal(t, []string{"due"}, f.listCustomers(t, rechecks))

	rechecked := types.NewNoLimitEventDeletionRequestFilter()
	rechecked.Rechecked = lo.ToPtr(true)
	require.Equal(t, []string{"rechecked"}, f.listCustomers(t, rechecked))
}

func TestUpdateProgress_WritesOnlyNonNilFields(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "a")
	step := types.EventDeletionStepRecording
	rows := uint64(7)
	manifestEvents := uint64(5)
	lastError := "X"

	require.NoError(t, f.repo.UpdateProgress(f.ctx, f.requestID, &events.DeletionProgress{
		Step:           &step,
		ManifestRows:   &rows,
		ManifestEvents: &manifestEvents,
	}))
	require.NoError(t, f.repo.UpdateProgress(f.ctx, f.requestID, &events.DeletionProgress{LastError: &lastError}))

	got, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, step, got[0].Step)
	require.Equal(t, rows, got[0].ManifestRows)
	require.Equal(t, manifestEvents, got[0].ManifestEvents)
	require.Equal(t, "X", *got[0].LastError)

	require.NoError(t, f.repo.UpdateProgress(f.ctx, f.requestID, &events.DeletionProgress{ClearLastError: true}))

	cleared, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Nil(t, cleared[0].LastError)
	require.Equal(t, step, cleared[0].Step)
}

func TestMarkTerminal_CompletedClearsLastError(t *testing.T) {
	f := newDeletionFixture(t, time.Now(), "a")
	rows, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	code := "CH_TIMEOUT"
	require.NoError(t, f.repo.UpdateProgress(f.ctx, f.requestID, &events.DeletionProgress{LastError: &code}))
	withError, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.NotNil(t, withError[0].LastError)

	require.NoError(t, f.repo.MarkTerminal(f.ctx, []string{rows[0].ID}, types.EventDeletionStatusCompleted, ""))

	done, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.Equal(t, types.EventDeletionStatusCompleted, done[0].DeletionStatus)
	require.Nil(t, done[0].LastError)
}

func TestListRequests_PagesByRequestNewestFirst(t *testing.T) {
	f := newDeletionFixture(t, time.Now().Add(-3*time.Hour), "a1", "a2", "a3")
	newer := &deletionFixture{ctx: f.ctx, client: f.client, repo: f.repo, requestID: f.requestID + "_new"}
	require.NoError(t, f.repo.CreateBulk(f.ctx, []*events.DeletionRequest{{
		ID:                 "evtdel_" + f.requestID + "_new",
		RequestID:          newer.requestID,
		ExternalCustomerID: "b1_" + f.requestID,
		PeriodStart:        time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond),
		PeriodEnd:          time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Microsecond),
		DeletionStatus:     types.EventDeletionStatusCompleted,
		StartedAt:          time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond),
	}}))

	filter := &types.EventDeletionRequestFilter{QueryFilter: &types.QueryFilter{Limit: lo.ToPtr(1), Offset: lo.ToPtr(0)}}
	rows, total, err := f.repo.ListRequests(f.ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, rows, 1)
	require.Equal(t, newer.requestID, rows[0].RequestID)

	filter.Offset = lo.ToPtr(1)
	rows, total, err = f.repo.ListRequests(f.ctx, filter)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, rows, 3, "all legs of the older request")
	for _, row := range rows {
		require.Equal(t, f.requestID, row.RequestID)
	}

	completed := &types.EventDeletionRequestFilter{
		QueryFilter:    &types.QueryFilter{Limit: lo.ToPtr(10)},
		DeletionStatus: types.EventDeletionStatusCompleted,
	}
	rows, total, err = f.repo.ListRequests(f.ctx, completed)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, rows, 1)

	legs, err := f.repo.ListByRequestID(f.ctx, f.requestID)
	require.NoError(t, err)
	require.NoError(t, f.repo.MarkTerminal(f.ctx, []string{legs[0].ID, legs[1].ID}, types.EventDeletionStatusCompleted, ""))

	deleting := &types.EventDeletionRequestFilter{
		QueryFilter:    &types.QueryFilter{Limit: lo.ToPtr(10)},
		DeletionStatus: types.EventDeletionStatusDeleting,
	}
	rows, total, err = f.repo.ListRequests(f.ctx, deleting)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, rows, 3, "mixed-status legs all returned")

	other := types.SetTenantID(f.ctx, "tenant_unrelated")
	rows, total, err = f.repo.ListRequests(other, filter)
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, rows)
}

func TestListRequests_FiltersByCustomerFeatureAndTime(t *testing.T) {
	startedAt := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	f := newDeletionFixture(t, startedAt, "a1", "a2")
	run := strings.TrimPrefix(f.requestID, "req_")
	f.exec(t, `UPDATE event_deletion_requests SET scope = '{"external_customer_ids":["scoped_cus"],"feature_ids":["feat_x","feat_y"]}'::jsonb WHERE request_id = $1`, f.requestID)

	otherID := f.requestID + "_other"
	require.NoError(t, f.repo.CreateBulk(f.ctx, []*events.DeletionRequest{{
		ID:                 "evtdel_" + otherID,
		RequestID:          otherID,
		ExternalCustomerID: "b1_" + run,
		PeriodStart:        startedAt,
		PeriodEnd:          startedAt.Add(time.Hour),
		DeletionStatus:     types.EventDeletionStatusCompleted,
		StartedAt:          startedAt.Add(time.Hour),
		FeatureIDs:         []string{"feat_z"},
	}}))
	f.exec(t, `UPDATE event_deletion_requests SET scope = '{"feature_ids":["feat_z"]}'::jsonb WHERE request_id = $1`, otherID)

	tests := []struct {
		name   string
		filter types.EventDeletionRequestFilter
		want   []string
	}{
		{"scope customer", types.EventDeletionRequestFilter{ExternalCustomerID: "scoped_cus"}, []string{f.requestID}},
		{"leg customer", types.EventDeletionRequestFilter{ExternalCustomerID: "b1_" + run}, []string{otherID}},
		{"unknown customer", types.EventDeletionRequestFilter{ExternalCustomerID: "nobody"}, nil},
		{"any feature", types.EventDeletionRequestFilter{FeatureIDs: []string{"feat_y", "feat_z"}}, []string{otherID, f.requestID}},
		{"feature and status", types.EventDeletionRequestFilter{FeatureIDs: []string{"feat_y", "feat_z"}, DeletionStatus: types.EventDeletionStatusCompleted}, []string{otherID}},
		{"customer and feature mismatch", types.EventDeletionRequestFilter{ExternalCustomerID: "scoped_cus", FeatureIDs: []string{"feat_z"}}, nil},
		{"time window", types.EventDeletionRequestFilter{StartTime: lo.ToPtr(startedAt.Add(30 * time.Minute)), EndTime: lo.ToPtr(startedAt.Add(2 * time.Hour))}, []string{otherID}},
		{"end exclusive", types.EventDeletionRequestFilter{EndTime: lo.ToPtr(startedAt.Add(time.Hour))}, []string{f.requestID}},
	}
	for _, tt := range tests {
		filter := tt.filter
		filter.QueryFilter = &types.QueryFilter{Limit: lo.ToPtr(10)}

		rows, total, err := f.repo.ListRequests(f.ctx, &filter)
		require.NoError(t, err, tt.name)

		var got []string
		for _, row := range rows {
			if len(got) == 0 || got[len(got)-1] != row.RequestID {
				got = append(got, row.RequestID)
			}
		}
		require.Equal(t, tt.want, got, tt.name)
		require.Equal(t, len(tt.want), total, tt.name)
	}

	other := types.SetTenantID(f.ctx, "tenant_unrelated")
	rows, total, err := f.repo.ListRequests(other, &types.EventDeletionRequestFilter{ExternalCustomerID: "scoped_cus"})
	require.NoError(t, err)
	require.Zero(t, total)
	require.Empty(t, rows)
}
