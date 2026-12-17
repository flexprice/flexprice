package core_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/store"
)

type fakeCheck struct {
	name   string
	policy core.Policy
	fn     func(ctx context.Context, w core.Window, src sources.Sources) ([]core.Evaluation, error)
}

func (f *fakeCheck) Name() string               { return f.name }
func (f *fakeCheck) DefaultPolicy() core.Policy { return f.policy }
func (f *fakeCheck) Run(ctx context.Context, w core.Window, src sources.Sources) ([]core.Evaluation, error) {
	return f.fn(ctx, w, src)
}

type fakeIncidentHandler struct {
	mu          sync.Mutex
	runResults  []core.SaveRunResult
	infraErrors []struct {
		check string
		count int
		err   error
	}
	digests []core.DigestStats
}

func (f *fakeIncidentHandler) ProcessRun(_ context.Context, _ string, _ core.AlertingPolicy, res core.SaveRunResult, _ time.Time) error {
	f.mu.Lock()
	f.runResults = append(f.runResults, res)
	f.mu.Unlock()
	return nil
}

func (f *fakeIncidentHandler) ReportInfraError(_ context.Context, checkName string, consecutive int, err error, _ time.Time) error {
	f.mu.Lock()
	f.infraErrors = append(f.infraErrors, struct {
		check string
		count int
		err   error
	}{check: checkName, count: consecutive, err: err})
	f.mu.Unlock()
	return nil
}

func (f *fakeIncidentHandler) SendDigest(_ context.Context, stats core.DigestStats, _ time.Time) error {
	f.mu.Lock()
	f.digests = append(f.digests, stats)
	f.mu.Unlock()
	return nil
}

func TestRunnerWindowedLifecycleAndCatchupClamping(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	inc := &fakeIncidentHandler{}

	now := time.Date(2026, time.December, 16, 14, 20, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	var seenWindows []core.Window
	chk := &fakeCheck{
		name: "wallet_alerts",
		policy: core.Policy{
			Enabled:         true,
			UseWatermark:    true,
			Interval:        5 * time.Minute,
			Grace:           10 * time.Minute,
			Overlap:         5 * time.Minute,
			MaxCatchupSpan:  2 * time.Hour,
			InitialLookback: 15 * time.Minute,
			Timeout:         1 * time.Minute,
		},
		fn: func(_ context.Context, w core.Window, _ sources.Sources) ([]core.Evaluation, error) {
			seenWindows = append(seenWindows, w)
			return []core.Evaluation{
				{
					TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w1",
					Fingerprint: "fp_ok_steady", Verdict: core.VerdictOK, RecordHistory: false,
				},
				{
					TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w2",
					Fingerprint: "fp_ok_hist", Verdict: core.VerdictOK, RecordHistory: true,
				},
			}, nil
		},
	}

	reg := core.NewRegistry()
	if err := reg.Register(chk); err != nil {
		t.Fatalf("Register: %v", err)
	}

	runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, inc, core.RunnerConfig{
		HolderID: "runner-1",
		Now:      clock,
	})

	// Tick 1: No watermark -> cursor initialized to now - grace (14:10) - initialLookback (15m) = 13:55.
	// Window should be [cursor - overlap (13:50), 14:10].
	summary, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{})
	if err != nil {
		t.Fatalf("RunOnce #1: %v", err)
	}
	if summary.Status != core.RunStatusOK || summary.EvaluatedCount != 2 || summary.OKCount != 2 {
		t.Fatalf("unexpected summary #1: %+v", summary)
	}
	wantStart1 := time.Date(2026, 12, 16, 13, 50, 0, 0, time.UTC)
	wantEnd1 := time.Date(2026, 12, 16, 14, 10, 0, 0, time.UTC)
	if !seenWindows[0].Start.Equal(wantStart1) || !seenWindows[0].End.Equal(wantEnd1) {
		t.Fatalf("tick 1 window = [%v, %v], want [%v, %v]", seenWindows[0].Start, seenWindows[0].End, wantStart1, wantEnd1)
	}
	// Only RecordHistory=true evaluation persisted.
	if got := len(st.RecordedEvaluations()); got != 1 {
		t.Fatalf("expected 1 persisted evaluation, got %d", got)
	}
	wm, found, _ := st.GetWatermark(ctx, "wallet_alerts")
	if !found || !wm.Equal(wantEnd1) {
		t.Fatalf("watermark after tick 1 = (%v, %v), want %v", wm, found, wantEnd1)
	}

	// Tick 2 at exact same time -> windowEnd <= cursor -> skipped cleanly (no extra check run).
	if _, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{}); err != nil {
		t.Fatalf("RunOnce #2 (skip): %v", err)
	}
	if len(seenWindows) != 1 {
		t.Fatalf("expected tick 2 to skip when windowEnd <= cursor, got %d runs", len(seenWindows))
	}

	// Simulate 5h downtime -> now = 19:20 (graceEnd = 19:10).
	// Catchup must clamp windowEnd to cursor (14:10) + MaxCatchupSpan (2h) = 16:10.
	now = now.Add(5 * time.Hour)
	if _, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{}); err != nil {
		t.Fatalf("RunOnce #3 (clamped catchup): %v", err)
	}
	wantStart3 := wantEnd1.Add(-5 * time.Minute) // 14:05
	wantEnd3 := wantEnd1.Add(2 * time.Hour)      // 16:10
	if len(seenWindows) != 2 || !seenWindows[1].Start.Equal(wantStart3) || !seenWindows[1].End.Equal(wantEnd3) {
		t.Fatalf("clamped window = %+v, want [%v, %v]", seenWindows[1], wantStart3, wantEnd3)
	}
	wm, _, _ = st.GetWatermark(ctx, "wallet_alerts")
	if !wm.Equal(wantEnd3) {
		t.Fatalf("watermark after clamped catchup = %v, want %v", wm, wantEnd3)
	}
}

