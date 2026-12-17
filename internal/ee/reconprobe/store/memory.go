package store

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type memLease struct {
	holderID   string
	acquiredAt time.Time
	expiresAt  time.Time
}

type memEvaluation struct {
	runID       string
	evaluatedAt time.Time
	eval        core.Evaluation
}

// MemoryStore is a thread-safe in-memory implementation of ReconStore for unit tests,
// local development, and --dry-run executions without Postgres.
type MemoryStore struct {
	mu           sync.RWMutex
	pingErr      error
	leases       map[string]memLease
	watermarks   map[string]time.Time
	runs         []core.RunSummary
	findings     map[string]*core.Finding // keyed by fingerprint
	findingsByID map[string]*core.Finding
	evaluations  []memEvaluation
	partitions   map[string]PartitionSpec
}

// NewMemoryStore returns an initialized MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		leases:       make(map[string]memLease),
		watermarks:   make(map[string]time.Time),
		findings:     make(map[string]*core.Finding),
		findingsByID: make(map[string]*core.Finding),
		partitions:   make(map[string]PartitionSpec),
	}
}

// SetPingError injects a ping failure for testing /healthz failure paths.
func (m *MemoryStore) SetPingError(err error) {
	m.mu.Lock()
	m.pingErr = err
	m.mu.Unlock()
}

// RecordedEvaluations returns a copy of all persisted evaluations (for test assertions).
func (m *MemoryStore) RecordedEvaluations() []core.Evaluation {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]core.Evaluation, len(m.evaluations))
	for i, e := range m.evaluations {
		out[i] = e.eval
	}
	return out
}

// AllRuns returns a copy of all recorded run summaries (for test assertions).
func (m *MemoryStore) AllRuns() []core.RunSummary {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]core.RunSummary, len(m.runs))
	copy(out, m.runs)
	return out
}

// PartitionNames returns the sorted list of active partitions in the memory store.
func (m *MemoryStore) PartitionNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.partitions))
	for name := range m.partitions {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (m *MemoryStore) Migrate(ctx context.Context) error {
	return m.EnsureMonthlyPartitions(ctx, time.Now().UTC(), 1)
}

func (m *MemoryStore) Ping(context.Context) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.pingErr
}

func (m *MemoryStore) Close() error { return nil }

func (m *MemoryStore) AcquireLease(_ context.Context, checkName, holderID string, ttl time.Duration, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now = now.UTC()
	if cur, ok := m.leases[checkName]; ok {
		if !cur.expiresAt.Before(now) && cur.holderID != holderID {
			return false, nil
		}
	}
	m.leases[checkName] = memLease{
		holderID:   holderID,
		acquiredAt: now,
		expiresAt:  now.Add(ttl),
	}
	return true, nil
}

func (m *MemoryStore) ReleaseLease(_ context.Context, checkName, holderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.leases[checkName]; ok && cur.holderID == holderID {
		delete(m.leases, checkName)
	}
	return nil
}

func (m *MemoryStore) GetWatermark(_ context.Context, checkName string) (time.Time, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ts, ok := m.watermarks[checkName]
	return ts, ok, nil
}

// SetWatermark seeds a watermark directly (useful in tests).
func (m *MemoryStore) SetWatermark(checkName string, ts time.Time) {
	m.mu.Lock()
	m.watermarks[checkName] = ts.UTC()
	m.mu.Unlock()
}

func (m *MemoryStore) ListOpenFindings(_ context.Context, checkName string) ([]core.Finding, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.listOpenLocked(checkName), nil
}

