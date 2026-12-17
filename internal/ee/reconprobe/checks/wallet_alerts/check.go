package wallet_alerts

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
)

// CheckName is the registered identifier for the wallet alerts reconciliation check.
const CheckName = "wallet_alerts"

// Check reconciles Flexprice wallet alerts across three independent sub-tracks:
//   - Track A (credit_balance_breach): ledger credit_balance -> alert_logs -> system_events -> delivery
//   - Track B (usage_alert_workflow): ClickHouse meter_usage -> Temporal UsageAlertWorkflow
//   - Track C (alert_delivery): alert_logs -> system_events -> outbound delivery & overshoot
type Check struct {
	cfg config.WalletAlertsCheckConfig
	log *slog.Logger
	now func() time.Time
}

var _ core.Check = (*Check)(nil)

// New constructs a wallet_alerts Check with the given configuration.
func New(cfg config.WalletAlertsCheckConfig, lg *slog.Logger) *Check {
	if lg == nil {
		lg = slog.Default()
	}
	return &Check{
		cfg: cfg,
		log: lg,
		now: func() time.Time { return time.Now().UTC() },
	}
}

// Name returns CheckName.
func (c *Check) Name() string {
	return CheckName
}

// DefaultPolicy translates config.WalletAlertsCheckConfig into a core.Policy.
func (c *Check) DefaultPolicy() core.Policy {
	return core.Policy{
		Enabled:         c.cfg.Enabled,
		UseWatermark:    c.cfg.UseWatermark,
		Interval:        c.cfg.Interval,
		Grace:           c.cfg.Grace,
		Overlap:         c.cfg.Overlap,
		MaxCatchupSpan:  c.cfg.MaxCatchupSpan,
		InitialLookback: c.cfg.InitialLookback,
		Timeout:         c.cfg.Timeout,
		MaxBatchSize:    c.cfg.MaxBatchSize,
		Alerting: core.AlertingPolicy{
			AfterHitsWarning:  c.cfg.Alerting.AfterHitsWarning,
			AfterHitsCritical: c.cfg.Alerting.AfterHitsCritical,
		},
	}
}

type openWalletRef struct {
	TenantID      string
	EnvironmentID string
	CustomerID    string
	WalletID      string
	Fingerprint   string
	FailedHop     string
}

type openCustomerRef struct {
	TenantID       string
	EnvironmentID  string
	CustomerID     string
	Fingerprint    string
	Verdict        core.Verdict
	FirstSeenAt    time.Time
	MaxIngestedAt  time.Time
	LastRunID      string
	LastObservedAt time.Time
}

type parsedOpenEntities struct {
	extraWalletIDs   []string
	openWallets      map[string]openWalletRef
	openCustomers    []openCustomerRef
	extraAlertLogIDs []string
}

func parseOpenEntities(open []core.OpenEntityRef) parsedOpenEntities {
	res := parsedOpenEntities{
		openWallets: make(map[string]openWalletRef),
	}
	for _, oe := range open {
		parts := strings.SplitN(oe.Fingerprint, ":", 5)
		if len(parts) != 5 || parts[0] != CheckName {
			continue
		}
		subcheck, tenantID, envID, id := parts[1], parts[2], parts[3], parts[4]
		switch subcheck {
		case "credit_breach":
			res.extraWalletIDs = append(res.extraWalletIDs, id)
			res.openWallets[id] = openWalletRef{
				TenantID:      tenantID,
				EnvironmentID: envID,
				CustomerID:    oe.CustomerID,
				WalletID:      id,
				Fingerprint:   oe.Fingerprint,
				FailedHop:     oe.FailedHop,
			}
		case "usage_wf":
			runID, observedAt := extractWorkflowHop(oe.Hops)
			res.openCustomers = append(res.openCustomers, openCustomerRef{
				TenantID:       tenantID,
				EnvironmentID:  envID,
				CustomerID:     id,
				Fingerprint:    oe.Fingerprint,
				Verdict:        oe.Verdict,
				FirstSeenAt:    oe.FirstSeenAt,
				MaxIngestedAt:  extractUsageMaxIngestedAt(oe.Hops),
				LastRunID:      runID,
				LastObservedAt: observedAt,
			})
		case "delivery":
			res.extraAlertLogIDs = append(res.extraAlertLogIDs, id)
		}
	}
	return res
}

func extractUsageMaxIngestedAt(hops []core.Hop) time.Time {
	for _, h := range hops {
		if h.Name != "usage_ingested" || h.Metadata == nil {
			continue
		}
		if raw, ok := h.Metadata["max_ingested_at"].(string); ok && raw != "" {
			if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}

// Run executes Tracks A, B (when ClickHouse and Temporal are available and enabled),
// and C for window w, merging all resulting evaluations.
func (c *Check) Run(ctx context.Context, w core.Window, src sources.Sources) ([]core.Evaluation, error) {
	ws, ok := src.(sources.WalletAlertSources)
	if !ok {
		return nil, fmt.Errorf("%s: source %T does not implement sources.WalletAlertSources", CheckName, src)
	}

	now := c.now().UTC()
	open := parseOpenEntities(w.OpenEntities)

	envConfigs, err := ws.ListEnvAlertConfigs(ctx, ws.Scope())
	if err != nil {
		return nil, fmt.Errorf("%s: list env alert configs: %w", CheckName, err)
	}

	var all []core.Evaluation

	creditEvals, err := c.runTrackCredit(ctx, w, now, ws, envConfigs, open)
	if err != nil {
		return nil, fmt.Errorf("%s: track credit: %w", CheckName, err)
	}
	all = append(all, creditEvals...)

	if c.cfg.UsageAlertsEnabled {
		switch {
		case !ws.HasClickHouse():
			c.log.InfoContext(ctx, "skipping wallet_alerts usage_alert_workflow track: clickhouse source not configured")
		case !ws.HasTemporal():
			c.log.InfoContext(ctx, "skipping wallet_alerts usage_alert_workflow track: temporal source not configured")
		default:
			wfEvals, err := c.runTrackWorkflow(ctx, w, now, ws, envConfigs, open.openCustomers)
			if err != nil {
				return nil, fmt.Errorf("%s: track workflow: %w", CheckName, err)
			}
			all = append(all, wfEvals...)
		}
	}

	deliveryEvals, err := c.runTrackDelivery(ctx, w, now, ws, open.extraAlertLogIDs)
	if err != nil {
		return nil, fmt.Errorf("%s: track delivery: %w", CheckName, err)
	}
	all = append(all, deliveryEvals...)

	return all, nil
}

func dedupTenantEnvs(in []sources.TenantEnv) []sources.TenantEnv {
	seen := make(map[sources.TenantEnv]struct{}, len(in))
	out := make([]sources.TenantEnv, 0, len(in))
	for _, e := range in {
		if _, ok := seen[e]; ok {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	return out
}

func extractWorkflowHop(hops []core.Hop) (string, time.Time) {
	for _, h := range hops {
		if h.Name != "workflow_executed" {
			continue
		}
		var obs time.Time
		if h.ObservedAt != nil {
			obs = h.ObservedAt.UTC()
		}
		return h.RefID, obs
	}
	return "", time.Time{}
}

func int64Ptr(v int64) *int64 { return &v }