func TestRunnerSweepModeAndAutoResolution(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	inc := &fakeIncidentHandler{}

	now := time.Date(2026, time.December, 16, 15, 0, 0, 0, time.UTC)
	tick := 0
	var capturedOpenCount int

	chk := &fakeCheck{
		name: "credit_expiry",
		policy: core.Policy{
			Enabled:      true,
			UseWatermark: false,
			Interval:     15 * time.Minute,
			Timeout:      1 * time.Minute,
		},
		fn: func(_ context.Context, w core.Window, _ sources.Sources) ([]core.Evaluation, error) {
			tick++
			if !w.Start.IsZero() {
				t.Errorf("sweep mode expected zero Window.Start, got %v", w.Start)
			}
			capturedOpenCount = len(w.OpenEntities)
			if tick == 1 {
				return []core.Evaluation{
					{
						TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w_exp",
						Fingerprint: "credit_expiry:t1:env1:w_exp", Verdict: core.VerdictMissed,
						Severity: core.SeverityCritical, FailedHop: "credits_expired",
					},
				}, nil
			}
			// Tick 2 resolves the open entity.
			return []core.Evaluation{
				{
					TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w_exp",
					Fingerprint: "credit_expiry:t1:env1:w_exp", Verdict: core.VerdictOK, RecordHistory: true,
				},
			}, nil
		},
	}

	reg := core.NewRegistry()
	_ = reg.Register(chk)
	runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, inc, core.RunnerConfig{
		Now: func() time.Time { return now },
	})

	if _, _, err := runner.RunOnce(ctx, "credit_expiry", core.RunOnceOptions{}); err != nil {
		t.Fatalf("sweep tick 1: %v", err)
	}
	if _, found, _ := st.GetWatermark(ctx, "credit_expiry"); found {
		t.Fatal("sweep mode should not persist a watermark")
	}
	if err := st.MarkFindingsNotified(ctx, []string{inc.runResults[0].OpenFindings[0].ID}, now); err != nil {
		t.Fatalf("MarkFindingsNotified: %v", err)
	}

	now = now.Add(15 * time.Minute)
	if _, _, err := runner.RunOnce(ctx, "credit_expiry", core.RunOnceOptions{}); err != nil {
		t.Fatalf("sweep tick 2: %v", err)
	}
	if capturedOpenCount != 1 {
		t.Fatalf("expected 1 open entity passed into tick 2, got %d", capturedOpenCount)
	}
	if len(inc.runResults) != 2 || len(inc.runResults[1].ResolvedFindings) != 1 {
		t.Fatalf("expected 1 resolved finding reported on tick 2, got %+v", inc.runResults)
	}
}

