package clickhouse

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	clickhouse_go "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

const (
	manifestSubquery = "SELECT event_id FROM deleted_events_logs WHERE tenant_id = ? AND environment_id = ? AND request_id = ?"

	deletionMarkerPrefix = "evdrun_"

	insertQuorumTimeoutMs = "60000"

	cutoffExpr = "toDateTime64(?, 3, 'UTC')"

	manifestColumns = `event_id, meter_id, tenant_id, environment_id, external_customer_id,
				event_name, source, event_timestamp, event_ingested_at,
				qty_total, unique_hash, properties, deleted_at, deleted_by, request_id`
)

// Quoted so r:events:1 never matches r:events:10.
func markerLiteral(marker string) string {
	return "'" + marker + "'"
}

func cutoffArg(cutoff time.Time) string {
	return cutoff.UTC().Format("2006-01-02 15:04:05.000")
}

func refArgs(ref events.ManifestRef) []interface{} {
	return []interface{}{ref.TenantID, ref.EnvironmentID, ref.RequestID}
}

func namedMeters(scope *events.MeterUsageQueryParams) []string {
	if len(scope.MeterIDs) > 0 {
		return scope.MeterIDs
	}
	if scope.MeterID != "" {
		return []string{scope.MeterID}
	}
	return nil
}

func hasCustomers(scope *events.MeterUsageQueryParams) bool {
	return scope.ExternalCustomerID != "" || len(scope.ExternalCustomerIDs) > 0
}

func customerParams(scope *events.MeterUsageQueryParams) *events.MeterUsageQueryParams {
	return &events.MeterUsageQueryParams{
		TenantID:            scope.TenantID,
		EnvironmentID:       scope.EnvironmentID,
		ExternalCustomerID:  scope.ExternalCustomerID,
		ExternalCustomerIDs: scope.ExternalCustomerIDs,
	}
}

func (r *EventDeletionLogRepository) requireCustomers(scope *events.MeterUsageQueryParams) error {
	if hasCustomers(scope) {
		return nil
	}
	return ierr.NewError("deletion scope names no customer").
		WithHint("A deletion must name the customers it applies to").
		Mark(ierr.ErrValidation)
}

func dbError(err error, hint string) error {
	return ierr.WithError(err).WithHint(hint).Mark(ierr.ErrDatabase)
}

func (r *EventDeletionLogRepository) foldInPredicate(scope *events.MeterUsageQueryParams) (string, []interface{}) {
	logWhere, logArgs := r.qb.BuildWhereClause(customerParams(scope))
	usageWhere, usageArgs := r.qb.BuildWhereClause(customerParams(scope))

	predicate := "(id, ingested_at) IN (SELECT event_id, event_ingested_at FROM deleted_events_logs WHERE " + logWhere
	args := logArgs
	if meters := namedMeters(scope); len(meters) > 0 {
		predicate += " AND meter_id IN (?)"
		args = append(args, meters)
	}
	// Any meter's usage row excludes it.
	predicate += ") AND id NOT IN (SELECT id FROM meter_usage WHERE " + usageWhere + ")"
	args = append(args, usageArgs...)
	return predicate, args
}

