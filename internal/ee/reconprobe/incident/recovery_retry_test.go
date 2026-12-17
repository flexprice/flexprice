package incident_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/incident"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/store"
	"github.com/google/uuid"
)

// recoveryStep is one runner tick. evals maps a finding fingerprint to "bad" or "ok";
// absent fingerprints are not evaluated on that tick.
type recoveryStep struct {
	name         string
	advance      time.Duration
	evals        map[string]string
	failResolved bool // NotifyResolved fails during this tick
	restart      bool // build a fresh Tracker and Runner first (process restart)

	wantRecoveryNotices int   // cumulative delivered recovery notices
	wantNoticeCounts    []int // ResolvedCount of every delivered notice, in order
	wantPending         int   // deliverable pending recoveries in the store (unbounded age; groups with an open sibling are not listed)
}

func TestRecoveryNoticeIsRetriedUntilDelivered(t *testing.T) {
	errSlack := errors.New("slack 503")

	tests := []struct {
		name     string
		severity core.Severity
		steps    []recoveryStep
	}{
		{
			name:     "slack fails first tick then succeeds next tick: exactly one notice",
			severity: core.SeverityCritical,
			steps: []recoveryStep{
				{name: "open", evals: map[string]string{"fp_a": "bad"}},
				{name: "resolve, slack down", advance: time.Minute, evals: map[string]string{"fp_a": "ok"}, failResolved: true,
					wantPending: 1},
				{name: "retry delivers", advance: time.Minute, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{1}, wantPending: 0},
				{name: "no duplicate after success", advance: time.Minute, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{1}, wantPending: 0},
			},
		},
		{
			name:     "healthy path delivers on the resolving tick and never repeats",
			severity: core.SeverityCritical,
			steps: []recoveryStep{
				{name: "open", evals: map[string]string{"fp_a": "bad"}},
				{name: "resolve", advance: time.Minute, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{1}, wantPending: 0},
				{name: "idle", advance: time.Minute, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{1}, wantPending: 0},
			},
		},
		{
			name:     "process restart still delivers because state is in the store",
			severity: core.SeverityCritical,
			steps: []recoveryStep{
				{name: "open", evals: map[string]string{"fp_a": "bad"}},
				{name: "resolve, slack down", advance: time.Minute, evals: map[string]string{"fp_a": "ok"}, failResolved: true,
					wantPending: 1},
				{name: "restart then retry", advance: time.Minute, restart: true, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{1}, wantPending: 0},
			},
		},
		{
			name:     "group that opens again suppresses the pending notice until fully clear",
			severity: core.SeverityCritical,
			steps: []recoveryStep{
				{name: "open a", evals: map[string]string{"fp_a": "bad"}},
				{name: "a resolves, slack down", advance: time.Minute, evals: map[string]string{"fp_a": "ok"}, failResolved: true,
					wantPending: 1},
				{name: "c opens in same group: no recovery notice", advance: time.Minute, evals: map[string]string{"fp_c": "bad"},
					wantRecoveryNotices: 0, wantPending: 0},
				{name: "c still open: still suppressed", advance: time.Minute, evals: map[string]string{"fp_c": "bad"},
					wantRecoveryNotices: 0, wantPending: 0},
				{name: "c resolves: one notice covers a and c", advance: time.Minute, evals: map[string]string{"fp_c": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{2}, wantPending: 0},
			},
		},
		{
			name:     "partial recovery is no longer lost once the group clears",
			severity: core.SeverityCritical,
			steps: []recoveryStep{
				{name: "open a and b", evals: map[string]string{"fp_a": "bad", "fp_b": "bad"}},
				{name: "a resolves, b open: suppressed", advance: time.Minute, evals: map[string]string{"fp_a": "ok", "fp_b": "bad"},
					wantRecoveryNotices: 0, wantPending: 0},
				{name: "b resolves: notice covers both", advance: time.Minute, evals: map[string]string{"fp_b": "ok"},
					wantRecoveryNotices: 1, wantNoticeCounts: []int{2}, wantPending: 0},
			},
		},
		{
			name:     "never-notified group is ignored, not retried forever",
			severity: core.SeverityWarning, // AfterHitsWarning=2: a single hit never opens a notice
			steps: []recoveryStep{
				{name: "single hit, below debounce", evals: map[string]string{"fp_a": "bad"}},
				{name: "resolves silently", advance: time.Minute, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 0, wantPending: 0},
				{name: "still silent", advance: time.Minute, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 0, wantPending: 0},
			},
		},
		{
			name:     "pending notices older than the max age are dropped",
			severity: core.SeverityCritical,
			steps: []recoveryStep{
				{name: "open", evals: map[string]string{"fp_a": "bad"}},
				{name: "resolve, slack down", advance: time.Minute, evals: map[string]string{"fp_a": "ok"}, failResolved: true,
					wantPending: 1},
				{name: "8 days later: stale, not announced", advance: 8 * 24 * time.Hour, evals: map[string]string{"fp_a": "ok"},
					wantRecoveryNotices: 0, wantPending: 1},
			},
		},
	}

	backends := []struct {
		name string
		open func(t *testing.T) store.ReconStore
	}{
		{"memory", func(*testing.T) store.ReconStore { return store.NewMemoryStore() }},
		{"postgres", openPostgresForRecoveryTest},
	}

	for _, be := range backends {
		for _, tt := range tests {
			t.Run(be.name+"/"+tt.name, func(t *testing.T) {
				ctx := context.Background()
				st := be.open(t)
				now := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
				// Migrate only creates partitions for the wall-clock month; cover the fixed clock.
				if err := st.EnsureMonthlyPartitions(ctx, now, 1); err != nil {
					t.Fatalf("EnsureMonthlyPartitions: %v", err)
				}
				spy := &spyNotifier{}

				evals := map[string]string{}
				chk := &recoveryCheck{severity: tt.severity, evals: &evals}
				reg := core.NewRegistry()
				if err := reg.Register(chk); err != nil {
					t.Fatalf("Register: %v", err)
				}

				build := func() *core.Runner {
					tr := incident.NewTracker(spy, st, incident.TrackerConfig{RenotifyEvery: 365 * 24 * time.Hour})
					return core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, tr, core.RunnerConfig{
						HolderID: "runner-1",
						Now:      func() time.Time { return now },
					})
				}
				runner := build()

				for _, step := range tt.steps {
					if step.restart {
						runner = build()
					}
					now = now.Add(step.advance)
					evals = step.evals
					if step.failResolved {
						spy.failResolved = errSlack
					} else {
						spy.failResolved = nil
					}
					if _, _, err := runner.RunOnce(ctx, "recovery_check", core.RunOnceOptions{}); err != nil {
						t.Fatalf("%s: RunOnce: %v", step.name, err)
					}

					if got := len(spy.resolved); got != step.wantRecoveryNotices {
						t.Fatalf("%s: delivered recovery notices = %d, want %d", step.name, got, step.wantRecoveryNotices)
					}
					for i, want := range step.wantNoticeCounts {
						if got := spy.resolved[i].ResolvedCount; got != want {
							t.Fatalf("%s: notice %d ResolvedCount = %d, want %d", step.name, i, got, want)
						}
					}
					pending, err := st.ListPendingRecoveries(ctx, "recovery_check", time.Time{}, 100)
					if err != nil {
						t.Fatalf("%s: ListPendingRecoveries: %v", step.name, err)
					}
					if len(pending) != step.wantPending {
						t.Fatalf("%s: pending recoveries = %d, want %d (%+v)", step.name, len(pending), step.wantPending, pending)
					}
				}
			})
		}
	}
}