func TestRunnerPanicRecoveryAndErrorDoesNotAdvanceWatermark(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	inc := &fakeIncidentHandler{}

	base := time.Date(2026, time.December, 16, 16, 0, 0, 0, time.UTC)
	st.SetWatermark("flaky_check", base.Add(-20*time.Minute))

	mode := "panic"
	chk := &fakeCheck{
		name: "flaky_check",
		policy: core.Policy{
			Enabled:        true,
			UseWatermark:   true,
			Interval:       5 * time.Minute,
			Grace:          5 * time.Minute,
			MaxCatchupSpan: 1 * time.Hour,
			Timeout:        1 * time.Minute,
		},
		fn: func(_ context.Context, _ core.Window, _ sources.Sources) ([]core.Evaluation, error) {
			if mode == "panic" {
				panic("nil pointer boom")
			}
			return nil, errors.New("clickhouse timeout")
		},
	}

	reg := core.NewRegistry()
	_ = reg.Register(chk)
	runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, inc, core.RunnerConfig{
		HolderID: "holder-1",
		Now:      func() time.Time { return base },
	})

	// 1. Panic is recovered cleanly.
	sum, _, err := runner.RunOnce(ctx, "flaky_check", core.RunOnceOptions{})
	if err == nil || !strings.Contains(err.Error(), "panic in check") {
		t.Fatalf("expected panic error, got %v", err)
	}
	if sum.Status != core.RunStatusError {
		t.Fatalf("expected RunStatusError, got %q", sum.Status)
	}

	// Watermark must remain unchanged.
	wm, _, _ := st.GetWatermark(ctx, "flaky_check")
	if !wm.Equal(base.Add(-20 * time.Minute)) {
		t.Fatalf("watermark advanced despite panic: %v", wm)
	}

	// Lease must have been released so a second run can acquire it.
	mode = "err"
	_, _, err = runner.RunOnce(ctx, "flaky_check", core.RunOnceOptions{})
	if err == nil || !strings.Contains(err.Error(), "clickhouse timeout") {
		t.Fatalf("expected clickhouse error, got %v", err)
	}
	if len(inc.infraErrors) != 2 || inc.infraErrors[1].count != 2 {
		t.Fatalf("expected 2 consecutive infra errors, got %+v", inc.infraErrors)
	}
}

func TestRunnerLeaseContentionAndDryRunAndBackfill(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	inc := &fakeIncidentHandler{}

	now := time.Date(2026, time.December, 16, 17, 0, 0, 0, time.UTC)
	called := 0
	chk := &fakeCheck{
		name: "wallet_alerts",
		policy: core.Policy{
			Enabled:        true,
			UseWatermark:   true,
			Interval:       5 * time.Minute,
			Grace:          10 * time.Minute,
			MaxCatchupSpan: 2 * time.Hour,
			Timeout:        1 * time.Minute,
		},
		fn: func(_ context.Context, _ core.Window, _ sources.Sources) ([]core.Evaluation, error) {
			called++
			return []core.Evaluation{
				{
					TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w1",
					Fingerprint: "fp_1", Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "event_persisted",
				},
			}, nil
		},
	}

	reg := core.NewRegistry()
	_ = reg.Register(chk)
	runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, inc, core.RunnerConfig{
		HolderID: "holder-a",
		Now:      func() time.Time { return now },
	})

	// Another runner holds the lease -> normal tick skips.
	if ok, _ := st.AcquireLease(ctx, "wallet_alerts", "holder-other", 2*time.Minute, now); !ok {
		t.Fatal("failed to pre-acquire lease")
	}
	skippedSummary, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{})
	if err != nil {
		t.Fatalf("RunOnce under contention: %v", err)
	}
	if skippedSummary.Status != core.RunStatusSkipped {
		t.Fatalf("expected status %q under contention, got %q", core.RunStatusSkipped, skippedSummary.Status)
	}
	if called != 0 {
		t.Fatalf("expected check not to run when lease is held, called=%d", called)
	}

	// DryRun bypasses lease, skips persistence, and skips incident notifications.
	from := now.Add(-1 * time.Hour)
	to := now.Add(-30 * time.Minute)
	sum, evals, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{From: &from, To: &to, DryRun: true})
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if called != 1 || len(evals) != 1 || sum.MissedCount != 1 {
		t.Fatalf("unexpected dry run result: called=%d evals=%d sum=%+v", called, len(evals), sum)
	}
	if len(st.AllRuns()) != 0 || len(inc.runResults) != 0 {
		t.Fatalf("dry run must not persist or notify: runs=%d inc=%d", len(st.AllRuns()), len(inc.runResults))
	}

	// Release lease and run explicit backfill -> persists findings/run, does NOT overwrite live watermark.
	_ = st.ReleaseLease(ctx, "wallet_alerts", "holder-other")
	liveWM := now.Add(-10 * time.Minute)
	st.SetWatermark("wallet_alerts", liveWM)
	if _, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{From: &from, To: &to}); err != nil {
		t.Fatalf("explicit backfill: %v", err)
	}
	wm, _, _ := st.GetWatermark(ctx, "wallet_alerts")
	if !wm.Equal(liveWM) {
		t.Fatalf("explicit backfill modified live watermark: got %v, want %v", wm, liveWM)
	}

	// SkipWatermark prevents advancing the shared watermark (used by --tenant runs).
	oldWM := now.Add(-30 * time.Minute)
	st.SetWatermark("wallet_alerts", oldWM)
	if _, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{SkipWatermark: true}); err != nil {
		t.Fatalf("SkipWatermark run: %v", err)
	}
	wm, _, _ = st.GetWatermark(ctx, "wallet_alerts")
	if !wm.Equal(oldWM) {
		t.Fatalf("SkipWatermark modified live watermark: got %v, want %v", wm, oldWM)
	}
}

