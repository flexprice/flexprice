package sources

import (
	"context"
	"crypto/tls"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
)

const clickHouseMaxMemoryUsage uint64 = 96636764160 // 90 GB per repository invariant

var validCHDatabaseRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// ClickHouseSource executes strictly read-only, partition-bounded queries against
// ClickHouse's meter_usage table.
type ClickHouseSource struct {
	conn driver.Conn
}

func buildClickHouseOptions(cfg config.ClickHouseSourceConfig) (*clickhouse.Options, error) {
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		return nil, ErrClickHouseNotConfigured
	}
	db := strings.TrimSpace(cfg.Database)
	if db != "" && !validCHDatabaseRe.MatchString(db) {
		return nil, fmt.Errorf("sources/clickhouse: invalid database name %q", db)
	}

	maxExec := cfg.MaxExecutionSeconds
	if maxExec < 1 {
		maxExec = 10
	}
	settings := clickhouse.Settings{
		"max_execution_time": maxExec,
		"max_memory_usage":   clickHouseMaxMemoryUsage,
		"readonly":           1,
	}
	if cfg.MaxRowsToRead > 0 {
		settings["max_rows_to_read"] = cfg.MaxRowsToRead
	}

	opts := &clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{
			Database: db,
			Username: cfg.Username,
			Password: cfg.Password,
		},
		Settings:        settings,
		DialTimeout:     5 * time.Second,
		MaxOpenConns:    2,
		MaxIdleConns:    1,
		ConnMaxLifetime: 5 * time.Minute,
	}
	// Default to TLS (fail-closed) unless the operator explicitly opts into plaintext
	// via sources.clickhouse.tls: false (e.g. local or in-cluster ClusterIP ClickHouse).
	useTLS := true
	if cfg.TLS != nil {
		useTLS = *cfg.TLS
	}
	if useTLS {
		opts.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return opts, nil
}

// OpenClickHouse opens a read-only native ClickHouse connection.
func OpenClickHouse(cfg config.ClickHouseSourceConfig) (*ClickHouseSource, error) {
	opts, err := buildClickHouseOptions(cfg)
	if err != nil {
		return nil, err
	}

	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("sources/clickhouse: open: %w", err)
	}
	return &ClickHouseSource{conn: conn}, nil
}

// Ping verifies ClickHouse connectivity.
func (c *ClickHouseSource) Ping(ctx context.Context) error {
	if c == nil || c.conn == nil {
		return nil
	}
	if err := c.conn.Ping(ctx); err != nil {
		return fmt.Errorf("sources/clickhouse: ping: %w", err)
	}
	return nil
}

// Close closes the ClickHouse connection.
func (c *ClickHouseSource) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// ListActiveUsageCustomers queries meter_usage with a partition-safe timestamp
// lower bound (toStartOfDay(from) - 1 DAY) and exact ingested_at window, returning
// activity strictly matching the provided (tenant_id, environment_id) pairs.
func (c *ClickHouseSource) ListActiveUsageCustomers(
	ctx context.Context,
	envs []TenantEnv,
	from, to time.Time,
	limit int,
) ([]UsageActivity, error) {
	if len(envs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 1000
	}

	allowed := make(map[TenantEnv]struct{}, len(envs))
	tenantSet := make(map[string]struct{}, len(envs))
	envSet := make(map[string]struct{}, len(envs))
	tenants := make([]string, 0, len(envs))
	envIDs := make([]string, 0, len(envs))
	for _, e := range envs {
		allowed[e] = struct{}{}
		if _, ok := tenantSet[e.TenantID]; !ok {
			tenantSet[e.TenantID] = struct{}{}
			tenants = append(tenants, e.TenantID)
		}
		if _, ok := envSet[e.EnvironmentID]; !ok {
			envSet[e.EnvironmentID] = struct{}{}
			envIDs = append(envIDs, e.EnvironmentID)
		}
	}

	rows, err := c.conn.Query(ctx, `
		SELECT
			tenant_id,
			environment_id,
			external_customer_id,
			min(ingested_at) AS min_ingested_at,
			max(ingested_at) AS max_ingested_at,
			count() AS event_count
		FROM meter_usage
		WHERE tenant_id IN ?
		  AND environment_id IN ?
		  AND timestamp >= toStartOfDay(toDateTime(?) - INTERVAL 1 DAY)
		  AND ingested_at >= fromUnixTimestamp64Milli(?, 'UTC')
		  AND ingested_at <= fromUnixTimestamp64Milli(?, 'UTC')
		GROUP BY tenant_id, environment_id, external_customer_id
		ORDER BY max_ingested_at DESC
		LIMIT ?
	`, tenants, envIDs, from.UTC(), ceilUnixMilli(from), to.UTC().UnixMilli(), limit+1)
	if err != nil {
		return nil, fmt.Errorf("sources/clickhouse: query meter_usage: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		out     []UsageActivity
		scanned int
	)
	for rows.Next() {
		scanned++
		if scanned > limit {
			return nil, fmt.Errorf("sources/clickhouse: list active usage customers truncated at limit %d; increase max_batch_size or narrow window", limit)
		}
		var act UsageActivity
		if err := rows.Scan(
			&act.TenantID,
			&act.EnvironmentID,
			&act.ExternalCustomerID,
			&act.MinIngestedAt,
			&act.MaxIngestedAt,
			&act.EventCount,
		); err != nil {
			return nil, fmt.Errorf("sources/clickhouse: scan meter_usage: %w", err)
		}
		if _, ok := allowed[TenantEnv{TenantID: act.TenantID, EnvironmentID: act.EnvironmentID}]; !ok {
			continue
		}
		act.MinIngestedAt = act.MinIngestedAt.UTC()
		act.MaxIngestedAt = act.MaxIngestedAt.UTC()
		out = append(out, act)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sources/clickhouse: iterate meter_usage: %w", err)
	}
	return out, nil
}

func ceilUnixMilli(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}
	return ms
}
