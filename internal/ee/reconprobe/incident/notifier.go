package incident

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/shopspring/decimal"
)

// GroupKey groups findings by (check_name, tenant_id, environment_id, failed_hop)
// so fleet-wide outages send one actionable message instead of one per entity.
type GroupKey struct {
	CheckName     string
	TenantID      string
	EnvironmentID string
	FailedHop     string
}

// IncidentGroup is a grouped open or reminded incident ready for notification.
type IncidentGroup struct {
	Key                GroupKey
	Verdict            core.Verdict
	Severity           core.Severity
	IsReminder         bool
	AffectedCount      int
	Findings           []core.Finding
	MaxLagMs           *int64
	WorstValue         *decimal.Decimal
	WorstValueCurrency string
	WorstDrift         *decimal.Decimal
	WorstDriftCurrency string
	Currency           string
	OldestFirstSeen    time.Time
	Now                time.Time
}

// ResolvedGroup summarizes a previously-notified incident group whose findings have all resolved.
type ResolvedGroup struct {
	Key           GroupKey
	ResolvedCount int
	FirstSeenAt   time.Time
	ResolvedAt    time.Time
	Findings      []core.Finding
}

// InfraAlert reports repeated infrastructure/query failures for a check.
type InfraAlert struct {
	CheckName         string
	ConsecutiveErrors int
	Error             string
	OccurredAt        time.Time
}

// Notifier delivers reconciliation alerts, recovery notices, infra warnings, and daily digests.
type Notifier interface {
	NotifyIncident(ctx context.Context, group IncidentGroup) error
	NotifyResolved(ctx context.Context, group ResolvedGroup) error
	NotifyInfraError(ctx context.Context, alert InfraAlert) error
	NotifyDigest(ctx context.Context, stats core.DigestStats) error
}

// NopNotifier is a no-op Notifier for dry-runs or unconfigured Slack environments.
type NopNotifier struct{}

func (NopNotifier) NotifyIncident(context.Context, IncidentGroup) error  { return nil }
func (NopNotifier) NotifyResolved(context.Context, ResolvedGroup) error  { return nil }
func (NopNotifier) NotifyInfraError(context.Context, InfraAlert) error   { return nil }
func (NopNotifier) NotifyDigest(context.Context, core.DigestStats) error { return nil }
