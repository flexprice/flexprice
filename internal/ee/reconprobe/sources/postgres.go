package sources

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

const (
	settingKeyWalletBalanceAlertConfig = "wallet_balance_alert_config"
	settingKeyUsageAlertConfig         = "usage_alert_config"
)

// PostgresSource executes strictly read-only, statement-timeout-bounded queries
// against the Flexprice Postgres database (or read replica).
type PostgresSource struct {
	db               *sql.DB
	statementTimeout time.Duration
}

// OpenPostgres opens a read-only connection pool to Flexprice Postgres.
func OpenPostgres(cfg config.PostgresSourceConfig) (*PostgresSource, error) {
	db, err := sql.Open("postgres", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("sources/postgres: open: %w", err)
	}

	maxOpen := cfg.MaxOpenConns
	if maxOpen < 1 {
		maxOpen = 4
	}
	maxIdle := 2
	if maxOpen < maxIdle {
		maxIdle = maxOpen
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(5 * time.Minute)

	return &PostgresSource{
		db:               db,
		statementTimeout: cfg.StatementTimeout,
	}, nil
}

// Ping verifies read-only connectivity to Flexprice Postgres.
func (p *PostgresSource) Ping(ctx context.Context) error {
	return p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
			return fmt.Errorf("sources/postgres: ping: %w", err)
		}
		return nil
	})
}

// Close releases the underlying Postgres connection pool.
func (p *PostgresSource) Close() error {
	if p == nil || p.db == nil {
		return nil
	}
	return p.db.Close()
}

func (p *PostgresSource) withReadOnlyTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("sources/postgres: begin ro tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if p.statementTimeout > 0 {
		timeoutMs := p.statementTimeout.Milliseconds()
		if timeoutMs < 1 {
			timeoutMs = 1
		}
		var applied string
		if err := tx.QueryRowContext(
			ctx,
			`SELECT set_config('statement_timeout', $1, true)`,
			strconv.FormatInt(timeoutMs, 10)+"ms",
		).Scan(&applied); err != nil {
			return fmt.Errorf("sources/postgres: set statement_timeout: %w", err)
		}
	}

	return fn(tx)
}

// ListEnvAlertConfigs returns all (tenant_id, environment_id) configurations from
// published settings ('wallet_balance_alert_config', 'usage_alert_config') plus any
// (tenant_id, environment_id) having at least one active published wallet with
// non-empty alert_settings, filtered by scope.AllowsTenant.
func (p *PostgresSource) ListEnvAlertConfigs(ctx context.Context, scope Scope) ([]EnvAlertConfig, error) {
	byEnv := make(map[TenantEnv]*EnvAlertConfig)
	ensure := func(tenantID, envID string) *EnvAlertConfig {
		key := TenantEnv{TenantID: tenantID, EnvironmentID: envID}
		if existing, ok := byEnv[key]; ok {
			return existing
		}
		cfg := &EnvAlertConfig{TenantID: tenantID, EnvironmentID: envID}
		byEnv[key] = cfg
		return cfg
	}

	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT tenant_id, environment_id, key, value
			FROM settings
			WHERE status = 'published'
			  AND key IN ($1, $2)
			ORDER BY tenant_id, environment_id, key
		`, settingKeyWalletBalanceAlertConfig, settingKeyUsageAlertConfig)
		if err != nil {
			return fmt.Errorf("sources/postgres: query settings: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				tenantID string
				envID    string
				key      string
				rawVal   []byte
			)
			if err := rows.Scan(&tenantID, &envID, &key, &rawVal); err != nil {
				return fmt.Errorf("sources/postgres: scan settings: %w", err)
			}
			if !scope.AllowsTenant(tenantID) {
				continue
			}
			entry := ensure(tenantID, envID)
			switch key {
			case settingKeyWalletBalanceAlertConfig:
				parsed, err := decodeAlertSettings(rawVal)
				if err != nil {
					return fmt.Errorf("sources/postgres: decode wallet_balance_alert_config for %s/%s: %w", tenantID, envID, err)
				}
				entry.WalletAlert = parsed
			case settingKeyUsageAlertConfig:
				parsed, err := decodeUsageAlertConfig(rawVal)
				if err != nil {
					return fmt.Errorf("sources/postgres: decode usage_alert_config for %s/%s: %w", tenantID, envID, err)
				}
				entry.UsageAlert = parsed
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate settings: %w", err)
		}

		walletEnvRows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT tenant_id, environment_id
			FROM wallets
			WHERE status = 'published'
			  AND wallet_status = 'active'
			  AND alert_settings IS NOT NULL
			  AND alert_settings::text NOT IN ('null', '{}')
		`)
		if err != nil {
			return fmt.Errorf("sources/postgres: query wallet alert envs: %w", err)
		}
		defer func() { _ = walletEnvRows.Close() }()

		for walletEnvRows.Next() {
			var tenantID, envID string
			if err := walletEnvRows.Scan(&tenantID, &envID); err != nil {
				return fmt.Errorf("sources/postgres: scan wallet alert envs: %w", err)
			}
			if !scope.AllowsTenant(tenantID) {
				continue
			}
			ensure(tenantID, envID)
		}
		if err := walletEnvRows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate wallet alert envs: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]EnvAlertConfig, 0, len(byEnv))
	for _, entry := range byEnv {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		return out[i].EnvironmentID < out[j].EnvironmentID
	})
	return out, nil
}

