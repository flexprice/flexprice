package incident

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/shopspring/decimal"
)

// FindingMarker records notification timestamps and counts back to the store.
type FindingMarker interface {
	MarkFindingsNotified(ctx context.Context, findingIDs []string, notifiedAt time.Time) error
	// MarkRecoveryNotified records that a recovery notice covering findings was delivered,
	// so the store stops offering them as pending recoveries. Each finding identifies the
	// resolution that was delivered (ID and ResolvedAt); a later re-resolution is unaffected.
	MarkRecoveryNotified(ctx context.Context, findings []core.Finding, at time.Time) error
}

// TrackerConfig tunes debounce, reminder cadence, and infra alerting.
type TrackerConfig struct {
	RenotifyEvery       time.Duration
	InfraErrorThreshold int
	Logger              *slog.Logger
}

// Tracker implements core.IncidentHandler: it applies hit debouncing, groups findings
// by (check_name, tenant_id, environment_id, failed_hop), sends open/remind/resolve
// notifications, and updates notification tracking on recon_findings.
type Tracker struct {
	notifier            Notifier
	marker              FindingMarker
	renotifyEvery       time.Duration
	infraErrorThreshold int
	log                 *slog.Logger

	mu                sync.Mutex
	lastInfraNotified map[string]time.Time
	notifiedGroups    map[GroupKey]bool
}

// NewTracker constructs a Tracker with sensible defaults.
func NewTracker(notifier Notifier, marker FindingMarker, cfg TrackerConfig) *Tracker {
	if notifier == nil {
		notifier = NopNotifier{}
	}
	// Shadow mode (no notification destination configured) must never persist
	// delivery metadata, so enabling Slack later does not suppress live alerts
	// or emit recovery notices for incidents that were never posted.
	if _, isNop := notifier.(NopNotifier); isNop {
		marker = nil
	}
	if cfg.RenotifyEvery <= 0 {
		cfg.RenotifyEvery = 4 * time.Hour
	}
	if cfg.InfraErrorThreshold < 1 {
		cfg.InfraErrorThreshold = 3
	}
	lg := cfg.Logger
	if lg == nil {
		lg = slog.Default()
	}
	return &Tracker{
		notifier:            notifier,
		marker:              marker,
		renotifyEvery:       cfg.RenotifyEvery,
		infraErrorThreshold: cfg.InfraErrorThreshold,
		log:                 lg,
		lastInfraNotified:   make(map[string]time.Time),
		notifiedGroups:      make(map[GroupKey]bool),
	}
}

