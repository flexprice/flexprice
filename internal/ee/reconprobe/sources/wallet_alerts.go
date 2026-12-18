package sources

import (
	"context"
	"errors"
	"time"

	"github.com/shopspring/decimal"
)

var (
	// ErrPostgresNotConfigured is returned when a Postgres read-only query is
	// attempted on a Bundle with no Postgres DSN configured.
	ErrPostgresNotConfigured = errors.New("sources: postgres source is not configured")

	// ErrClickHouseNotConfigured is returned when a ClickHouse query is attempted
	// on a Bundle with no ClickHouse address configured.
	ErrClickHouseNotConfigured = errors.New("sources: clickhouse source is not configured")

	// ErrTemporalNotConfigured is returned when a Temporal query is attempted on
	// a Bundle with Temporal disabled or unconfigured.
	ErrTemporalNotConfigured = errors.New("sources: temporal source is not configured")
)

// TenantEnv identifies a single (tenant_id, environment_id) pair.
type TenantEnv struct {
	TenantID      string
	EnvironmentID string
}

// Key returns a collision-free map key for TenantEnv.
func (t TenantEnv) Key() string {
	return t.TenantID + "\x00" + t.EnvironmentID
}

// ExternalCustomerKey builds the map key used by MapExternalCustomersWithPrepaidWallets.
func ExternalCustomerKey(tenantID, envID, externalCustomerID string) string {
	return tenantID + "\x00" + envID + "\x00" + externalCustomerID
}

// AlertCondition mirrors Flexprice's types.AlertCondition.
type AlertCondition string

const (
	AlertConditionAbove AlertCondition = "above"
	AlertConditionBelow AlertCondition = "below"
)

// AlertThresholdType mirrors Flexprice's types.AlertThresholdType.
type AlertThresholdType string

const (
	AlertThresholdTypeAbsolute   AlertThresholdType = "absolute"
	AlertThresholdTypePercentage AlertThresholdType = "percentage"
)

// AlertState mirrors Flexprice's types.AlertState.
type AlertState string

const (
	AlertStateOK      AlertState = "ok"
	AlertStateInfo    AlertState = "info"
	AlertStateWarning AlertState = "warning"
	AlertStateInAlarm AlertState = "in_alarm"
)

// AlertThreshold mirrors Flexprice's types.AlertThreshold.
type AlertThreshold struct {
	Threshold decimal.Decimal `json:"threshold"`
	Condition AlertCondition  `json:"condition"`
}

// AlertSettings mirrors Flexprice's types.AlertSettings.
type AlertSettings struct {
	Critical           *AlertThreshold    `json:"critical"`
	Warning            *AlertThreshold    `json:"warning"`
	Info               *AlertThreshold    `json:"info"`
	AlertEnabled       *bool              `json:"alert_enabled"`
	AlertThresholdType AlertThresholdType `json:"alert_threshold_type,omitempty"`
}

// UsageAlertConfig mirrors Flexprice's types.UsageAlertConfig.
type UsageAlertConfig struct {
	ScheduleDelaySeconds int `json:"schedule_delay_seconds"`
	StaleAfterSeconds    int `json:"stale_after_seconds"`
}

// EnvAlertConfig holds the wallet and usage alert settings for a single (tenant, environment).
type EnvAlertConfig struct {
	TenantID      string
	EnvironmentID string
	WalletAlert   *AlertSettings
	UsageAlert    *UsageAlertConfig
}

// TenantEnv returns the (TenantID, EnvironmentID) pair for this config.
func (e EnvAlertConfig) TenantEnv() TenantEnv {
	return TenantEnv{TenantID: e.TenantID, EnvironmentID: e.EnvironmentID}
}

// WalletRecord is a read-only projection of a Flexprice wallets row.
type WalletRecord struct {
	ID            string
	TenantID      string
	EnvironmentID string
	CustomerID    string
	Currency      string
	WalletType    string
	WalletStatus  string
	Balance       decimal.Decimal
	CreditBalance decimal.Decimal
	AlertSettings *AlertSettings
	AlertState    string
	UpdatedAt     time.Time
	LastDebitAt   *time.Time
}