func (r *EventDeletionLogRepository) CountTargets(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
) (*events.DeletionCounts, error) {
	if err := r.requireCustomers(scope); err != nil {
		return nil, err
	}

	span := StartRepositorySpan(ctx, "event_deletion", "count_targets", map[string]interface{}{"request_id": ref.RequestID})
	defer FinishSpan(span)

	usageWhere, usageArgs := r.qb.BuildWhereClause(meterUsageParams(scope, nil))
	eventWhere, eventArgs := r.qb.BuildWhereClause(baseParams(scope, nil))
	foldIn, foldInArgs := r.foldInPredicate(scope)

	var sources []string
	var args []interface{}

	sources = append(sources, "SELECT id FROM meter_usage WHERE "+usageWhere)
	args = append(args, usageArgs...)

	if !isMeterNarrowed(scope) {
		sources = append(sources, "SELECT id FROM events WHERE "+eventWhere)
		args = append(args, eventArgs...)
	}

	sources = append(sources, "SELECT id FROM events WHERE "+eventWhere+" AND "+foldIn)
	args = append(args, eventArgs...)
	args = append(args, foldInArgs...)

	sources = append(sources, "SELECT event_id AS id FROM deleted_events_logs WHERE tenant_id = ? AND environment_id = ? AND request_id = ?")
	args = append(args, refArgs(ref)...)

	query := fmt.Sprintf("SELECT uniqExact(id) FROM (%s) SETTINGS %s", joinUnion(sources), maxMemoryUsageSetting)

	counts := &events.DeletionCounts{}
	if err := r.store.GetConn().QueryRow(ctx, query, args...).Scan(&counts.Events); err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to count the events in scope for deletion")
	}

	rowsQuery := fmt.Sprintf(`
		SELECT count() FROM meter_usage FINAL WHERE %s
		SETTINGS do_not_merge_across_partitions_select_final = 1, %s
	`, usageWhere, maxMemoryUsageSetting)
	if err := r.store.GetConn().QueryRow(ctx, rowsQuery, usageArgs...).Scan(&counts.MeterUsageRows); err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to count the meter usage in scope for deletion")
	}

	SetSpanSuccess(span)
	return counts, nil
}

func joinUnion(selects []string) string {
	query := ""
	for i, sel := range selects {
		if i > 0 {
			query += " UNION ALL "
		}
		query += sel
	}
	return query
}

func (r *EventDeletionLogRepository) CountStrandedMeters(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
) (*events.StrandedMeters, error) {
	if !isMeterNarrowed(scope) {
		return &events.StrandedMeters{}, nil
	}
	if err := r.requireCustomers(scope); err != nil {
		return nil, err
	}

	span := StartRepositorySpan(ctx, "event_deletion", "count_stranded_meters", map[string]interface{}{})
	defer FinishSpan(span)

	otherWhere, otherArgs := r.qb.BuildWhereClause(baseParams(scope, nil))
	namedWhere, namedArgs := r.qb.BuildWhereClause(meterUsageParams(scope, nil))

	args := append(otherArgs, namedMeters(scope))
	args = append(args, namedArgs...)

	query := fmt.Sprintf(`
		SELECT count(DISTINCT id) AS event_count, groupUniqArray(meter_id) AS meters_involved
		FROM meter_usage
		WHERE %s AND meter_id NOT IN (?) AND id IN (SELECT id FROM meter_usage WHERE %s)
		SETTINGS %s
	`, otherWhere, namedWhere, maxMemoryUsageSetting)

	var result events.StrandedMeters
	if err := r.store.GetConn().QueryRow(ctx, query, args...).Scan(&result.EventCount, &result.MetersInvolved); err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to check whether the deletion would strand usage on another meter")
	}

	SetSpanSuccess(span)
	return &result, nil
}

func (r *EventDeletionLogRepository) RecordManifest(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	stamp events.DeletionStamp,
) (uint64, error) {
	if err := r.requireCustomers(scope); err != nil {
		return 0, err
	}

	span := StartRepositorySpan(ctx, "event_deletion", "record_manifest", map[string]interface{}{"request_id": stamp.RequestID})
	defer FinishSpan(span)

	ref := events.ManifestRef{TenantID: scope.TenantID, EnvironmentID: scope.EnvironmentID, RequestID: stamp.RequestID}

	before, err := r.CountManifest(ctx, ref)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	if err := r.insertMeteredManifest(ctx, scope, stamp, ref); err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	if !isMeterNarrowed(scope) {
		if err := r.insertUnmeteredManifest(ctx, scope, stamp, ref); err != nil {
			SetSpanError(span, err)
			return 0, err
		}
	}

	if err := r.insertFoldInManifest(ctx, scope, stamp, ref); err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	after, err := r.CountManifest(ctx, ref)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	SetSpanSuccess(span)
	if after.Rows < before.Rows {
		return 0, nil
	}
	return after.Rows - before.Rows, nil
}