func (m *MemoryStore) listOpenLocked(checkName string) []core.Finding {
	out := make([]core.Finding, 0)
	for _, f := range m.findings {
		if f.CheckName == checkName && f.State == core.FindingOpen {
			out = append(out, cloneFinding(*f))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].FirstSeenAt.Equal(out[j].FirstSeenAt) {
			return out[i].FirstSeenAt.Before(out[j].FirstSeenAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *MemoryStore) SaveRunAndResults(_ context.Context, in core.SaveRunInput) (core.SaveRunResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if in.LeaseHolderID != "" {
		l, ok := m.leases[in.Run.CheckName]
		if !ok || l.holderID != in.LeaseHolderID || l.expiresAt.Before(now) {
			return core.SaveRunResult{}, ErrLeaseLost
		}
	}

	openByFP := make(map[string]struct{}, len(in.OpenEntities))
	for _, oe := range in.OpenEntities {
		if oe.Fingerprint != "" {
			openByFP[oe.Fingerprint] = struct{}{}
		}
	}

	var resolvedFPs []string
	resolvedSeen := make(map[string]struct{})

	for _, eval := range in.Evaluations {
		if eval.Verdict == core.VerdictOK && eval.Fingerprint != "" {
			if _, wasOpen := openByFP[eval.Fingerprint]; wasOpen {
				if _, dup := resolvedSeen[eval.Fingerprint]; !dup {
					resolvedSeen[eval.Fingerprint] = struct{}{}
					resolvedFPs = append(resolvedFPs, eval.Fingerprint)
				}
			}
		}

		if eval.Verdict != core.VerdictOK || eval.RecordHistory {
			m.evaluations = append(m.evaluations, memEvaluation{
				runID:       in.Run.RunID,
				evaluatedAt: now,
				eval:        cloneEvaluation(eval),
			})
		}

		if eval.Verdict != core.VerdictOK {
			sev := eval.Severity
			if sev == "" {
				sev = core.SeverityWarning
			}
			if existing, ok := m.findings[eval.Fingerprint]; ok {
				existing.Verdict = eval.Verdict
				existing.Severity = sev
				existing.FailedHop = eval.FailedHop
				existing.LagMs = cloneInt64Ptr(eval.LagMs)
				existing.ExpectedValue = cloneDecPtr(eval.ExpectedValue)
				existing.ActualValue = cloneDecPtr(eval.ActualValue)
				existing.DriftValue = cloneDecPtr(eval.DriftValue)
				existing.AmountAtRisk = cloneDecPtr(eval.AmountAtRisk)
				existing.Currency = eval.Currency
				existing.Hops = cloneHops(eval.Hops)
				existing.LastSeenAt = now
				switch existing.State {
				case core.FindingMuted:
					existing.ConsecutiveHits++
				case core.FindingResolved:
					existing.State = core.FindingOpen
					existing.ConsecutiveHits = 1
					existing.FirstSeenAt = now
					existing.ResolvedAt = nil
					existing.LastNotifiedAt = nil
					existing.NotifyCount = 0
					existing.RecoveryNotifiedAt = nil
				default:
					existing.ConsecutiveHits++
				}
			} else {
				f := &core.Finding{
					ID:              "fnd_" + uuid.NewString(),
					CheckName:       eval.CheckName,
					Fingerprint:     eval.Fingerprint,
					TenantID:        eval.TenantID,
					EnvironmentID:   eval.EnvironmentID,
					CustomerID:      eval.CustomerID,
					EntityType:      eval.EntityType,
					EntityID:        eval.EntityID,
					Verdict:         eval.Verdict,
					Severity:        sev,
					FailedHop:       eval.FailedHop,
					LagMs:           cloneInt64Ptr(eval.LagMs),
					ExpectedValue:   cloneDecPtr(eval.ExpectedValue),
					ActualValue:     cloneDecPtr(eval.ActualValue),
					DriftValue:      cloneDecPtr(eval.DriftValue),
					AmountAtRisk:    cloneDecPtr(eval.AmountAtRisk),
					Currency:        eval.Currency,
					Hops:            cloneHops(eval.Hops),
					State:           core.FindingOpen,
					ConsecutiveHits: 1,
					FirstSeenAt:     now,
					LastSeenAt:      now,
				}
				m.findings[eval.Fingerprint] = f
				m.findingsByID[f.ID] = f
			}
		}
	}

	// Resolve open findings after applying all upserts to match PostgresStore.SaveRunAndResults.
	var resolved []core.Finding
	for _, fp := range resolvedFPs {
		if f, ok := m.findings[fp]; ok && f.CheckName == in.Run.CheckName && f.State == core.FindingOpen {
			f.State = core.FindingResolved
			t := now
			f.ResolvedAt = &t
			resolved = append(resolved, cloneFinding(*f))
		}
	}

	m.runs = append(m.runs, in.Run)

	if in.AdvanceWatermark && in.Run.Status == core.RunStatusOK {
		m.watermarks[in.Run.CheckName] = in.NewWatermark.UTC()
	}

	var openFindings []core.Finding
	if in.Run.Status == core.RunStatusOK {
		openFindings = m.listOpenLocked(in.Run.CheckName)
	}

	return core.SaveRunResult{
		OpenFindings:     openFindings,
		ResolvedFindings: resolved,
	}, nil
}

// ListPendingRecoveries mirrors PostgresStore.ListPendingRecoveries.
func (m *MemoryStore) ListPendingRecoveries(_ context.Context, checkName string, notBefore time.Time, limit int) ([]core.Finding, error) {
	if limit < 1 {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	notBefore = notBefore.UTC()
	type groupKey struct{ tenant, env, hop string }
	keyOf := func(f *core.Finding) groupKey { return groupKey{f.TenantID, f.EnvironmentID, f.FailedHop} }

	blocked := make(map[groupKey]bool)
	for _, f := range m.findings {
		if f.CheckName == checkName && f.State == core.FindingOpen {
			blocked[keyOf(f)] = true
		}
	}
	type group struct {
		key    groupKey
		oldest time.Time
		rows   []core.Finding
	}
	byKey := make(map[groupKey]*group)
	for _, f := range m.findings {
		if f.CheckName != checkName || f.State != core.FindingResolved || f.NotifyCount < 1 ||
			f.RecoveryNotifiedAt != nil || f.ResolvedAt == nil || f.ResolvedAt.Before(notBefore) || blocked[keyOf(f)] {
			continue
		}
		g := byKey[keyOf(f)]
		if g == nil {
			g = &group{key: keyOf(f), oldest: *f.ResolvedAt}
			byKey[g.key] = g
		}
		if f.ResolvedAt.Before(g.oldest) {
			g.oldest = *f.ResolvedAt
		}
		g.rows = append(g.rows, cloneFinding(*f))
	}
	groups := make([]*group, 0, len(byKey))
	for _, g := range byKey {
		sort.Slice(g.rows, func(i, j int) bool {
			if !g.rows[i].ResolvedAt.Equal(*g.rows[j].ResolvedAt) {
				return g.rows[i].ResolvedAt.Before(*g.rows[j].ResolvedAt)
			}
			return g.rows[i].ID < g.rows[j].ID
		})
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if !a.oldest.Equal(b.oldest) {
			return a.oldest.Before(b.oldest)
		}
		if a.key.tenant != b.key.tenant {
			return a.key.tenant < b.key.tenant
		}
		if a.key.env != b.key.env {
			return a.key.env < b.key.env
		}
		return a.key.hop < b.key.hop
	})
	var out []core.Finding
	for _, g := range groups {
		// Whole groups only; a lone group larger than limit is still returned whole.
		if len(out) > 0 && len(out)+len(g.rows) > limit {
			break
		}
		out = append(out, g.rows...)
	}
	return out, nil
}

// MarkRecoveryNotified mirrors PostgresStore.MarkRecoveryNotified.
func (m *MemoryStore) MarkRecoveryNotified(_ context.Context, findings []core.Finding, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := at.UTC()
	for _, d := range findings {
		f, ok := m.findingsByID[d.ID]
		if ok && f.State == core.FindingResolved && d.ResolvedAt != nil && f.ResolvedAt != nil && f.ResolvedAt.Equal(*d.ResolvedAt) {
			cp := t
			f.RecoveryNotifiedAt = &cp
		}
	}
	return nil
}

func (m *MemoryStore) MarkFindingsNotified(_ context.Context, findingIDs []string, notifiedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := notifiedAt.UTC()
	for _, id := range findingIDs {
		if f, ok := m.findingsByID[id]; ok {
			cp := t
			f.LastNotifiedAt = &cp
			f.NotifyCount++
		}
	}
	return nil
}

func (m *MemoryStore) GetLatestRuns(_ context.Context) (map[string]core.RunSummary, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]core.RunSummary)
	for _, r := range m.runs {
		if prev, ok := out[r.CheckName]; !ok || !r.StartedAt.Before(prev.StartedAt) {
			out[r.CheckName] = r
		}
	}
	return out, nil
}

func (m *MemoryStore) CountOpenFindingsByCheck(_ context.Context) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]int)
	for _, f := range m.findings {
		if f.State == core.FindingOpen {
			out[f.CheckName]++
		}
	}
	return out, nil
}