// stampedStore records the wall-clock instant of lease acquisition and of finding
// discovery (which runs after the lease), so the deadline test needs no real waiting.
type stampedStore struct {
	*store.MemoryStore
	leaseAt, discoveredAt                 time.Time
	leaseHasDeadline, discoverHasDeadline bool
}

func (s *stampedStore) AcquireLease(ctx context.Context, checkName, holderID string, ttl time.Duration, now time.Time) (bool, error) {
	s.leaseAt = time.Now()
	_, s.leaseHasDeadline = ctx.Deadline()
	return s.MemoryStore.AcquireLease(ctx, checkName, holderID, ttl, now)
}

func (s *stampedStore) ListOpenFindings(ctx context.Context, checkName string) ([]core.Finding, error) {
	s.discoveredAt = time.Now()
	_, s.discoverHasDeadline = ctx.Deadline()
	return s.MemoryStore.ListOpenFindings(ctx, checkName)
}

func TestRunnerCheckDeadlineStartsAtLeaseAcquisition(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
	}{
		{"short timeout", time.Minute},
		{"long timeout", time.Hour},
		{"default timeout", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &stampedStore{MemoryStore: store.NewMemoryStore()}
			var deadline time.Time
			chk := &fakeCheck{
				name:   "wallet_alerts",
				policy: core.Policy{Enabled: true, Timeout: tt.timeout},
				fn: func(ctx context.Context, _ core.Window, _ sources.Sources) ([]core.Evaluation, error) {
					var ok bool
					if deadline, ok = ctx.Deadline(); !ok {
						t.Error("check context has no deadline")
					}
					return nil, nil
				},
			}
			reg := core.NewRegistry()
			_ = reg.Register(chk)
			runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, nil, core.RunnerConfig{HolderID: "holder-a"})
			if _, _, err := runner.RunOnce(context.Background(), "wallet_alerts", core.RunOnceOptions{}); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			wantTimeout := tt.timeout
			if wantTimeout <= 0 {
				wantTimeout = 2 * time.Minute
			}
			if !st.leaseHasDeadline || !st.discoverHasDeadline {
				t.Fatalf("expected setup calls to carry tick deadline (lease=%v discover=%v)", st.leaseHasDeadline, st.discoverHasDeadline)
			}
			if st.discoveredAt.Before(st.leaseAt) {
				t.Fatalf("discovery (%v) ran before lease acquisition (%v)", st.discoveredAt, st.leaseAt)
			}
			// The budget is anchored at or before lease acquisition, so setup latency
			// (discovery) can only shrink it and never extends it past the fenced lease.
			if start := deadline.Add(-wantTimeout); start.After(st.leaseAt) {
				t.Fatalf("check deadline anchored %v after lease acquisition", start.Sub(st.leaseAt))
			}
		})
	}
	// Whole-group selection under RecoveryBatchLimit: when older group A fills the batch,
	// group B's freshly resolved row must not be emitted without B's older pending row.
	t.Run("whole group recovery defers omitted group", func(t *testing.T) {
		ctx := context.Background()
		st := store.NewMemoryStore()
		inc := &fakeIncidentHandler{}
		base := time.Date(2026, time.December, 16, 16, 0, 0, 0, time.UTC)
		now := base

		makeEval := func(tenant, fp string, verdict core.Verdict) core.Evaluation {
			return core.Evaluation{
				CheckName: "chk", TenantID: tenant, EnvironmentID: "env1",
				EntityType: "wallet", EntityID: fp, Fingerprint: fp,
				Verdict: verdict, Severity: core.SeverityCritical, FailedHop: "hop",
			}
		}
		openRes, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
			Run: core.RunSummary{RunID: "r1", CheckName: "chk", Status: core.RunStatusOK, StartedAt: base, FinishedAt: base},
			Evaluations: []core.Evaluation{
				makeEval("tA", "a1", core.VerdictMissed),
				makeEval("tB", "b1", core.VerdictMissed),
				makeEval("tB", "b2", core.VerdictMissed),
			},
			Now: base,
		})
		if err != nil {
			t.Fatalf("seed open: %v", err)
		}
		var ids []string
		for _, f := range openRes.OpenFindings {
			ids = append(ids, f.ID)
		}
		if err := st.MarkFindingsNotified(ctx, ids, base); err != nil {
			t.Fatalf("MarkFindingsNotified: %v", err)
		}
		// Resolve a1 (group A) and b1 (group B) earlier; b2 stays open so B is not ready yet.
		now = base.Add(time.Minute)
		if _, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
			Run: core.RunSummary{RunID: "r2", CheckName: "chk", Status: core.RunStatusOK, StartedAt: now, FinishedAt: now},
			OpenEntities: []core.OpenEntityRef{
				{Fingerprint: "a1"}, {Fingerprint: "b1"},
			},
			Evaluations: []core.Evaluation{
				makeEval("tA", "a1", core.VerdictOK),
				makeEval("tB", "b1", core.VerdictOK),
			},
			Now: now,
		}); err != nil {
			t.Fatalf("resolve a1,b1: %v", err)
		}

		// Next tick resolves b2 with RecoveryBatchLimit=1: only group A (a1) is returned, not partial b2.
		now = base.Add(2 * time.Minute)
		chk := &fakeCheck{
			name:   "chk",
			policy: core.Policy{Enabled: true, Timeout: time.Minute},
			fn: func(context.Context, core.Window, sources.Sources) ([]core.Evaluation, error) {
				return []core.Evaluation{makeEval("tB", "b2", core.VerdictOK)}, nil
			},
		}
		reg := core.NewRegistry()
		_ = reg.Register(chk)
		runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, inc, core.RunnerConfig{
			Now:                func() time.Time { return now },
			RecoveryBatchLimit: 1,
		})
		if _, _, err := runner.RunOnce(ctx, "chk", core.RunOnceOptions{}); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if len(inc.runResults) != 1 || len(inc.runResults[0].ResolvedFindings) != 1 || inc.runResults[0].ResolvedFindings[0].Fingerprint != "a1" {
			t.Fatalf("expected only whole group A [a1], got %+v", inc.runResults)
		}
	})
}