// ListDebitedWallets returns active published wallets in envs that had a completed
// debit transaction in [from, to] OR whose id is listed in extraWalletIDs.
func (p *PostgresSource) ListDebitedWallets(
	ctx context.Context,
	envs []TenantEnv,
	from, to time.Time,
	extraWalletIDs []string,
	limit int,
) ([]WalletRecord, error) {
	if len(envs) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 1000
	}

	tenants, envIDs := splitTenantEnvs(envs)
	extraIDs := nonNilStrings(extraWalletIDs)

	var out []WalletRecord
	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH target_envs AS (
				SELECT tenant_id, environment_id
				FROM unnest($1::text[], $2::text[]) AS e(tenant_id, environment_id)
			),
			debited AS (
				SELECT wt.tenant_id, wt.environment_id, wt.wallet_id, MAX(wt.created_at) AS last_debit_at
				FROM wallet_transactions wt
				INNER JOIN target_envs e
					ON wt.tenant_id = e.tenant_id
				   AND wt.environment_id = e.environment_id
				WHERE wt.type = 'debit'
				  AND wt.transaction_status = 'completed'
				  AND wt.created_at >= $3
				  AND wt.created_at <= $4
				GROUP BY wt.tenant_id, wt.environment_id, wt.wallet_id
			),
			discovered AS (
				SELECT
					w.id,
					w.tenant_id,
					w.environment_id,
					w.customer_id,
					w.currency,
					w.wallet_type,
					w.wallet_status,
					w.balance,
					w.credit_balance,
					w.alert_settings,
					COALESCE(w.alert_state, '') AS alert_state,
					w.updated_at,
					d.last_debit_at
				FROM wallets w
				INNER JOIN target_envs e
					ON w.tenant_id = e.tenant_id
				   AND w.environment_id = e.environment_id
				INNER JOIN debited d
					ON d.tenant_id = w.tenant_id
				   AND d.environment_id = w.environment_id
				   AND d.wallet_id = w.id
				WHERE w.status = 'published'
				  AND w.wallet_status = 'active'
				ORDER BY d.last_debit_at DESC
				LIMIT $6
			)
			SELECT id, tenant_id, environment_id, customer_id, currency, wallet_type,
			       wallet_status, balance, credit_balance, alert_settings, alert_state,
			       updated_at, last_debit_at, TRUE AS from_discovery
			FROM discovered
			UNION ALL
			SELECT
				w.id,
				w.tenant_id,
				w.environment_id,
				w.customer_id,
				w.currency,
				w.wallet_type,
				w.wallet_status,
				w.balance,
				w.credit_balance,
				w.alert_settings,
				COALESCE(w.alert_state, '') AS alert_state,
				w.updated_at,
				NULL::timestamptz AS last_debit_at,
				FALSE AS from_discovery
			FROM wallets w
			INNER JOIN target_envs e
				ON w.tenant_id = e.tenant_id
			   AND w.environment_id = e.environment_id
			WHERE w.status = 'published'
			  AND w.wallet_status = 'active'
			  AND cardinality($5::text[]) > 0
			  AND w.id = ANY($5::text[])
			  AND w.id NOT IN (SELECT id FROM discovered)
		`, pq.Array(tenants), pq.Array(envIDs), from.UTC(), to.UTC(), pq.Array(extraIDs), limit+1)
		if err != nil {
			return fmt.Errorf("sources/postgres: query debited wallets: %w", err)
		}
		defer func() { _ = rows.Close() }()

		discoveredCount := 0
		for rows.Next() {
			var (
				rec           WalletRecord
				rawSettings   []byte
				lastDebitNull sql.NullTime
				fromDiscovery bool
			)
			if err := rows.Scan(
				&rec.ID,
				&rec.TenantID,
				&rec.EnvironmentID,
				&rec.CustomerID,
				&rec.Currency,
				&rec.WalletType,
				&rec.WalletStatus,
				&rec.Balance,
				&rec.CreditBalance,
				&rawSettings,
				&rec.AlertState,
				&rec.UpdatedAt,
				&lastDebitNull,
				&fromDiscovery,
			); err != nil {
				return fmt.Errorf("sources/postgres: scan debited wallet: %w", err)
			}
			if fromDiscovery {
				discoveredCount++
				if discoveredCount > limit {
					return fmt.Errorf("sources/postgres: list debited wallets truncated at limit %d; increase max_batch_size or narrow window", limit)
				}
			}
			parsed, err := decodeAlertSettings(rawSettings)
			if err != nil {
				return fmt.Errorf("sources/postgres: decode wallet %s alert_settings: %w", rec.ID, err)
			}
			rec.AlertSettings = parsed
			rec.UpdatedAt = rec.UpdatedAt.UTC()
			if lastDebitNull.Valid {
				t := lastDebitNull.Time.UTC()
				rec.LastDebitAt = &t
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate debited wallets: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetLatestAlertLogs returns the latest wallet alert_logs row per entity_id for alertType.
func (p *PostgresSource) GetLatestAlertLogs(
	ctx context.Context,
	envs []TenantEnv,
	entityIDs []string,
	alertType string,
) (map[string]AlertLogRecord, error) {
	out := make(map[string]AlertLogRecord)
	if len(envs) == 0 || len(entityIDs) == 0 {
		return out, nil
	}

	tenants, envIDs := splitTenantEnvs(envs)
	ids := dedupStrings(entityIDs)

	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT ON (a.tenant_id, a.environment_id, a.entity_id)
				a.id,
				a.tenant_id,
				a.environment_id,
				a.entity_type,
				a.entity_id,
				COALESCE(a.customer_id, ''),
				a.alert_type,
				a.alert_status,
				a.alert_info,
				a.created_at
			FROM alert_logs a
			INNER JOIN unnest($1::text[], $2::text[]) AS e(tenant_id, environment_id)
				ON a.tenant_id = e.tenant_id
			   AND a.environment_id = e.environment_id
			WHERE a.entity_type = 'wallet'
			  AND a.entity_id = ANY($3::text[])
			  AND a.alert_type = $4
			ORDER BY a.tenant_id, a.environment_id, a.entity_id, a.created_at DESC
		`, pq.Array(tenants), pq.Array(envIDs), pq.Array(ids), alertType)
		if err != nil {
			return fmt.Errorf("sources/postgres: query latest alert logs: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			rec, err := scanAlertLogRow(rows)
			if err != nil {
				return fmt.Errorf("sources/postgres: scan latest alert log: %w", err)
			}
			out[rec.EntityID] = rec
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate latest alert logs: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListAlertLogs returns wallet alert_logs rows in [from, to] or listed in
// extraAlertLogIDs, filtered by scope.
func (p *PostgresSource) ListAlertLogs(
	ctx context.Context,
	scope Scope,
	from, to time.Time,
	extraAlertLogIDs []string,
	limit int,
) ([]AlertLogRecord, error) {
	if limit <= 0 {
		limit = 1000
	}

	extraIDs := nonNilStrings(extraAlertLogIDs)
	allowlist := nonNilStrings(scope.TenantAllowlist)
	excludelist := nonNilStrings(scope.TenantExcludelist)

	var out []AlertLogRecord
	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT
				id,
				tenant_id,
				environment_id,
				entity_type,
				entity_id,
				COALESCE(customer_id, ''),
				alert_type,
				alert_status,
				alert_info,
				created_at
			FROM alert_logs
			WHERE entity_type = 'wallet'
			  AND alert_type IN ('low_credit_balance', 'low_ongoing_balance')
			  AND created_at >= $1 AND created_at <= $2
			  AND (cardinality($3::text[]) = 0 OR tenant_id = ANY($3::text[]))
			  AND (cardinality($4::text[]) = 0 OR NOT (tenant_id = ANY($4::text[])))
			ORDER BY created_at DESC
			LIMIT $5
		`, from.UTC(), to.UTC(), pq.Array(allowlist), pq.Array(excludelist), limit+1)
		if err != nil {
			return fmt.Errorf("sources/postgres: query alert logs: %w", err)
		}
		defer func() { _ = rows.Close() }()

		seen := make(map[string]struct{})
		discoveredCount := 0
		for rows.Next() {
			discoveredCount++
			if discoveredCount > limit {
				return fmt.Errorf("sources/postgres: list alert logs truncated at limit %d; increase max_batch_size or narrow window", limit)
			}
			rec, err := scanAlertLogRow(rows)
			if err != nil {
				return fmt.Errorf("sources/postgres: scan alert log: %w", err)
			}
			if !scope.AllowsTenant(rec.TenantID) {
				continue
			}
			seen[rec.ID] = struct{}{}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate alert logs: %w", err)
		}
		_ = rows.Close()

		if len(extraIDs) > 0 {
			extraRows, err := tx.QueryContext(ctx, `
				SELECT
					id,
					tenant_id,
					environment_id,
					entity_type,
					entity_id,
					COALESCE(customer_id, ''),
					alert_type,
					alert_status,
					alert_info,
					created_at
				FROM alert_logs
				WHERE entity_type = 'wallet'
				  AND alert_type IN ('low_credit_balance', 'low_ongoing_balance')
				  AND id = ANY($1::text[])
				  AND (cardinality($2::text[]) = 0 OR tenant_id = ANY($2::text[]))
				  AND (cardinality($3::text[]) = 0 OR NOT (tenant_id = ANY($3::text[])))
			`, pq.Array(extraIDs), pq.Array(allowlist), pq.Array(excludelist))
			if err != nil {
				return fmt.Errorf("sources/postgres: query extra alert logs: %w", err)
			}
			defer func() { _ = extraRows.Close() }()
			for extraRows.Next() {
				rec, err := scanAlertLogRow(extraRows)
				if err != nil {
					return fmt.Errorf("sources/postgres: scan extra alert log: %w", err)
				}
				if _, dup := seen[rec.ID]; dup || !scope.AllowsTenant(rec.TenantID) {
					continue
				}
				out = append(out, rec)
			}
			if err := extraRows.Err(); err != nil {
				return fmt.Errorf("sources/postgres: iterate extra alert logs: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListSystemEventsForEntities queries system_events scoped strictly by
// (tenant_id, environment_id), entity_id, event_name, and created_at range.
func (p *PostgresSource) ListSystemEventsForEntities(
	ctx context.Context,
	envs []TenantEnv,
	entityIDs []string,
	eventNames []string,
	from, to time.Time,
) ([]SystemEventRecord, error) {
	if len(envs) == 0 || len(entityIDs) == 0 || len(eventNames) == 0 {
		return nil, nil
	}

	tenants, envIDs := splitTenantEnvs(envs)
	ids := dedupStrings(entityIDs)
	events := dedupStrings(eventNames)

	var out []SystemEventRecord
	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT
				se.id,
				se.tenant_id,
				se.environment_id,
				se.event_name,
				se.entity_id,
				se.webhook_message_id,
				se.published_at,
				se.failure_count,
				se.failure_reason,
				se.created_at
			FROM system_events se
			INNER JOIN unnest($1::text[], $2::text[]) AS e(tenant_id, environment_id)
				ON se.tenant_id = e.tenant_id
			   AND se.environment_id = e.environment_id
			WHERE se.entity_id = ANY($3::text[])
			  AND se.event_name = ANY($4::text[])
			  AND se.created_at >= $5
			  AND se.created_at <= $6
			ORDER BY se.created_at ASC
		`, pq.Array(tenants), pq.Array(envIDs), pq.Array(ids), pq.Array(events), from.UTC(), to.UTC())
		if err != nil {
			return fmt.Errorf("sources/postgres: query system events: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				rec           SystemEventRecord
				webhookMsgID  sql.NullString
				publishedAt   sql.NullTime
				failureReason sql.NullString
			)
			if err := rows.Scan(
				&rec.ID,
				&rec.TenantID,
				&rec.EnvironmentID,
				&rec.EventName,
				&rec.EntityID,
				&webhookMsgID,
				&publishedAt,
				&rec.FailureCount,
				&failureReason,
				&rec.CreatedAt,
			); err != nil {
				return fmt.Errorf("sources/postgres: scan system event: %w", err)
			}
			rec.CreatedAt = rec.CreatedAt.UTC()
			if webhookMsgID.Valid {
				v := webhookMsgID.String
				rec.WebhookMessageID = &v
			}
			if publishedAt.Valid {
				t := publishedAt.Time.UTC()
				rec.PublishedAt = &t
			}
			if failureReason.Valid {
				v := failureReason.String
				rec.FailureReason = &v
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate system events: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetBalancesBeforeAlerts reads balances before each alert's transaction.
func (p *PostgresSource) GetBalancesBeforeAlerts(ctx context.Context, alerts []AlertLogRecord) (map[string]decimal.Decimal, error) {
	out := make(map[string]decimal.Decimal, len(alerts))
	if len(alerts) == 0 {
		return out, nil
	}

	alertIDs := make([]string, 0, len(alerts))
	tenants := make([]string, 0, len(alerts))
	envIDs := make([]string, 0, len(alerts))
	walletIDs := make([]string, 0, len(alerts))
	alertTimes := make([]string, 0, len(alerts))
	alertValues := make([]string, 0, len(alerts))
	for _, al := range alerts {
		alertIDs = append(alertIDs, al.ID)
		tenants = append(tenants, al.TenantID)
		envIDs = append(envIDs, al.EnvironmentID)
		walletIDs = append(walletIDs, al.EntityID)
		alertTimes = append(alertTimes, al.CreatedAt.UTC().Format(time.RFC3339Nano))
		alertValues = append(alertValues, al.ValueAtTime.String())
	}

	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT a.alert_id, t.credit_balance_before
			FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::timestamptz[], $6::numeric[])
				AS a(alert_id, tenant_id, environment_id, wallet_id, alerted_at, value_at_time)
			INNER JOIN LATERAL (
				SELECT wt.credit_balance_before
				FROM wallet_transactions wt
				WHERE wt.tenant_id = a.tenant_id
				  AND wt.environment_id = a.environment_id
				  AND wt.wallet_id = a.wallet_id
				  AND wt.transaction_status = 'completed'
				  AND wt.created_at <= a.alerted_at
				ORDER BY (wt.credit_balance_after = a.value_at_time) DESC, wt.created_at DESC
				LIMIT 1
			) t ON TRUE
		`, pq.Array(alertIDs), pq.Array(tenants), pq.Array(envIDs), pq.Array(walletIDs), pq.Array(alertTimes), pq.Array(alertValues))
		if err != nil {
			return fmt.Errorf("sources/postgres: query balances before alerts: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				alertID string
				before  decimal.Decimal
			)
			if err := rows.Scan(&alertID, &before); err != nil {
				return fmt.Errorf("sources/postgres: scan balance before alert: %w", err)
			}
			out[alertID] = before
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate balances before alerts: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MapExternalCustomersWithPrepaidWallets maps ExternalCustomerKey(tenant, env, external_id)
// to customer_id for published customers that have at least one active published PRE_PAID wallet.
func (p *PostgresSource) MapExternalCustomersWithPrepaidWallets(
	ctx context.Context,
	envs []TenantEnv,
	externalIDs []string,
) (map[string]string, error) {
	out := make(map[string]string)
	if len(envs) == 0 || len(externalIDs) == 0 {
		return out, nil
	}

	tenants, envIDs := splitTenantEnvs(envs)
	extIDs := dedupStrings(externalIDs)

	err := p.withReadOnlyTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT
				c.tenant_id,
				c.environment_id,
				c.external_id,
				c.id
			FROM customers c
			INNER JOIN unnest($1::text[], $2::text[]) AS e(tenant_id, environment_id)
				ON c.tenant_id = e.tenant_id
			   AND c.environment_id = e.environment_id
			WHERE c.status = 'published'
			  AND c.external_id = ANY($3::text[])
			  AND EXISTS (
				  SELECT 1
				  FROM wallets w
				  WHERE w.tenant_id = c.tenant_id
					AND w.environment_id = c.environment_id
					AND w.customer_id = c.id
					AND w.status = 'published'
					AND w.wallet_status = 'active'
					AND w.wallet_type = 'PRE_PAID'
			  )
		`, pq.Array(tenants), pq.Array(envIDs), pq.Array(extIDs))
		if err != nil {
			return fmt.Errorf("sources/postgres: map external customers: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var tenantID, envID, extID, custID string
			if err := rows.Scan(&tenantID, &envID, &extID, &custID); err != nil {
				return fmt.Errorf("sources/postgres: scan customer mapping: %w", err)
			}
			out[ExternalCustomerKey(tenantID, envID, extID)] = custID
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("sources/postgres: iterate customer mappings: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type alertInfoJSON struct {
	AlertSettings *AlertSettings  `json:"alert_settings,omitempty"`
	ValueAtTime   decimal.Decimal `json:"value_at_time"`
}

func scanAlertLogRow(rows *sql.Rows) (AlertLogRecord, error) {
	var (
		rec     AlertLogRecord
		rawInfo []byte
	)
	if err := rows.Scan(
		&rec.ID,
		&rec.TenantID,
		&rec.EnvironmentID,
		&rec.EntityType,
		&rec.EntityID,
		&rec.CustomerID,
		&rec.AlertType,
		&rec.AlertStatus,
		&rawInfo,
		&rec.CreatedAt,
	); err != nil {
		return AlertLogRecord{}, err
	}
	rec.CreatedAt = rec.CreatedAt.UTC()

	trimmed := bytes.TrimSpace(rawInfo)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("{}")) {
		var info alertInfoJSON
		if err := json.Unmarshal(trimmed, &info); err != nil {
			return AlertLogRecord{}, fmt.Errorf("decode alert_info: %w", err)
		}
		rec.ValueAtTime = info.ValueAtTime
		if info.AlertSettings != nil && !isEmptyAlertSettings(info.AlertSettings) {
			rec.AlertSettings = info.AlertSettings
		}
	}
	return rec, nil
}

func decodeAlertSettings(raw []byte) (*AlertSettings, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil, nil
	}
	var s AlertSettings
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return nil, err
	}
	if isEmptyAlertSettings(&s) {
		return nil, nil
	}
	return &s, nil
}

func isEmptyAlertSettings(s *AlertSettings) bool {
	return s == nil ||
		(s.Critical == nil && s.Warning == nil && s.Info == nil && s.AlertEnabled == nil && s.AlertThresholdType == "")
}

func decodeUsageAlertConfig(raw []byte) (*UsageAlertConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil, nil
	}
	var cfg UsageAlertConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		return nil, err
	}
	if cfg.ScheduleDelaySeconds == 0 && cfg.StaleAfterSeconds == 0 {
		return nil, nil
	}
	return &cfg, nil
}

func splitTenantEnvs(envs []TenantEnv) (tenants, envIDs []string) {
	seen := make(map[TenantEnv]struct{}, len(envs))
	tenants = make([]string, 0, len(envs))
	envIDs = make([]string, 0, len(envs))
	for _, e := range envs {
		if _, ok := seen[e]; ok {
			continue
		}
		seen[e] = struct{}{}
		tenants = append(tenants, e.TenantID)
		envIDs = append(envIDs, e.EnvironmentID)
	}
	return tenants, envIDs
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return dedupStrings(in)
}