func (m *MemoryStore) GetDigestStats(_ context.Context, since, until time.Time) (core.DigestStats, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	since, until = since.UTC(), until.UTC()

	stats := core.DigestStats{
		WindowStart: since,
		WindowEnd:   until,
	}
	byCheck := make(map[string]*core.DigestCheckStats)
	getCheck := func(name string) *core.DigestCheckStats {
		cs, ok := byCheck[name]
		if !ok {
			cs = &core.DigestCheckStats{CheckName: name}
			byCheck[name] = cs
		}
		return cs
	}

	for _, r := range m.runs {
		if r.StartedAt.Before(since) || !r.StartedAt.Before(until) {
			continue
		}
		cs := getCheck(r.CheckName)
		cs.Runs++
		stats.TotalRuns++
		if r.Status == core.RunStatusError {
			cs.FailedRuns++
			stats.FailedRuns++
		}
		cs.Evaluations += r.EvaluatedCount
		stats.TotalEvaluations += r.EvaluatedCount
	}

	for _, f := range m.findings {
		if f.State == core.FindingOpen {
			getCheck(f.CheckName).OpenFindings++
			stats.OpenFindings++
		}
		if f.State == core.FindingResolved && f.ResolvedAt != nil {
			if !f.ResolvedAt.Before(since) && f.ResolvedAt.Before(until) {
				getCheck(f.CheckName).ResolvedInWindow++
				stats.ResolvedInWindow++
			}
		}
	}

	var lags []int64
	for _, ev := range m.evaluations {
		if ev.evaluatedAt.Before(since) || !ev.evaluatedAt.Before(until) {
			continue
		}
		if ev.eval.LagMs != nil {
			lags = append(lags, *ev.eval.LagMs)
		}
		if ev.eval.DriftValue != nil {
			if stats.WorstDrift == nil || ev.eval.DriftValue.Abs().GreaterThan(stats.WorstDrift.Abs()) {
				d := *ev.eval.DriftValue
				stats.WorstDrift = &d
				stats.WorstDriftCurrency = ev.eval.Currency
			}
		}
	}
	if len(lags) > 0 {
		sort.Slice(lags, func(i, j int) bool { return lags[i] < lags[j] })
		p50 := percentileInt64(lags, 0.50)
		p95 := percentileInt64(lags, 0.95)
		stats.P50LagMs = &p50
		stats.P95LagMs = &p95
	}

	names := make([]string, 0, len(byCheck))
	for k := range byCheck {
		names = append(names, k)
	}
	sort.Strings(names)
	stats.ByCheck = make([]core.DigestCheckStats, 0, len(names))
	for _, k := range names {
		stats.ByCheck = append(stats.ByCheck, *byCheck[k])
	}

	return stats, nil
}

