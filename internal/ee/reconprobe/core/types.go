package core

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/shopspring/decimal"
)

// Verdict classifies the outcome of evaluating an expected action.
type Verdict string

const (
	VerdictOK     Verdict = "ok"     // Expected action occurred within SLA and value tolerance
	VerdictLate   Verdict = "late"   // Occurred, but lag exceeded SLA
	VerdictMissed Verdict = "missed" // Still missing past due_at + grace
	VerdictDrift  Verdict = "drift"  // Occurred, but value deviated beyond tolerance (e.g. overshoot)
)

// VerdictRank orders non-OK verdicts by urgency: missed > drift > late > ok.
func (v Verdict) Rank() int {
	switch v {
	case VerdictMissed:
		return 3
	case VerdictDrift:
		return 2
	case VerdictLate:
		return 1
	default:
		return 0
	}
}

// Severity indicates operational urgency of a finding.
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// Rank orders severities: critical > warning > info.
func (s Severity) Rank() int {
	switch s {
	case SeverityCritical:
		return 3
	case SeverityWarning:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

// HopStatus represents the state of an individual hop in a causal chain.
type HopStatus string

const (
	HopOK      HopStatus = "ok"
	HopLate    HopStatus = "late"
	HopMissing HopStatus = "missing"
	HopFailed  HopStatus = "failed"
	HopSkipped HopStatus = "skipped" // Intentional skip (e.g. native/unsubscribed webhook, percentage base==0)
)

// Hop records the observed state of one step in a multi-hop reconciliation chain.
type Hop struct {
	Name       string         `json:"name"`
	Status     HopStatus      `json:"status"`
	ObservedAt *time.Time     `json:"observed_at,omitempty"`
	LagMs      *int64         `json:"lag_ms,omitempty"`
	RefID      string         `json:"ref_id,omitempty"`
	Detail     string         `json:"detail,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// Evaluation is the uniform result produced by every Check for one subject.
type Evaluation struct {
	CheckName     string
	TenantID      string
	EnvironmentID string
	CustomerID    string // Top-level for fast SQL filtering
	EntityType    string // e.g. "wallet", "customer", "invoice", "subscription"
	EntityID      string
	Fingerprint   string // Stable dedup key: "<check>:<subcheck>:<tenant>:<env>:<entity_id>:<epoch>"

	Verdict       Verdict
	Severity      Severity
	FailedHop     string // Empty when Verdict == ok
	ExpectedAt    *time.Time
	ActualAt      *time.Time
	LagMs         *int64
	ExpectedValue *decimal.Decimal
	ActualValue   *decimal.Decimal
	DriftValue    *decimal.Decimal
	AmountAtRisk  *decimal.Decimal
	Currency      string
	Hops          []Hop

	// RecordHistory controls whether an OK evaluation is appended to recon_evaluations
	// (true for actual alert transitions/completions; false for unchanged steady-state OKs).
	RecordHistory bool
}

// OpenEntityRef identifies an active open finding handed back to a Check on subsequent
// ticks so delayed actions can auto-resolve even after the watermark advances.
type OpenEntityRef struct {
	FindingID     string
	Fingerprint   string
	TenantID      string
	EnvironmentID string
	CustomerID    string
	EntityType    string
	EntityID      string
	Verdict       Verdict
	FailedHop     string
	FirstSeenAt   time.Time
	Hops          []Hop
}

// AlertingPolicy controls per-check incident debounce thresholds.
type AlertingPolicy struct {
	AfterHitsWarning  int
	AfterHitsCritical int
}

// Policy defines execution cadence, windowing, and safety limits for a Check.
type Policy struct {
	Enabled         bool
	UseWatermark    bool          // true = sliding [cursor-overlap, now-grace]; false = point-in-time sweep
	Interval        time.Duration // Tick cadence (e.g. 5m)
	Grace           time.Duration // Buffer before evaluating (e.g. 10m) — avoids false positives on in-flight work
	Overlap         time.Duration // Lookback overlap behind watermark (e.g. 5m)
	MaxCatchupSpan  time.Duration // Max window per tick after downtime (e.g. 2h)
	InitialLookback time.Duration // Initial cursor lookback behind (now-grace) when no watermark exists
	Timeout         time.Duration // Hard context deadline per tick (e.g. 2m)
	MaxBatchSize    int           // Cap on subjects evaluated per tick
	Alerting        AlertingPolicy
}

// Window describes the time bounds and open findings passed to Check.Run.
type Window struct {
	Start        time.Time       // cursor_ts - overlap (zero for non-windowed sweeps)
	End          time.Time       // now - grace (or now for sweeps)
	OpenEntities []OpenEntityRef // Currently-open findings to re-verify for auto-resolution
}

// Check is the plugin interface implemented by every reconciliation check.
type Check interface {
	Name() string
	DefaultPolicy() Policy
	Run(ctx context.Context, w Window, src sources.Sources) ([]Evaluation, error)
}

// FindingState is the lifecycle state of a deduplicated incident row in recon_findings.
type FindingState string

const (
	FindingOpen     FindingState = "open"
	FindingResolved FindingState = "resolved"
	FindingMuted    FindingState = "muted"
)

// Finding mirrors a row in the recon_findings table.
type Finding struct {
	ID              string           `json:"id"`
	CheckName       string           `json:"check_name"`
	Fingerprint     string           `json:"fingerprint"`
	TenantID        string           `json:"tenant_id"`
	EnvironmentID   string           `json:"environment_id"`
	CustomerID      string           `json:"customer_id,omitempty"`
	EntityType      string           `json:"entity_type"`
	EntityID        string           `json:"entity_id"`
	Verdict         Verdict          `json:"verdict"`
	Severity        Severity         `json:"severity"`
	FailedHop       string           `json:"failed_hop"`
	LagMs           *int64           `json:"lag_ms,omitempty"`
	ExpectedValue   *decimal.Decimal `json:"expected_value,omitempty"`
	ActualValue     *decimal.Decimal `json:"actual_value,omitempty"`
	DriftValue      *decimal.Decimal `json:"drift_value,omitempty"`
	AmountAtRisk    *decimal.Decimal `json:"amount_at_risk,omitempty"`
	Currency        string           `json:"currency,omitempty"`
	Hops            []Hop            `json:"hops"`
	State           FindingState     `json:"state"`
	ConsecutiveHits int              `json:"consecutive_hits"`
	FirstSeenAt     time.Time        `json:"first_seen_at"`
	LastSeenAt      time.Time        `json:"last_seen_at"`
	ResolvedAt      *time.Time       `json:"resolved_at,omitempty"`
	LastNotifiedAt  *time.Time       `json:"last_notified_at,omitempty"`
	NotifyCount     int              `json:"notify_count"`
	// RecoveryNotifiedAt is set once a recovery notice covering this finding was delivered.
	RecoveryNotifiedAt *time.Time `json:"recovery_notified_at,omitempty"`
}

// RunStatus represents the execution status of a check run.
type RunStatus string

const (
	RunStatusOK      RunStatus = "ok"
	RunStatusError   RunStatus = "error"
	RunStatusSkipped RunStatus = "skipped"
)

// RunSummary mirrors a row in recon_runs.
type RunSummary struct {
	RunID          string    `json:"run_id"`
	CheckName      string    `json:"check_name"`
	WindowStart    time.Time `json:"window_start"`
	WindowEnd      time.Time `json:"window_end"`
	EvaluatedCount int       `json:"evaluated_count"`
	OKCount        int       `json:"ok_count"`
	LateCount      int       `json:"late_count"`
	MissedCount    int       `json:"missed_count"`
	DriftCount     int       `json:"drift_count"`
	Status         RunStatus `json:"status"`
	DurationMs     int64     `json:"duration_ms"`
	Error          string    `json:"error,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at"`
}

// CheckHealth summarizes heartbeat freshness and health for one registered check.
type CheckHealth struct {
	CheckName         string        `json:"check_name"`
	Enabled           bool          `json:"enabled"`
	Interval          time.Duration `json:"interval"`
	LastRunAt         *time.Time    `json:"last_run_at,omitempty"`
	LastRunStatus     RunStatus     `json:"last_run_status,omitempty"`
	LastError         string        `json:"last_error,omitempty"`
	ConsecutiveErrors int           `json:"consecutive_errors"`
	OpenFindings      int           `json:"open_findings"`
	Healthy           bool          `json:"healthy"`
	Reason            string        `json:"reason,omitempty"`
}

// SaveRunInput holds all data persisted atomically at the end of a check tick.
type SaveRunInput struct {
	Run              RunSummary
	Evaluations      []Evaluation
	OpenEntities     []OpenEntityRef
	AdvanceWatermark bool
	NewWatermark     time.Time
	Now              time.Time
	// LeaseHolderID, when non-empty, fences the transaction against recon_leases
	// so an expired runner cannot overwrite newer watermarks or findings.
	LeaseHolderID string
}

// SaveRunResult returns the post-commit incident snapshot used by IncidentTracker.
type SaveRunResult struct {
	OpenFindings     []Finding
	ResolvedFindings []Finding
}

// DigestCheckStats summarizes 24h activity for a single check in the daily digest.
type DigestCheckStats struct {
	CheckName        string `json:"check_name"`
	Runs             int    `json:"runs"`
	FailedRuns       int    `json:"failed_runs"`
	Evaluations      int    `json:"evaluations"`
	OpenFindings     int    `json:"open_findings"`
	ResolvedInWindow int    `json:"resolved_in_window"`
}

// DigestStats aggregates 24h metrics across all checks for the daily Slack digest.
type DigestStats struct {
	WindowStart        time.Time          `json:"window_start"`
	WindowEnd          time.Time          `json:"window_end"`
	TotalRuns          int                `json:"total_runs"`
	FailedRuns         int                `json:"failed_runs"`
	TotalEvaluations   int                `json:"total_evaluations"`
	OpenFindings       int                `json:"open_findings"`
	ResolvedInWindow   int                `json:"resolved_in_window"`
	P50LagMs           *int64             `json:"p50_lag_ms,omitempty"`
	P95LagMs           *int64             `json:"p95_lag_ms,omitempty"`
	WorstDrift         *decimal.Decimal   `json:"worst_drift,omitempty"`
	WorstDriftCurrency string             `json:"worst_drift_currency,omitempty"`
	ByCheck            []DigestCheckStats `json:"by_check,omitempty"`
}

// RunOnceOptions configures an ad-hoc or backfill check execution.
type RunOnceOptions struct {
	From          *time.Time
	To            *time.Time
	DryRun        bool
	SkipWatermark bool
}