// recoveryCheck returns the evaluation map the test set for the current tick. Every
// finding shares one alert group (same tenant, environment and failed hop).
type recoveryCheck struct {
	severity core.Severity
	evals    *map[string]string
}

func (c *recoveryCheck) Name() string { return "recovery_check" }

func (c *recoveryCheck) DefaultPolicy() core.Policy {
	return core.Policy{
		Enabled:  true,
		Interval: time.Minute,
		Timeout:  time.Minute,
		Alerting: core.AlertingPolicy{AfterHitsWarning: 2, AfterHitsCritical: 1},
	}
}

func (c *recoveryCheck) Run(_ context.Context, _ core.Window, _ sources.Sources) ([]core.Evaluation, error) {
	var out []core.Evaluation
	for fp, verdict := range *c.evals {
		ev := core.Evaluation{
			CheckName: "recovery_check", TenantID: "t1", EnvironmentID: "env1",
			EntityType: "wallet", EntityID: "w_" + fp, Fingerprint: fp,
			Verdict: core.VerdictOK, RecordHistory: true,
		}
		if verdict == "bad" {
			ev.Verdict = core.VerdictMissed
			ev.Severity = c.severity
			ev.FailedHop = "webhook_delivered"
		}
		out = append(out, ev)
	}
	return out, nil
}

// openPostgresForRecoveryTest returns a migrated store on a disposable schema, or skips
// when RECONPROBE_TEST_PG_DSN is unset.
func openPostgresForRecoveryTest(t *testing.T) store.ReconStore {
	t.Helper()
	dsn := os.Getenv("RECONPROBE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("RECONPROBE_TEST_PG_DSN not set; skipping Postgres recovery retry test")
	}
	schema := "rp_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		_ = admin.Close()
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		defer func() { _ = admin.Close() }()
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})
	isolated := dsn + " search_path=" + schema
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		isolated = u.String()
	}

	st, err := store.OpenPostgres(isolated, 4)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return st
}