func (m *MemoryStore) EnsureMonthlyPartitions(_ context.Context, now time.Time, monthsAhead int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, spec := range PartitionsToCreate(now, monthsAhead) {
		m.partitions[spec.Name] = spec
	}
	return nil
}

func (m *MemoryStore) DropOldPartitions(_ context.Context, now time.Time, retentionMonths int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing := make([]string, 0, len(m.partitions))
	for name := range m.partitions {
		existing = append(existing, name)
	}
	toDrop := PartitionsToDrop(existing, now, retentionMonths)
	dropSet := make(map[string]struct{}, len(toDrop))
	for _, name := range toDrop {
		delete(m.partitions, name)
		dropSet[name] = struct{}{}
	}
	if len(dropSet) > 0 {
		kept := m.evaluations[:0]
		for _, rec := range m.evaluations {
			part := PartitionName(rec.evaluatedAt.UTC().Year(), rec.evaluatedAt.UTC().Month())
			if _, dropped := dropSet[part]; !dropped {
				kept = append(kept, rec)
			}
		}
		m.evaluations = kept
	}
	return toDrop, nil
}

func (m *MemoryStore) PruneResolvedFindings(_ context.Context, olderThan time.Time, batchSize int) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if batchSize <= 0 {
		batchSize = 1000
	}
	olderThan = olderThan.UTC()
	var pruned int64
	for fp, f := range m.findings {
		if int(pruned) >= batchSize {
			break
		}
		if f.State == core.FindingResolved && f.ResolvedAt != nil && f.ResolvedAt.Before(olderThan) {
			delete(m.findings, fp)
			delete(m.findingsByID, f.ID)
			pruned++
		}
	}
	return pruned, nil
}

