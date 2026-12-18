package clickhouse

import (
	"context"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/flexprice/flexprice/internal/clickhouse"
	domainsb "github.com/flexprice/flexprice/internal/domain/selfbilling"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
)

// selfBillingEventCountQuery counts events for the selected tenants.
// Hours are pinned to UTC. Events ingested over 30 days late go uncounted.
const selfBillingEventCountQuery = `
SELECT
	tenant_id,
	environment_id,
	toStartOfHour(ingested_at, 'UTC') AS hour,
	uniqExact(id) AS cnt
FROM events
WHERE ingested_at >= {start:DateTime64(3, 'UTC')} AND ingested_at < {end:DateTime64(3, 'UTC')}
	AND timestamp >= ingested_at - INTERVAL 30 DAY
	AND timestamp >= {earliest:DateTime64(3, 'UTC')}
	AND tenant_id IN {tenants:Array(String)}
GROUP BY tenant_id, environment_id, hour
SETTINGS ` + maxMemoryUsageSetting

// Implied by the per-row bound; enables partition pruning.
const selfBillingLateEventHorizon = 30 * 24 * time.Hour

type selfBillingRepository struct {
	store  *clickhouse.ClickHouseStore
	logger *logger.Logger
}

func NewSelfBillingRepository(store *clickhouse.ClickHouseStore, logger *logger.Logger) domainsb.ClickHouseRepository {
	return &selfBillingRepository{
		store:  store,
		logger: logger,
	}
}

func (r *selfBillingRepository) CountEventsByTenantHour(ctx context.Context, from, to time.Time, tenantIDs []string) ([]*domainsb.TenantHourEvents, error) {
	if len(tenantIDs) == 0 {
		return nil, nil
	}

	// Native parameters keep large tenant lists out of the SQL text and below max_query_size.
	rows, err := r.store.GetConn().Query(ctx, selfBillingEventCountQuery,
		ch.Named("start", from.UTC()),
		ch.Named("end", to.UTC()),
		ch.Named("earliest", from.UTC().Add(-selfBillingLateEventHorizon)),
		ch.Named("tenants", tenantIDs),
	)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to count events for self-billing").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var out []*domainsb.TenantHourEvents
	for rows.Next() {
		row := &domainsb.TenantHourEvents{}
		if err := rows.Scan(&row.TenantID, &row.EnvironmentID, &row.Hour, &row.Count); err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to read self-billing event counts").
				Mark(ierr.ErrDatabase)
		}
		row.Hour = row.Hour.UTC()
		out = append(out, row)
	}

	if err := rows.Err(); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to read self-billing event counts").
			Mark(ierr.ErrDatabase)
	}
	return out, nil
}