func (r *EventDeletionLogRepository) insertMeteredManifest(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	stamp events.DeletionStamp,
	ref events.ManifestRef,
) error {
	usageWhere, usageArgs := r.qb.BuildWhereClause(meterUsageParams(scope, nil))
	eventWhere, eventArgs := r.qb.BuildWhereClause(baseParams(scope, nil))

	// Dedupe ids re-ingested at new timestamps.
	query := fmt.Sprintf(`
		INSERT INTO deleted_events_logs (%s)
		SELECT m.id, m.meter_id, m.tenant_id, m.environment_id, m.external_customer_id,
			m.event_name, m.source, e.ev_timestamp, e.ev_ingested_at,
			m.qty_total, m.unique_hash, %s,
			?, ?, ?
		FROM meter_usage AS m FINAL
		LEFT JOIN (
			SELECT id AS ev_id, timestamp AS ev_timestamp, ingested_at AS ev_ingested_at
			FROM events FINAL
			WHERE %s
			ORDER BY ingested_at DESC
			LIMIT 1 BY ev_id
		) AS e ON m.id = e.ev_id
		WHERE %s AND (m.id, m.meter_id) NOT IN (%s)
		SETTINGS %s
	`, manifestColumns, propertiesExpr(stamp.SkipPayload, "m.properties"),
		eventWhere, usageWhere, manifestPairSubquery, maxMemoryUsageSetting)

	args := []interface{}{stamp.DeletedAt.UTC(), stamp.DeletedBy, stamp.RequestID}
	args = append(args, eventArgs...)
	args = append(args, usageArgs...)
	args = append(args, refArgs(ref)...)

	return r.execInsert(ctx, query, args, "Failed to record the meter usage about to be deleted", stamp.RequestID)
}

const manifestPairSubquery = "SELECT event_id, meter_id FROM deleted_events_logs WHERE tenant_id = ? AND environment_id = ? AND request_id = ?"

func (r *EventDeletionLogRepository) insertUnmeteredManifest(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	stamp events.DeletionStamp,
	ref events.ManifestRef,
) error {
	eventWhere, eventArgs := r.qb.BuildWhereClause(baseParams(scope, nil))
	usageWhere, usageArgs := r.qb.BuildWhereClause(baseParams(scope, nil))

	query := fmt.Sprintf(`
		INSERT INTO deleted_events_logs (%s)
		SELECT id, '', tenant_id, environment_id, external_customer_id,
			event_name, ifNull(source, ''), timestamp, ingested_at,
			CAST(0 AS Decimal(25, 15)), '', %s,
			?, ?, ?
		FROM events FINAL
		WHERE %s
			AND id NOT IN (SELECT id FROM meter_usage WHERE %s)
			AND (id, '') NOT IN (%s)
		ORDER BY ingested_at DESC
		LIMIT 1 BY id
		SETTINGS %s
	`, manifestColumns, propertiesExpr(stamp.SkipPayload, "ifNull(properties, '')"),
		eventWhere, usageWhere, manifestPairSubquery, maxMemoryUsageSetting)

	args := []interface{}{stamp.DeletedAt.UTC(), stamp.DeletedBy, stamp.RequestID}
	args = append(args, eventArgs...)
	args = append(args, usageArgs...)
	args = append(args, refArgs(ref)...)

	return r.execInsert(ctx, query, args, "Failed to record the events about to be deleted", stamp.RequestID)
}