// ProcessRun evaluates open and newly-resolved findings after a successful check run.
func (t *Tracker) ProcessRun(ctx context.Context, checkName string, policy core.AlertingPolicy, res core.SaveRunResult, now time.Time) error {
	now = now.UTC()

	// Clear infra alert backoff on a successful run for this check.
	t.mu.Lock()
	delete(t.lastInfraNotified, checkName)
	t.mu.Unlock()

	warnHits := policy.AfterHitsWarning
	if warnHits < 1 {
		warnHits = 2
	}
	critHits := policy.AfterHitsCritical
	if critHits < 1 {
		critHits = 1
	}

	// Track every still-open group (regardless of debounce) so we only post
	// a recovery notice once ALL findings in a notified group are resolved.
	allOpenByGroup := make(map[GroupKey]int)
	eligibleByGroup := make(map[GroupKey][]core.Finding)

	for _, f := range res.OpenFindings {
		if f.State != core.FindingOpen {
			continue
		}
		key := groupKeyFor(f)
		allOpenByGroup[key]++
		if meetsHitThreshold(f, warnHits, critHits) {
			eligibleByGroup[key] = append(eligibleByGroup[key], f)
		}
	}

	var firstErr error

	// 1. Open / reminder notifications for eligible open groups.
	openKeys := sortedGroupKeys(eligibleByGroup)
	for _, key := range openKeys {
		findings := eligibleByGroup[key]
		shouldNotify, isReminder := t.evaluateGroupNotify(findings, now)
		if !shouldNotify {
			continue
		}

		grp := buildIncidentGroup(key, findings, isReminder, now)
		if err := t.notifier.NotifyIncident(ctx, grp); err != nil {
			t.log.Error("failed to send incident notification",
				"check", key.CheckName,
				"tenant_id", key.TenantID,
				"environment_id", key.EnvironmentID,
				"failed_hop", key.FailedHop,
				"error", err,
			)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		t.mu.Lock()
		t.notifiedGroups[key] = true
		t.mu.Unlock()

		if t.marker != nil {
			ids := make([]string, len(findings))
			for i, f := range findings {
				ids[i] = f.ID
			}
			if err := t.marker.MarkFindingsNotified(ctx, ids, now); err != nil {
				t.log.Error("failed to mark findings notified", "check", key.CheckName, "count", len(ids), "error", err)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}

	// 2. Recovery notifications for groups where all open findings have now resolved.
	// Group every resolved finding first and learn the group's notification
	// history from all of its rows, so the result does not depend on row order.
	allResolvedByGroup := make(map[GroupKey][]core.Finding)
	for _, f := range res.ResolvedFindings {
		key := groupKeyFor(f)
		allResolvedByGroup[key] = append(allResolvedByGroup[key], f)
		if f.NotifyCount > 0 {
			t.mu.Lock()
			t.notifiedGroups[key] = true
			t.mu.Unlock()
		}
	}
	resolvedByGroup := make(map[GroupKey][]core.Finding)
	for key, findings := range allResolvedByGroup {
		// Only announce recovery once the entire group has zero remaining open findings.
		if allOpenByGroup[key] > 0 {
			continue
		}
		t.mu.Lock()
		wasNotified := t.notifiedGroups[key]
		t.mu.Unlock()
		if !wasNotified {
			continue
		}
		resolvedByGroup[key] = findings
	}

	resolvedKeys := sortedGroupKeys(resolvedByGroup)
	for _, key := range resolvedKeys {
		grp := buildResolvedGroup(key, resolvedByGroup[key], now)
		if err := t.notifier.NotifyResolved(ctx, grp); err != nil {
			t.log.Error("failed to send recovery notification",
				"check", key.CheckName,
				"tenant_id", key.TenantID,
				"environment_id", key.EnvironmentID,
				"failed_hop", key.FailedHop,
				"error", err,
			)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		t.mu.Lock()
		delete(t.notifiedGroups, key)
		t.mu.Unlock()

		// Only after delivery succeeded: persist it so the notice is never re-offered.
		// A failed NotifyResolved above leaves the rows pending, and the runner offers
		// them again on the next tick (at-least-once delivery).
		if t.marker != nil {
			if err := t.marker.MarkRecoveryNotified(ctx, grp.Findings, now); err != nil {
				t.log.Error("failed to mark recovery notified",
					"check", key.CheckName,
					"count", len(grp.Findings),
					"error", err,
				)
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}

	return firstErr
}

// ReportInfraError sends a [RECON INFRA] warning when a check fails at least
// InfraErrorThreshold consecutive runs, rate-limited by RenotifyEvery.
func (t *Tracker) ReportInfraError(ctx context.Context, checkName string, consecutiveErrors int, err error, now time.Time) error {
	if consecutiveErrors < t.infraErrorThreshold || err == nil {
		return nil
	}
	now = now.UTC()

	t.mu.Lock()
	last, seen := t.lastInfraNotified[checkName]
	if seen && now.Sub(last) < t.renotifyEvery {
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()

	alert := InfraAlert{
		CheckName:         checkName,
		ConsecutiveErrors: consecutiveErrors,
		Error:             err.Error(),
		OccurredAt:        now,
	}
	if notifyErr := t.notifier.NotifyInfraError(ctx, alert); notifyErr != nil {
		return notifyErr
	}

	t.mu.Lock()
	t.lastInfraNotified[checkName] = now
	t.mu.Unlock()
	return nil
}

// SendDigest dispatches the daily summary digest.
func (t *Tracker) SendDigest(ctx context.Context, stats core.DigestStats, _ time.Time) error {
	return t.notifier.NotifyDigest(ctx, stats)
}

func groupKeyFor(f core.Finding) GroupKey {
	return GroupKey{
		CheckName:     f.CheckName,
		TenantID:      f.TenantID,
		EnvironmentID: f.EnvironmentID,
		FailedHop:     f.FailedHop,
	}
}

func meetsHitThreshold(f core.Finding, warnHits, critHits int) bool {
	if f.Severity == core.SeverityCritical {
		return f.ConsecutiveHits >= critHits
	}
	return f.ConsecutiveHits >= warnHits
}

func (t *Tracker) evaluateGroupNotify(findings []core.Finding, now time.Time) (shouldNotify bool, isReminder bool) {
	var latestNotified *time.Time
	for _, f := range findings {
		if f.NotifyCount > 0 && f.LastNotifiedAt != nil {
			if latestNotified == nil || f.LastNotifiedAt.After(*latestNotified) {
				cp := *f.LastNotifiedAt
				latestNotified = &cp
			}
		}
	}
	if latestNotified == nil {
		return true, false
	}
	if now.Sub(*latestNotified) >= t.renotifyEvery {
		return true, true
	}
	return false, false
}

func buildIncidentGroup(key GroupKey, findings []core.Finding, isReminder bool, now time.Time) IncidentGroup {
	sorted := make([]core.Finding, len(findings))
	copy(sorted, findings)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Severity.Rank() != sorted[j].Severity.Rank() {
			return sorted[i].Severity.Rank() > sorted[j].Severity.Rank()
		}
		if sorted[i].Verdict.Rank() != sorted[j].Verdict.Rank() {
			return sorted[i].Verdict.Rank() > sorted[j].Verdict.Rank()
		}
		li, lj := int64(-1), int64(-1)
		if sorted[i].LagMs != nil {
			li = *sorted[i].LagMs
		}
		if sorted[j].LagMs != nil {
			lj = *sorted[j].LagMs
		}
		if li != lj {
			return li > lj
		}
		di, dj := decimal.Zero, decimal.Zero
		if sorted[i].DriftValue != nil {
			di = sorted[i].DriftValue.Abs()
		}
		if sorted[j].DriftValue != nil {
			dj = sorted[j].DriftValue.Abs()
		}
		if !di.Equal(dj) {
			return di.GreaterThan(dj)
		}
		if !sorted[i].FirstSeenAt.Equal(sorted[j].FirstSeenAt) {
			return sorted[i].FirstSeenAt.Before(sorted[j].FirstSeenAt)
		}
		return sorted[i].EntityID < sorted[j].EntityID
	})

	grp := IncidentGroup{
		Key:           key,
		Verdict:       sorted[0].Verdict,
		Severity:      sorted[0].Severity,
		IsReminder:    isReminder,
		AffectedCount: len(sorted),
		Findings:      sorted,
		Now:           now,
	}

	for _, f := range sorted {
		if f.Verdict.Rank() > grp.Verdict.Rank() {
			grp.Verdict = f.Verdict
		}
		if f.Severity.Rank() > grp.Severity.Rank() {
			grp.Severity = f.Severity
		}
		if grp.OldestFirstSeen.IsZero() || f.FirstSeenAt.Before(grp.OldestFirstSeen) {
			grp.OldestFirstSeen = f.FirstSeenAt
		}
		if f.LagMs != nil && (grp.MaxLagMs == nil || *f.LagMs > *grp.MaxLagMs) {
			v := *f.LagMs
			grp.MaxLagMs = &v
		}
		if f.ActualValue != nil {
			if grp.WorstValue == nil || f.ActualValue.LessThan(*grp.WorstValue) {
				v := *f.ActualValue
				grp.WorstValue = &v
				grp.WorstValueCurrency = f.Currency
				if f.Currency != "" {
					grp.Currency = f.Currency
				}
			}
		}
		if f.DriftValue != nil {
			if grp.WorstDrift == nil || f.DriftValue.Abs().GreaterThan(grp.WorstDrift.Abs()) {
				v := *f.DriftValue
				grp.WorstDrift = &v
				grp.WorstDriftCurrency = f.Currency
			}
		}
		if grp.Currency == "" && f.Currency != "" {
			grp.Currency = f.Currency
		}
	}

	return grp
}

func buildResolvedGroup(key GroupKey, findings []core.Finding, now time.Time) ResolvedGroup {
	grp := ResolvedGroup{
		Key:           key,
		ResolvedCount: len(findings),
		Findings:      findings,
	}
	for _, f := range findings {
		if grp.FirstSeenAt.IsZero() || f.FirstSeenAt.Before(grp.FirstSeenAt) {
			grp.FirstSeenAt = f.FirstSeenAt
		}
		if f.ResolvedAt != nil && f.ResolvedAt.After(grp.ResolvedAt) {
			grp.ResolvedAt = *f.ResolvedAt
		}
	}
	if grp.ResolvedAt.IsZero() {
		grp.ResolvedAt = now
	}
	return grp
}

func sortedGroupKeys(m map[GroupKey][]core.Finding) []GroupKey {
	keys := make([]GroupKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].CheckName != keys[j].CheckName {
			return keys[i].CheckName < keys[j].CheckName
		}
		if keys[i].TenantID != keys[j].TenantID {
			return keys[i].TenantID < keys[j].TenantID
		}
		if keys[i].EnvironmentID != keys[j].EnvironmentID {
			return keys[i].EnvironmentID < keys[j].EnvironmentID
		}
		return keys[i].FailedHop < keys[j].FailedHop
	})
	return keys
}
