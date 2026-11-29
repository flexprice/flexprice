package clickhouse

import (
	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
)

const (
	// maxMutationQuerySize fits the inline id list a delete carries. Set on the
	// connection: the parser reads the limit before any SETTINGS clause.
	maxMutationQuerySize = 1 << 30
)

// EventDeletionLogRepository hard-deletes events and their meter usage, recording
// every deleted event first.
type EventDeletionLogRepository struct {
	store    *clickhouse.ClickHouseStore
	logger   *logger.Logger
	qb       *MeterUsageQueryBuilder
	cluster  string
	database string
}

func NewEventDeletionLogRepository(store *clickhouse.ClickHouseStore, log *logger.Logger, cfg config.ClickHouseConfig) events.DeletedEventsLogRepository {
	return &EventDeletionLogRepository{
		store:    store,
		logger:   log,
		qb:       NewMeterUsageQueryBuilder(),
		cluster:  cfg.Cluster,
		database: cfg.Database,
	}
}

// meterUsageParams is the meter_usage clause; ids replace scope.IDs.
func meterUsageParams(scope *events.MeterUsageQueryParams, ids []string) *events.MeterUsageQueryParams {
	narrowed := *scope
	if len(ids) > 0 {
		narrowed.IDs = ids
	}
	return &narrowed
}

// baseParams drops the meter filter. It is the only form the events table can be
// queried with, since events has no meter column.
func baseParams(scope *events.MeterUsageQueryParams, ids []string) *events.MeterUsageQueryParams {
	params := meterUsageParams(scope, ids)
	params.MeterIDs = nil
	params.MeterID = ""
	return params
}

// isMeterNarrowed reports whether the request named features.
func isMeterNarrowed(scope *events.MeterUsageQueryParams) bool {
	return len(scope.MeterIDs) > 0 || scope.MeterID != ""
}

// propertiesExpr writes ” when the request set skip_payload.
func propertiesExpr(skipPayload bool, column string) string {
	if skipPayload {
		return "''"
	}
	return column
}