func percentileInt64(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	pos := p * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return int64(math.Round(float64(sorted[lo])*(1-frac) + float64(sorted[hi])*frac))
}

func cloneFinding(f core.Finding) core.Finding {
	f.LagMs = cloneInt64Ptr(f.LagMs)
	f.ExpectedValue = cloneDecPtr(f.ExpectedValue)
	f.ActualValue = cloneDecPtr(f.ActualValue)
	f.DriftValue = cloneDecPtr(f.DriftValue)
	f.AmountAtRisk = cloneDecPtr(f.AmountAtRisk)
	f.Hops = cloneHops(f.Hops)
	if f.ResolvedAt != nil {
		t := *f.ResolvedAt
		f.ResolvedAt = &t
	}
	if f.LastNotifiedAt != nil {
		t := *f.LastNotifiedAt
		f.LastNotifiedAt = &t
	}
	if f.RecoveryNotifiedAt != nil {
		t := *f.RecoveryNotifiedAt
		f.RecoveryNotifiedAt = &t
	}
	return f
}

func cloneEvaluation(e core.Evaluation) core.Evaluation {
	e.LagMs = cloneInt64Ptr(e.LagMs)
	e.ExpectedValue = cloneDecPtr(e.ExpectedValue)
	e.ActualValue = cloneDecPtr(e.ActualValue)
	e.DriftValue = cloneDecPtr(e.DriftValue)
	e.AmountAtRisk = cloneDecPtr(e.AmountAtRisk)
	e.Hops = cloneHops(e.Hops)
	if e.ExpectedAt != nil {
		t := *e.ExpectedAt
		e.ExpectedAt = &t
	}
	if e.ActualAt != nil {
		t := *e.ActualAt
		e.ActualAt = &t
	}
	return e
}

func cloneHops(hops []core.Hop) []core.Hop {
	if hops == nil {
		return nil
	}
	out := make([]core.Hop, len(hops))
	for i, h := range hops {
		out[i] = h
		out[i].LagMs = cloneInt64Ptr(h.LagMs)
		if h.ObservedAt != nil {
			t := *h.ObservedAt
			out[i].ObservedAt = &t
		}
		if h.Metadata != nil {
			cp := make(map[string]any, len(h.Metadata))
			for k, v := range h.Metadata {
				cp[k] = v
			}
			out[i].Metadata = cp
		}
	}
	return out
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneDecPtr(d *decimal.Decimal) *decimal.Decimal {
	if d == nil {
		return nil
	}
	cp := *d
	return &cp
}