func (r *EventDeletionLogRepository) insertFoldInManifest(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	stamp events.DeletionStamp,
	ref events.ManifestRef,
) error {
	eventWhere, eventArgs := r.qb.BuildWhereClause(baseParams(scope, nil))
	foldIn, foldInArgs := r.foldInPredicate(scope)

	query := fmt.Sprintf(`
		INSERT INTO deleted_events_logs (%s)
		SELECT id, '', tenant_id, environment_id, external_customer_id,
			event_name, ifNull(source, ''), timestamp, ingested_at,
			CAST(0 AS Decimal(25, 15)), '', %s,
			?, ?, ?
		FROM events FINAL
		WHERE %s AND %s AND id NOT IN (%s)
		ORDER BY ingested_at DESC
		LIMIT 1 BY id
		SETTINGS %s
	`, manifestColumns, propertiesExpr(stamp.SkipPayload, "ifNull(properties, '')"),
		eventWhere, foldIn, manifestSubquery, maxMemoryUsageSetting)

	args := []interface{}{stamp.DeletedAt.UTC(), stamp.DeletedBy, stamp.RequestID}
	args = append(args, eventArgs...)
	args = append(args, foldInArgs...)
	args = append(args, refArgs(ref)...)

	return r.execInsert(ctx, query, args, "Failed to record the earlier leftovers about to be deleted", stamp.RequestID)
}

func (r *EventDeletionLogRepository) execInsert(ctx context.Context, query string, args []interface{}, hint, requestID string) error {
	topology, err := r.TableReplication(ctx, events.DeletedEventsLogsTable)
	if err != nil {
		return err
	}

	execCtx := ctx
	if topology.Replicated && topology.Replicas > 1 {
		// Every replica must hold the manifest before deleting.
		execCtx = clickhouse_go.Context(ctx, clickhouse_go.WithSettings(clickhouse_go.Settings{
			"insert_quorum":          strconv.FormatUint(topology.Replicas, 10),
			"insert_quorum_parallel": "0",
			"insert_quorum_timeout":  insertQuorumTimeoutMs,
		}))
	}
	if err := r.store.GetConn().Exec(execCtx, query, args...); err != nil {
		return ierr.WithError(err).
			WithHint(hint).
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

func (r *EventDeletionLogRepository) TableReplication(ctx context.Context, table string) (events.TableReplication, error) {
	engineQuery := "SELECT engine FROM system.tables WHERE database = currentDatabase() AND name = ? SETTINGS " + maxMemoryUsageSetting

	var engine string
	if err := r.store.GetConn().QueryRow(ctx, engineQuery, table).Scan(&engine); err != nil {
		return events.TableReplication{}, dbError(err, "Failed to read the table engine")
	}

	if !strings.HasPrefix(engine, "Replicated") {
		return events.TableReplication{}, nil
	}

	replicasQuery := "SELECT total_replicas FROM system.replicas WHERE database = currentDatabase() AND table = ? SETTINGS " + maxMemoryUsageSetting

	var replicas uint32
	if err := r.store.GetConn().QueryRow(ctx, replicasQuery, table).Scan(&replicas); err != nil {
		return events.TableReplication{}, dbError(err, "Failed to read the table replica count")
	}

	return events.TableReplication{Replicated: true, Replicas: uint64(replicas)}, nil
}

func (r *EventDeletionLogRepository) CountManifest(ctx context.Context, ref events.ManifestRef) (events.ManifestCounts, error) {
	query := fmt.Sprintf(`
		SELECT uniqExact((event_id, meter_id)), uniqExact(event_id)
		FROM deleted_events_logs
		WHERE tenant_id = ? AND environment_id = ? AND request_id = ?
		SETTINGS %s
	`, maxMemoryUsageSetting)

	var counts events.ManifestCounts
	if err := r.store.GetConn().QueryRow(ctx, query, refArgs(ref)...).Scan(&counts.Rows, &counts.Events); err != nil {
		return events.ManifestCounts{}, dbError(err, "Failed to count the recorded manifest")
	}
	return counts, nil
}

func (r *EventDeletionLogRepository) DeleteManifest(ctx context.Context, ref events.ManifestRef) error {
	query := "ALTER TABLE deleted_events_logs DELETE WHERE tenant_id = ? AND environment_id = ? AND request_id = ? SETTINGS mutations_sync = 2, " + maxMemoryUsageSetting
	if err := r.store.GetConn().Exec(ctx, query, refArgs(ref)...); err != nil {
		return dbError(err, "Failed to delete the recorded manifest")
	}
	return nil
}

func (r *EventDeletionLogRepository) ManifestIDsAfter(
	ctx context.Context,
	ref events.ManifestRef,
	after string,
	limit int,
) ([]string, error) {
	query := fmt.Sprintf(`
		SELECT DISTINCT event_id FROM deleted_events_logs
		WHERE tenant_id = ? AND environment_id = ? AND request_id = ? AND event_id > ?
		ORDER BY event_id
		LIMIT ?
		SETTINGS %s
	`, maxMemoryUsageSetting)

	args := append(refArgs(ref), after, limit)

	rows, err := r.store.GetConn().Query(ctx, query, args...)
	if err != nil {
		return nil, dbError(err, "Failed to page the recorded manifest ids")
	}
	defer rows.Close()

	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, dbError(err, "Failed to read a recorded manifest id")
		}
		ids = append(ids, id)
	}

	if err := rows.Err(); err != nil {
		return nil, dbError(err, "Failed to page the recorded manifest ids")
	}

	return ids, nil
}

