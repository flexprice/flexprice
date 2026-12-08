package clickhouse

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const deletionTestEnv = "env_del"

var (
	deletionPeriodStart = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	deletionPeriodEnd   = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	deletionEventTime   = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
)

type deletionFixture struct {
	t      *testing.T
	store  *clickhouse.ClickHouseStore
	repo   events.DeletedEventsLogRepository
	tenant string
	env    string
}

func newDeletionFixture(t *testing.T) *deletionFixture {
	t.Helper()
	store := newRealClickHouseTestStore(t)

	log, err := logger.NewLogger(&config.Configuration{Logging: config.LoggingConfig{Level: types.LogLevelInfo}})
	require.NoError(t, err)

	f := &deletionFixture{
		t:      t,
		store:  store,
		repo:   NewEventDeletionLogRepository(store, log),
		tenant: "tenant_" + uuid.NewString(),
		env:    deletionTestEnv,
	}
	f.cleanUpTenant(f.tenant)
	return f
}

func (f *deletionFixture) cleanUpTenant(tenant string) {
	f.t.Cleanup(func() {
		for _, table := range []string{"events", "meter_usage", "deleted_events_logs"} {
			_ = f.store.GetConn().Exec(context.Background(),
				"ALTER TABLE "+table+" DELETE WHERE tenant_id = ? SETTINGS mutations_sync = 0", tenant)
		}
	})
}

// Same ids, other tenant or environment.
func (f *deletionFixture) sibling(tenant, env string) *deletionFixture {
	other := *f
	other.tenant = tenant
	other.env = env
	if tenant != f.tenant {
		f.cleanUpTenant(tenant)
	}
	return &other
}

func (f *deletionFixture) exec(query string, args ...interface{}) {
	f.t.Helper()
	require.NoError(f.t, f.store.GetConn().Exec(context.Background(), query, args...))
}

func (f *deletionFixture) seedEvent(id, customer string, ingestedAt time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO events (id, tenant_id, external_customer_id, environment_id, event_name, source, timestamp, ingested_at, properties)
		SELECT ?, ?, ?, ?, 'api_call', 'test', ?, `+cutoffExpr+`, 'payload'`,
		id, f.tenant, customer, f.env, deletionEventTime, cutoffArg(ingestedAt))
}

func (f *deletionFixture) seedUsage(id, meter, customer string, ingestedAt time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO meter_usage (id, tenant_id, environment_id, external_customer_id, meter_id, event_name, timestamp, ingested_at, qty_total, source, properties)
		SELECT ?, ?, ?, ?, ?, 'api_call', ?, `+cutoffExpr+`, toDecimal128(1, 15), 'test', 'payload'`,
		id, f.tenant, f.env, customer, meter, deletionEventTime, cutoffArg(ingestedAt))
}

func (f *deletionFixture) seedMetered(id, meter, customer string) {
	f.seedEvent(id, customer, time.Now().Add(-48*time.Hour))
	f.seedUsage(id, meter, customer, time.Now().Add(-48*time.Hour))
}