func TestRunnerHealthFreshness(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()

	now := time.Date(2026, time.December, 16, 18, 0, 0, 0, time.UTC)
	reg := core.NewRegistry()
	_ = reg.Register(&fakeCheck{
		name:   "enabled_chk",
		policy: core.Policy{Enabled: true, Interval: 5 * time.Minute, Timeout: 1 * time.Minute},
		fn:     func(context.Context, core.Window, sources.Sources) ([]core.Evaluation, error) { return nil, nil },
	})
	_ = reg.Register(&fakeCheck{
		name:   "disabled_chk",
		policy: core.Policy{Enabled: false, Interval: 5 * time.Minute},
		fn:     func(context.Context, core.Window, sources.Sources) ([]core.Evaluation, error) { return nil, nil },
	})

	runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, nil, core.RunnerConfig{
		Now: func() time.Time { return now },
	})

	// Within startup grace (<= 15m) -> healthy.
	now = now.Add(10 * time.Minute)
	if _, healthy := runner.Health(ctx); !healthy {
		t.Fatal("expected healthy during startup grace")
	}

	// Past 3*interval (16m) with no run -> unhealthy.
	now = now.Add(6 * time.Minute)
	checks, healthy := runner.Health(ctx)
	if healthy {
		t.Fatalf("expected unhealthy after startup grace without run: %+v", checks)
	}

	// Run completes -> healthy again.
	if _, _, err := runner.RunOnce(ctx, "enabled_chk", core.RunOnceOptions{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if _, healthy := runner.Health(ctx); !healthy {
		t.Fatal("expected healthy immediately after run")
	}

	// Advance 16m past last run -> stale -> unhealthy.
	now = now.Add(16 * time.Minute)
	if _, healthy := runner.Health(ctx); healthy {
		t.Fatal("expected unhealthy when heartbeat exceeds 3*interval")
	}
}