func (r *EventDeletionLogRepository) SubmitDelete(
	ctx context.Context,
	table events.DeletionTable,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	marker string,
) error {
	if err := r.requireCustomers(scope); err != nil {
		return err
	}

	var where, membership string
	var args []interface{}
	switch table {
	case events.DeletionTableMeterUsage:
		where, args = r.qb.BuildWhereClause(meterUsageParams(scope, nil))
		membership = "(id, meter_id) IN (" + manifestPairSubquery + ")"
	case events.DeletionTableEvents:
		where, args = r.qb.BuildWhereClause(baseParams(scope, nil))
		membership = "id IN (" + manifestSubquery + ")"
	default:
		return ierr.NewError("unknown deletion table").Mark(ierr.ErrValidation)
	}

	// Marker is matched in system.mutations.
	query := fmt.Sprintf(`
		ALTER TABLE %s DELETE WHERE %s AND %s AND ? != ''
		SETTINGS mutations_sync = 0, allow_nondeterministic_mutations = 1, %s
	`, table, where, membership, maxMemoryUsageSetting)
	args = append(args, refArgs(ref)...)
	args = append(args, marker)

	execCtx := clickhouse_go.Context(ctx, clickhouse_go.WithSettings(clickhouse_go.Settings{
		"max_query_size": maxMutationQuerySize,
	}))
	if err := r.store.GetConn().Exec(execCtx, query, args...); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to submit the delete mutation").
			WithReportableDetails(map[string]interface{}{"request_id": ref.RequestID, "table": string(table)}).
			Mark(ierr.ErrDatabase)
	}

	r.logger.Info(ctx, "submitted delete mutation", "table", string(table), "request_id", ref.RequestID)
	return nil
}

func (r *EventDeletionLogRepository) GetMutationStatus(
	ctx context.Context,
	table events.DeletionTable,
	marker string,
) (*events.MutationStatus, error) {
	query := `
		SELECT count() AS total,
			countIf(is_done) AS done,
			countIf(NOT is_done AND latest_fail_reason != '') AS failing
		FROM system.mutations
		WHERE database = currentDatabase() AND table = ? AND is_killed = 0 AND position(command, ?) > 0
		SETTINGS ` + maxMemoryUsageSetting + `
	`

	var total, done, failing uint64
	if err := r.store.GetConn().QueryRow(ctx, query, string(table), markerLiteral(marker)).Scan(&total, &done, &failing); err != nil {
		return nil, dbError(err, "Failed to read the delete mutation status")
	}

	switch {
	case total == 0:
		return &events.MutationStatus{State: events.MutationAbsent}, nil
	case done == total:
		applied, err := r.appliedOnAllReplicas(ctx, table, marker)
		if err != nil {
			return nil, err
		}
		if !applied {
			return &events.MutationStatus{State: events.MutationRunning}, nil
		}
		return &events.MutationStatus{State: events.MutationDone}, nil
	case failing > 0:
		return &events.MutationStatus{State: events.MutationFailing}, nil
	default:
		return &events.MutationStatus{State: events.MutationRunning}, nil
	}
}