// AlertLogRecord is a read-only projection of a Flexprice alert_logs row.
type AlertLogRecord struct {
	ID            string
	TenantID      string
	EnvironmentID string
	EntityType    string
	EntityID      string
	CustomerID    string
	AlertType     string
	AlertStatus   string
	ValueAtTime   decimal.Decimal
	AlertSettings *AlertSettings
	CreatedAt     time.Time
}

// SystemEventRecord is a read-only projection of a Flexprice system_events row.
type SystemEventRecord struct {
	ID               string
	TenantID         string
	EnvironmentID    string
	EventName        string
	EntityID         string
	WebhookMessageID *string
	PublishedAt      *time.Time
	FailureCount     int
	FailureReason    *string
	CreatedAt        time.Time
}

// UsageActivity aggregates ClickHouse meter_usage ingestion timestamps for one customer.
type UsageActivity struct {
	TenantID           string
	EnvironmentID      string
	ExternalCustomerID string
	MinIngestedAt      time.Time
	MaxIngestedAt      time.Time
	EventCount         uint64
}

// WorkflowStatus is the normalized status of a Temporal workflow execution.
type WorkflowStatus string

const (
	WorkflowStatusRunning        WorkflowStatus = "RUNNING"
	WorkflowStatusCompleted      WorkflowStatus = "COMPLETED"
	WorkflowStatusFailed         WorkflowStatus = "FAILED"
	WorkflowStatusCanceled       WorkflowStatus = "CANCELED"
	WorkflowStatusTerminated     WorkflowStatus = "TERMINATED"
	WorkflowStatusContinuedAsNew WorkflowStatus = "CONTINUED_AS_NEW"
	WorkflowStatusTimedOut       WorkflowStatus = "TIMED_OUT"
	WorkflowStatusUnknown        WorkflowStatus = "UNKNOWN"
)

// WorkflowExecution summarizes one Temporal workflow execution from Visibility.
type WorkflowExecution struct {
	WorkflowID string
	RunID      string
	Status     WorkflowStatus
	StartTime  time.Time
	CloseTime  *time.Time
}

// WalletAlertSources extends the narrow Sources base contract with the read-only
// Postgres, ClickHouse, and Temporal queries required by the wallet_alerts check.
type WalletAlertSources interface {
	Sources

	ListEnvAlertConfigs(ctx context.Context, scope Scope) ([]EnvAlertConfig, error)
	ListDebitedWallets(ctx context.Context, envs []TenantEnv, from, to time.Time, extraWalletIDs []string, limit int) ([]WalletRecord, error)
	GetLatestAlertLogs(ctx context.Context, envs []TenantEnv, entityIDs []string, alertType string) (map[string]AlertLogRecord, error)
	ListAlertLogs(ctx context.Context, scope Scope, from, to time.Time, extraAlertLogIDs []string, limit int) ([]AlertLogRecord, error)
	ListSystemEventsForEntities(ctx context.Context, envs []TenantEnv, entityIDs []string, eventNames []string, from, to time.Time) ([]SystemEventRecord, error)
	MapExternalCustomersWithPrepaidWallets(ctx context.Context, envs []TenantEnv, externalIDs []string) (map[string]string, error)
	// GetBalancesBeforeAlerts maps alert to prior balance.
	GetBalancesBeforeAlerts(ctx context.Context, alerts []AlertLogRecord) (map[string]decimal.Decimal, error)

	HasClickHouse() bool
	ListActiveUsageCustomers(ctx context.Context, envs []TenantEnv, from, to time.Time, limit int) ([]UsageActivity, error)

	HasTemporal() bool
	ListUsageAlertWorkflows(ctx context.Context, startAfter time.Time) (map[string][]WorkflowExecution, error)
}