func (f *deletionFixture) seedLog(requestID, eventID, meter, customer string, eventIngestedAt time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO deleted_events_logs (event_id, meter_id, tenant_id, environment_id, external_customer_id, event_name,
			event_timestamp, event_ingested_at, qty_total, deleted_at, deleted_by, request_id)
		SELECT ?, ?, ?, ?, ?, 'api_call', ?, `+cutoffExpr+`, toDecimal128(0, 15), ?, 'tester', ?`,
		eventID, meter, f.tenant, f.env, customer, deletionEventTime, cutoffArg(eventIngestedAt), time.Now().UTC(), requestID)
}

func (f *deletionFixture) scope(customers []string, meters []string, ids ...string) *events.MeterUsageQueryParams {
	return &events.MeterUsageQueryParams{
		TenantID:            f.tenant,
		EnvironmentID:       f.env,
		ExternalCustomerIDs: customers,
		MeterIDs:            meters,
		IDs:                 ids,
		StartTime:           deletionPeriodStart,
		EndTime:             deletionPeriodEnd,
	}
}

func (f *deletionFixture) ref(requestID string) events.ManifestRef {
	return events.ManifestRef{TenantID: f.tenant, EnvironmentID: f.env, RequestID: requestID}
}

func (f *deletionFixture) stamp(requestID string) events.DeletionStamp {
	return events.DeletionStamp{RequestID: requestID, DeletedBy: "tester", DeletedAt: time.Now().UTC()}
}

func newRequestID() string { return "evdrun_" + uuid.NewString() }

func (f *deletionFixture) count(query string, args ...interface{}) uint64 {
	f.t.Helper()
	var n uint64
	require.NoError(f.t, f.store.GetConn().QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func (f *deletionFixture) tableCount(table, customer string) uint64 {
	return f.count("SELECT uniqExact(id) FROM "+table+" WHERE tenant_id = ? AND external_customer_id = ?", f.tenant, customer)
}

func (f *deletionFixture) deleteAndWait(table events.DeletionTable, scope *events.MeterUsageQueryParams, ref events.ManifestRef, attempt string) {
	f.t.Helper()
	ctx := context.Background()
	marker := ref.RequestID + ":" + string(table) + ":" + attempt
	require.NoError(f.t, f.repo.SubmitDelete(ctx, table, scope, ref, marker))

	f.waitDone(table, marker, 60*time.Second)
}

func (f *deletionFixture) waitDone(table events.DeletionTable, marker string, timeout time.Duration) {
	f.t.Helper()
	require.Eventually(f.t, func() bool {
		status, err := f.repo.GetMutationStatus(context.Background(), table, marker)
		if !assert.NoError(f.t, err) {
			return false
		}
		assert.NotEqual(f.t, events.MutationFailing, status.State)
		return status.State == events.MutationDone
	}, timeout, 200*time.Millisecond)
}

func TestRecordManifest_FeatureNarrowed_FoldsInPriorLeftovers(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")
	f.seedMetered("e2", "m1", "c1")
	leftoverAt := time.Now().Add(-48 * time.Hour)
	f.seedEvent("e3", "c1", leftoverAt)
	f.seedLog("evdrun_old", "e3", "m1", "c1", leftoverAt)

	scope := f.scope([]string{"c1"}, []string{"m1"})
	requestID := newRequestID()
	ref := f.ref(requestID)

	added, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 3, added)

	got, err := f.repo.CountManifest(ctx, ref)
	require.NoError(t, err)
	require.EqualValues(t, 3, got.Rows)
	require.EqualValues(t, 3, got.Events)

	folded := f.count("SELECT count() FROM deleted_events_logs WHERE tenant_id = ? AND request_id = ? AND event_id = 'e3' AND meter_id = ''",
		f.tenant, requestID)
	require.EqualValues(t, 1, folded)

	counts, err := f.repo.CountTargets(ctx, scope, ref)
	require.NoError(t, err)
	require.EqualValues(t, 3, counts.Events)
	require.EqualValues(t, 2, counts.MeterUsageRows)
}

func TestRecordManifest_FoldInSkipsIdsWithLiveUsage(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")
	f.seedMetered("e5", "m2", "c1")
	f.seedLog("evdrun_old", "e5", "m1", "c1", time.Now().Add(-48*time.Hour))

	requestID := newRequestID()
	_, err := f.repo.RecordManifest(ctx, f.scope([]string{"c1"}, []string{"m1"}), f.stamp(requestID))
	require.NoError(t, err)

	inManifest := f.count("SELECT count() FROM deleted_events_logs WHERE tenant_id = ? AND request_id = ? AND event_id = 'e5'", f.tenant, requestID)
	require.EqualValues(t, 0, inManifest)
}

func TestRecordManifest_FoldInSkipsReplacementEvent(t *testing.T) {
	f := newDeletionFixture(t)

	originalAt := time.Now().Add(-48 * time.Hour)
	replacementAt := time.Now().Add(-24 * time.Hour)
	f.seedMetered("e1", "m1", "c1")
	f.seedEvent("e3", "c1", replacementAt)
	f.seedLog("evdrun_old", "e3", "m1", "c1", originalAt)

	requestID := newRequestID()
	_, err := f.repo.RecordManifest(context.Background(), f.scope([]string{"c1"}, []string{"m1"}), f.stamp(requestID))
	require.NoError(t, err)

	folded := f.count("SELECT count() FROM deleted_events_logs WHERE tenant_id = ? AND request_id = ? AND event_id = 'e3'", f.tenant, requestID)
	require.EqualValues(t, 0, folded, "a re-ingested event reusing a deleted id is not the leftover")
}

func TestSubmitDelete_MeterUsageMatchesPairsNotIds(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	at := time.Now().Add(-48 * time.Hour)
	f.seedEvent("e1", "c1", at)
	f.seedUsage("e1", "m1", "c1", at)
	f.seedUsage("e1", "m2", "c1", at)

	requestID := newRequestID()
	ref := f.ref(requestID)
	f.seedLog(requestID, "e1", "m1", "c1", at)
	scope := f.scope([]string{"c1"}, []string{"m1", "m2"})

	before, err := f.repo.CountSurvivors(ctx, scope, ref, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, before.ManifestMeterUsage)
	require.EqualValues(t, 1, before.ScopeMeterUsage)

	f.deleteAndWait(events.DeletionTableMeterUsage, scope, ref, "0")

	require.EqualValues(t, 0, f.count("SELECT count() FROM meter_usage WHERE tenant_id = ? AND id = 'e1' AND meter_id = 'm1'", f.tenant))
	require.EqualValues(t, 1, f.count("SELECT count() FROM meter_usage WHERE tenant_id = ? AND id = 'e1' AND meter_id = 'm2'", f.tenant))
}

func TestCountSurvivors_FeatureNarrowedIgnoresScopeEvents(t *testing.T) {
	f := newDeletionFixture(t)

	f.seedMetered("e1", "m1", "c1")
	f.seedEvent("unrelated", "c1", time.Now().Add(-48*time.Hour))

	survivors, err := f.repo.CountSurvivors(context.Background(), f.scope([]string{"c1"}, []string{"m1"}), f.ref(newRequestID()), nil)
	require.NoError(t, err)
	require.EqualValues(t, 0, survivors.ScopeEvents)
	require.EqualValues(t, 1, survivors.ScopeMeterUsage)
}

func TestCountManifest_DuplicateRowsCountOnce(t *testing.T) {
	f := newDeletionFixture(t)
	requestID := newRequestID()

	f.seedLog(requestID, "e1", "m1", "c1", deletionEventTime)
	f.seedLog(requestID, "e1", "m1", "c1", deletionEventTime)
	f.seedLog(requestID, "e1", "m2", "c1", deletionEventTime)

	got, err := f.repo.CountManifest(context.Background(), f.ref(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Rows)
	require.EqualValues(t, 1, got.Events)
}

func TestRecordManifest_Replay_AddsNothing(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")
	f.seedEvent("e3", "c1", time.Now().Add(-48*time.Hour))

	scope := f.scope([]string{"c1"}, nil)
	requestID := newRequestID()

	first, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 2, first)

	second, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 0, second)

	got, err := f.repo.CountManifest(ctx, f.ref(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Rows)
}

func TestRecordManifest_EventIDsOnly(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")
	f.seedMetered("e2", "m1", "c1")
	f.seedEvent("e4", "c1", time.Now().Add(-48*time.Hour))

	requestID := newRequestID()
	added, err := f.repo.RecordManifest(ctx, f.scope([]string{"c1"}, nil, "e1", "e4"), f.stamp(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 2, added)

	got, err := f.repo.CountManifest(ctx, f.ref(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Rows)

	unmetered := f.count("SELECT count() FROM deleted_events_logs WHERE tenant_id = ? AND request_id = ? AND event_id = 'e4' AND meter_id = ''", f.tenant, requestID)
	require.EqualValues(t, 1, unmetered)
}

func TestSubmitDelete_ThenSurvivorsZero(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")
	f.seedMetered("e2", "m2", "c1")
	f.seedEvent("e3", "c1", time.Now().Add(-48*time.Hour))
	f.seedMetered("other", "m1", "c2")

	scope := f.scope([]string{"c1"}, nil)
	requestID := newRequestID()
	ref := f.ref(requestID)

	_, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)

	f.deleteAndWait(events.DeletionTableMeterUsage, scope, ref, "0")
	f.deleteAndWait(events.DeletionTableEvents, scope, ref, "0")

	survivors, err := f.repo.CountSurvivors(ctx, scope, ref, nil)
	require.NoError(t, err)
	require.Equal(t, events.Survivors{}, *survivors)

	require.EqualValues(t, 0, f.tableCount("meter_usage", "c1"))
	require.EqualValues(t, 0, f.tableCount("events", "c1"))
	require.EqualValues(t, 1, f.tableCount("meter_usage", "c2"))
	require.EqualValues(t, 1, f.tableCount("events", "c2"))
}

func TestCountSurvivors_ScopeRowNotInManifest(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")

	scope := f.scope([]string{"c1"}, nil)
	requestID := newRequestID()
	ref := f.ref(requestID)

	_, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)
	f.deleteAndWait(events.DeletionTableMeterUsage, scope, ref, "0")

	f.seedUsage("e9", "m1", "c1", time.Now().Add(-time.Hour))

	survivors, err := f.repo.CountSurvivors(ctx, scope, ref, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, survivors.ScopeMeterUsage)
	require.EqualValues(t, 0, survivors.ManifestMeterUsage)
}

func TestCountSurvivors_ReingestedAfterCutoff(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")

	scope := f.scope([]string{"c1"}, nil)
	requestID := newRequestID()
	ref := f.ref(requestID)

	_, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)
	f.deleteAndWait(events.DeletionTableMeterUsage, scope, ref, "0")
	f.deleteAndWait(events.DeletionTableEvents, scope, ref, "0")

	cutoff := time.Now().UTC()
	later := cutoff.Add(time.Hour)
	f.seedEvent("e1", "c1", later)
	f.seedUsage("e1", "m1", "c1", later)

	survivors, err := f.repo.CountSurvivors(ctx, scope, ref, &cutoff)
	require.NoError(t, err)
	require.Equal(t, events.Survivors{Reingested: 1}, *survivors)
}

func TestCountSurvivors_CutoffKeepsMillisecondPrecision(t *testing.T) {
	f := newDeletionFixture(t)

	second := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	f.seedEvent("e1", "c1", second.Add(500*time.Millisecond))
	f.seedUsage("e1", "m1", "c1", second.Add(500*time.Millisecond))
	cutoff := second.Add(800 * time.Millisecond)

	survivors, err := f.repo.CountSurvivors(context.Background(), f.scope([]string{"c1"}, nil), f.ref(newRequestID()), &cutoff)

	require.NoError(t, err)
	require.EqualValues(t, 0, survivors.Reingested, "a row ingested 300ms before the cutoff is not reingested")
}

func TestGetMutationStatus_AbsentForUnknownMarker(t *testing.T) {
	f := newDeletionFixture(t)

	status, err := f.repo.GetMutationStatus(context.Background(), events.DeletionTableMeterUsage, newRequestID()+":meter_usage:0")
	require.NoError(t, err)
	require.Equal(t, events.MutationAbsent, status.State)
}

func TestGetMutationStatus_DuplicateMarkerReportsDone(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")

	scope := f.scope([]string{"c1"}, nil)
	requestID := newRequestID()
	ref := f.ref(requestID)

	_, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)

	marker := requestID + ":meter_usage:0"
	require.NoError(t, f.repo.SubmitDelete(ctx, events.DeletionTableMeterUsage, scope, ref, marker))
	require.NoError(t, f.repo.SubmitDelete(ctx, events.DeletionTableMeterUsage, scope, ref, marker))

	f.waitDone(events.DeletionTableMeterUsage, marker, 15*time.Second)
}

func TestGetMutationStatus_MarkerDoesNotMatchLongerAttempt(t *testing.T) {
	f := newDeletionFixture(t)

	f.seedMetered("e1", "m1", "c1")

	scope := f.scope([]string{"c1"}, nil)
	requestID := newRequestID()
	ref := f.ref(requestID)

	_, err := f.repo.RecordManifest(context.Background(), scope, f.stamp(requestID))
	require.NoError(t, err)
	f.deleteAndWait(events.DeletionTableMeterUsage, scope, ref, "10")

	status, err := f.repo.GetMutationStatus(context.Background(), events.DeletionTableMeterUsage, requestID+":meter_usage:1")
	require.NoError(t, err)
	require.Equal(t, events.MutationAbsent, status.State)
}

func TestSubmitDelete_AcceptedWithSubquery(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()

	f.seedMetered("e1", "m1", "c1")

	scope := f.scope([]string{"c1"}, []string{"m1"})
	requestID := newRequestID()
	ref := f.ref(requestID)

	_, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)

	marker := requestID + ":meter_usage:0"
	require.NoError(t, f.repo.SubmitDelete(ctx, events.DeletionTableMeterUsage, scope, ref, marker))
	f.waitDone(events.DeletionTableMeterUsage, marker, 60*time.Second)

	other, err := f.repo.OtherDeletionRunning(ctx, events.DeletionTableMeterUsage, marker)
	require.NoError(t, err)
	require.False(t, other)
}

func TestCountStrandedMeters(t *testing.T) {
	f := newDeletionFixture(t)

	f.seedMetered("e1", "m1", "c1")
	f.seedUsage("e1", "m2", "c1", time.Now().Add(-48*time.Hour))
	f.seedMetered("e2", "m1", "c1")

	narrowed, err := f.repo.CountStrandedMeters(context.Background(), f.scope([]string{"c1"}, []string{"m1"}))
	require.NoError(t, err)
	require.EqualValues(t, 1, narrowed.EventCount)
	require.Equal(t, []string{"m2"}, narrowed.MetersInvolved)

	unnarrowed, err := f.repo.CountStrandedMeters(context.Background(), f.scope([]string{"c1"}, nil))
	require.NoError(t, err)
	require.EqualValues(t, 0, unnarrowed.EventCount)
}

func TestManifestIDsAfter_PagesWithoutGaps(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()
	requestID := newRequestID()
	ref := f.ref(requestID)

	want := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		id := fmt.Sprintf("evt_%02d", i)
		want = append(want, id)
		f.seedLog(requestID, id, "m1", "c1", deletionEventTime)
	}
	f.seedLog(newRequestID(), "evt_other", "m1", "c1", deletionEventTime)

	var got []string
	var pages int
	after := ""
	for {
		page, err := f.repo.ManifestIDsAfter(ctx, ref, after, 10)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}

		pages++
		got = append(got, page...)
		after = page[len(page)-1]
	}

	require.Equal(t, 3, pages)
	require.Equal(t, want, got)
}

func TestEventDeletion_OtherTenantAndEnvironmentAreUntouched(t *testing.T) {
	f := newDeletionFixture(t)
	ctx := context.Background()
	requestID := newRequestID()
	ref := f.ref(requestID)
	leftoverAt := time.Now().Add(-48 * time.Hour)

	f.seedMetered("e1", "m1", "c1")
	f.seedEvent("e3", "c1", leftoverAt)
	f.seedLog("evdrun_old", "e3", "m1", "c1", leftoverAt)

	siblings := []*deletionFixture{
		f.sibling("tenant_"+uuid.NewString(), f.env),
		f.sibling(f.tenant, "env_other"),
	}
	for _, sibling := range siblings {
		sibling.seedMetered("e1", "m1", "c1")
		sibling.seedUsage("e1", "m2", "c1", leftoverAt)
		sibling.seedEvent("e3", "c1", leftoverAt)
		sibling.seedEvent("e4", "c1", leftoverAt)
		sibling.seedLog("evdrun_old", "e3", "m1", "c1", leftoverAt)
		sibling.seedLog("evdrun_old", "e4", "m1", "c1", leftoverAt)
		sibling.seedLog(requestID, "e1", "m1", "c1", leftoverAt)
	}

	scope := f.scope([]string{"c1"}, []string{"m1"})

	stranded, err := f.repo.CountStrandedMeters(ctx, scope)
	require.NoError(t, err)
	require.EqualValues(t, 0, stranded.EventCount)

	counts, err := f.repo.CountTargets(ctx, scope, ref)
	require.NoError(t, err)
	require.EqualValues(t, 2, counts.Events)
	require.EqualValues(t, 1, counts.MeterUsageRows)

	added, err := f.repo.RecordManifest(ctx, scope, f.stamp(requestID))
	require.NoError(t, err)
	require.EqualValues(t, 2, added)

	manifest, err := f.repo.CountManifest(ctx, ref)
	require.NoError(t, err)
	require.EqualValues(t, 2, manifest.Rows)

	f.deleteAndWait(events.DeletionTableMeterUsage, scope, ref, "0")
	f.deleteAndWait(events.DeletionTableEvents, scope, ref, "0")

	survivors, err := f.repo.CountSurvivors(ctx, scope, ref, nil)
	require.NoError(t, err)
	require.Equal(t, events.Survivors{}, *survivors)

	for _, sibling := range siblings {
		require.EqualValues(t, 3, sibling.tableCount("events", "c1"))
		require.EqualValues(t, 1, sibling.tableCount("meter_usage", "c1"))
		require.EqualValues(t, 2, sibling.count(
			"SELECT count() FROM meter_usage WHERE tenant_id = ? AND environment_id = ? AND id = 'e1'", sibling.tenant, sibling.env))
	}

	require.NoError(t, f.repo.DeleteManifest(ctx, ref))
	for _, sibling := range siblings {
		require.EqualValues(t, 1, sibling.count(
			"SELECT count() FROM deleted_events_logs WHERE tenant_id = ? AND environment_id = ? AND request_id = ?",
			sibling.tenant, sibling.env, requestID))
	}
}

func TestTablesReplicated_FalseOnSingleNode(t *testing.T) {
	f := newDeletionFixture(t)

	replicated, err := f.repo.TablesReplicated(context.Background())

	require.NoError(t, err)
	require.False(t, replicated)
}