func (r *EventDeletionLogRepository) KillMutation(ctx context.Context, table events.DeletionTable, marker string) error {
	query := "KILL MUTATION WHERE database = currentDatabase() AND table = ? AND position(command, ?) > 0"
	execCtx := clickhouse_go.Context(ctx, clickhouse_go.WithSettings(clickhouse_go.Settings{
		"max_memory_usage": maxMemoryUsageValue,
	}))
	if err := r.store.GetConn().Exec(execCtx, query, string(table), markerLiteral(marker)); err != nil {
		return dbError(err, "Failed to cancel the delete mutation")
	}
	return nil
}

func (r *EventDeletionLogRepository) OtherDeletionRunning(ctx context.Context, table events.DeletionTable, marker string) (bool, error) {
	query := `
		SELECT count() FROM system.mutations
		WHERE database = currentDatabase() AND table = ? AND NOT is_done AND is_killed = 0
			AND position(command, ?) > 0 AND position(command, ?) = 0
		SETTINGS ` + maxMemoryUsageSetting + `
	`

	var count uint64
	if err := r.store.GetConn().QueryRow(ctx, query, string(table), deletionMarkerPrefix, markerLiteral(marker)).Scan(&count); err != nil {
		return false, dbError(err, "Failed to look for other running deletions")
	}
	return count > 0, nil
}

// Every replica applied the marked mutation.
func (r *EventDeletionLogRepository) appliedOnAllReplicas(ctx context.Context, table events.DeletionTable, marker string) (bool, error) {
	pathQuery := `
		SELECT zookeeper_path FROM system.replicas
		WHERE database = currentDatabase() AND table = ?
		SETTINGS ` + maxMemoryUsageSetting + `
	`

	var paths []string
	rows, err := r.store.GetConn().Query(ctx, pathQuery, string(table))
	if err != nil {
		return false, dbError(err, "Failed to read the table replication path")
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return false, dbError(err, "Failed to read the table replication path")
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return false, dbError(err, "Failed to read the table replication path")
	}
	if len(paths) == 0 {
		return true, nil
	}

	idQuery := `
		SELECT max(mutation_id) FROM system.mutations
		WHERE database = currentDatabase() AND table = ? AND is_killed = 0 AND position(command, ?) > 0
		SETTINGS ` + maxMemoryUsageSetting + `
	`

	var mutationID string
	if err := r.store.GetConn().QueryRow(ctx, idQuery, string(table), markerLiteral(marker)).Scan(&mutationID); err != nil {
		return false, dbError(err, "Failed to read the delete mutation id")
	}

	replicasPath := paths[0] + "/replicas"
	pointerQuery := `
		SELECT count(), countIf(value >= ?) FROM system.zookeeper
		WHERE path IN (SELECT ? || '/' || name FROM system.zookeeper WHERE path = ?) AND name = 'mutation_pointer'
		SETTINGS ` + maxMemoryUsageSetting + `
	`

	var replicas, applied uint64
	if err := r.store.GetConn().QueryRow(ctx, pointerQuery, mutationID, replicasPath, replicasPath).Scan(&replicas, &applied); err != nil {
		return false, dbError(err, "Failed to read the replica mutation progress")
	}
	return replicas > 0 && applied == replicas, nil
}

