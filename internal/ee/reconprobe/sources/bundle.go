package sources

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	"github.com/shopspring/decimal"
)

// Bundle combines the optional read-only Postgres, ClickHouse, and Temporal
// source adapters with the active tenant Scope.
type Bundle struct {
	pg       *PostgresSource
	ch       *ClickHouseSource
	temporal *TemporalSource
	scope    Scope
}

var _ WalletAlertSources = (*Bundle)(nil)

// Open initializes all configured read-only sources. Unconfigured sources are
// left nil so dry-run startup and partial environments degrade gracefully.
func Open(cfg config.SourcesConfig, scope Scope, lg *slog.Logger) (*Bundle, error) {
	if lg == nil {
		lg = slog.Default()
	}

	b := &Bundle{scope: scope}

	if strings.TrimSpace(cfg.Postgres.DSN) != "" {
		pg, err := OpenPostgres(cfg.Postgres)
		if err != nil {
			_ = b.Close()
			return nil, err
		}
		b.pg = pg
	}

	if strings.TrimSpace(cfg.ClickHouse.Addr) != "" {
		ch, err := OpenClickHouse(cfg.ClickHouse)
		if err != nil {
			_ = b.Close()
			return nil, err
		}
		b.ch = ch
	}

	if cfg.Temporal.Enabled && strings.TrimSpace(cfg.Temporal.Address) != "" {
		tp, err := OpenTemporal(cfg.Temporal, lg)
		if err != nil {
			_ = b.Close()
			return nil, err
		}
		b.temporal = tp
	}

	return b, nil
}

// Scope returns the tenant scope configured on this Bundle.
func (b *Bundle) Scope() Scope {
	return b.scope
}

// HasPostgres reports whether a Postgres source is configured.
func (b *Bundle) HasPostgres() bool {
	return b != nil && b.pg != nil
}

// HasClickHouse reports whether a ClickHouse source is configured.
func (b *Bundle) HasClickHouse() bool {
	return b != nil && b.ch != nil
}

// HasTemporal reports whether a Temporal source is configured.
func (b *Bundle) HasTemporal() bool {
	return b != nil && b.temporal != nil
}

// HasAny reports whether at least one read-only source is configured.
func (b *Bundle) HasAny() bool {
	return b.HasPostgres() || b.HasClickHouse() || b.HasTemporal()
}

// Ping checks connectivity to every configured source.
func (b *Bundle) Ping(ctx context.Context) error {
	var errs []error
	if b.pg != nil {
		if err := b.pg.Ping(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if b.ch != nil {
		if err := b.ch.Ping(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if b.temporal != nil {
		if err := b.temporal.Ping(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("sources: ping failed: %w", errors.Join(errs...))
	}
	return nil
}

// Close closes every configured source and joins any errors.
func (b *Bundle) Close() error {
	if b == nil {
		return nil
	}
	var errs []error
	if b.pg != nil {
		if err := b.pg.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if b.ch != nil {
		if err := b.ch.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if b.temporal != nil {
		if err := b.temporal.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (b *Bundle) ListEnvAlertConfigs(ctx context.Context, scope Scope) ([]EnvAlertConfig, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.ListEnvAlertConfigs(ctx, scope)
}

func (b *Bundle) ListDebitedWallets(ctx context.Context, envs []TenantEnv, from, to time.Time, extraWalletIDs []string, limit int) ([]WalletRecord, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.ListDebitedWallets(ctx, envs, from, to, extraWalletIDs, limit)
}

func (b *Bundle) GetLatestAlertLogs(ctx context.Context, envs []TenantEnv, entityIDs []string, alertType string) (map[string]AlertLogRecord, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.GetLatestAlertLogs(ctx, envs, entityIDs, alertType)
}

func (b *Bundle) ListAlertLogs(ctx context.Context, scope Scope, from, to time.Time, extraAlertLogIDs []string, limit int) ([]AlertLogRecord, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.ListAlertLogs(ctx, scope, from, to, extraAlertLogIDs, limit)
}

func (b *Bundle) ListSystemEventsForEntities(ctx context.Context, envs []TenantEnv, entityIDs []string, eventNames []string, from, to time.Time) ([]SystemEventRecord, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.ListSystemEventsForEntities(ctx, envs, entityIDs, eventNames, from, to)
}

func (b *Bundle) GetBalancesBeforeAlerts(ctx context.Context, alerts []AlertLogRecord) (map[string]decimal.Decimal, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.GetBalancesBeforeAlerts(ctx, alerts)
}

func (b *Bundle) MapExternalCustomersWithPrepaidWallets(ctx context.Context, envs []TenantEnv, externalIDs []string) (map[string]string, error) {
	if b == nil || b.pg == nil {
		return nil, ErrPostgresNotConfigured
	}
	return b.pg.MapExternalCustomersWithPrepaidWallets(ctx, envs, externalIDs)
}

func (b *Bundle) ListActiveUsageCustomers(ctx context.Context, envs []TenantEnv, from, to time.Time, limit int) ([]UsageActivity, error) {
	if b == nil || b.ch == nil {
		return nil, ErrClickHouseNotConfigured
	}
	return b.ch.ListActiveUsageCustomers(ctx, envs, from, to, limit)
}

func (b *Bundle) ListUsageAlertWorkflows(ctx context.Context, startAfter time.Time) (map[string][]WorkflowExecution, error) {
	if b == nil || b.temporal == nil {
		return nil, ErrTemporalNotConfigured
	}
	return b.temporal.ListUsageAlertWorkflows(ctx, startAfter)
}
