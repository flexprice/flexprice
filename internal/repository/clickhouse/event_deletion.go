package clickhouse

import (
	"github.com/flexprice/flexprice/internal/clickhouse"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/logger"
)

const (
	maxMutationQuerySize = 1 << 30
)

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

func meterUsageParams(scope *events.MeterUsageQueryParams, ids []string) *events.MeterUsageQueryParams {
	narrowed := *scope
	if len(ids) > 0 {
		narrowed.IDs = ids
	}
	return &narrowed
}

func baseParams(scope *events.MeterUsageQueryParams, ids []string) *events.MeterUsageQueryParams {
	params := meterUsageParams(scope, ids)
	params.MeterIDs = nil
	params.MeterID = ""
	return params
}

func isMeterNarrowed(scope *events.MeterUsageQueryParams) bool {
	return len(scope.MeterIDs) > 0 || scope.MeterID != ""
}

func propertiesExpr(skipPayload bool, column string) string {
	if skipPayload {
		return "''"
	}
	return column
}