func (r *EventDeletionLogRepository) CountSurvivors(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	ingestedAfter *time.Time,
) (*events.Survivors, error) {
	if err := r.requireCustomers(scope); err != nil {
		return nil, err
	}

	span := StartRepositorySpan(ctx, "event_deletion", "count_survivors", map[string]interface{}{"request_id": ref.RequestID})
	defer FinishSpan(span)

	usageWhere, usageArgs := r.qb.BuildWhereClause(meterUsageParams(scope, nil))
	eventWhere, eventArgs := r.qb.BuildWhereClause(baseParams(scope, nil))

	survivors := &events.Survivors{}
	var err error

	survivors.ManifestMeterUsage, err = r.survivorCount(ctx, "meter_usage", "(id, meter_id)", usageWhere, usageArgs, ref, false, ingestedAfter)
	if err == nil {
		survivors.ScopeMeterUsage, err = r.survivorCount(ctx, "meter_usage", "(id, meter_id)", usageWhere, usageArgs, ref, true, ingestedAfter)
	}
	if err == nil {
		survivors.ManifestEvents, err = r.survivorCount(ctx, "events", "id", eventWhere, eventArgs, ref, false, ingestedAfter)
	}
	if err == nil && !isMeterNarrowed(scope) {
		survivors.ScopeEvents, err = r.survivorCount(ctx, "events", "id", eventWhere, eventArgs, ref, true, ingestedAfter)
	}
	if err == nil && ingestedAfter != nil {
		survivors.Reingested, err = r.reingestedCount(ctx, scope, usageWhere, usageArgs, eventWhere, eventArgs, ref, *ingestedAfter)
	}
	if err != nil {
		SetSpanError(span, err)
		return nil, dbError(err, "Failed to count what the deletion left behind")
	}

	SetSpanSuccess(span)
	return survivors, nil
}

func (r *EventDeletionLogRepository) survivorCount(
	ctx context.Context,
	table, key, where string,
	whereArgs []interface{},
	ref events.ManifestRef,
	outsideManifest bool,
	ingestedAfter *time.Time,
) (uint64, error) {
	args := append([]interface{}{}, whereArgs...)

	condition := where
	if ingestedAfter != nil {
		condition += " AND ingested_at <= " + cutoffExpr
		args = append(args, cutoffArg(*ingestedAfter))
	}
	membership := "IN"
	if outsideManifest {
		membership = "NOT IN"
	}
	manifest := manifestSubquery
	if table == "meter_usage" {
		manifest = manifestPairSubquery
	}
	condition += fmt.Sprintf(" AND %s %s (%s)", key, membership, manifest)
	args = append(args, refArgs(ref)...)

	query := fmt.Sprintf(`
		SELECT uniqExact(%s) FROM %s WHERE %s
		SETTINGS %s
	`, key, table, condition, maxMemoryUsageSetting)

	var count uint64
	if err := r.store.GetConn().QueryRow(ctx, query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (r *EventDeletionLogRepository) reingestedCount(
	ctx context.Context,
	scope *events.MeterUsageQueryParams,
	usageWhere string, usageArgs []interface{},
	eventWhere string, eventArgs []interface{},
	ref events.ManifestRef,
	cutoff time.Time,
) (uint64, error) {
	eventCondition := eventWhere + " AND ingested_at > " + cutoffExpr
	args := append([]interface{}{}, usageArgs...)
	args = append(args, cutoffArg(cutoff))
	args = append(args, eventArgs...)
	args = append(args, cutoffArg(cutoff))

	if isMeterNarrowed(scope) {
		eventCondition += fmt.Sprintf(" AND id IN (%s)", manifestSubquery)
		args = append(args, refArgs(ref)...)
	}

	query := fmt.Sprintf(`
		SELECT uniqExact(id) FROM (
			SELECT id FROM meter_usage WHERE %s AND ingested_at > %s
			UNION ALL
			SELECT id FROM events WHERE %s
		)
		SETTINGS %s
	`, usageWhere, cutoffExpr, eventCondition, maxMemoryUsageSetting)

	var count uint64
	if err := r.store.GetConn().QueryRow(ctx, query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}
