package store

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// isolatedSchemaDSN creates a disposable schema for this invocation, returns a DSN whose
// search_path points at it, and drops the schema on cleanup. Re-running the suite against
// the same database therefore never collides with earlier runs' rows or partitions.
func isolatedSchemaDSN(t *testing.T, dsn string) string {
	t.Helper()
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
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return dsn + " search_path=" + schema
}

func TestEmbeddedMigrations(t *testing.T) {
	files, err := EmbeddedMigrations()
	if err != nil {
		t.Fatalf("EmbeddedMigrations() error: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("expected at least 1 embedded migration")
	}
	if files[0].Version != "0001_init.sql" {
		t.Fatalf("expected first migration 0001_init.sql, got %q", files[0].Version)
	}
	if len(files) < 2 || files[1].Version != "0002_recovery_notified.sql" {
		t.Fatalf("expected second migration 0002_recovery_notified.sql, got %+v", files)
	}
	if !strings.Contains(files[1].SQL, "ADD COLUMN IF NOT EXISTS recovery_notified_at") ||
		!strings.Contains(files[1].SQL, "CREATE INDEX IF NOT EXISTS idx_recon_findings_pending_recovery") {
		t.Errorf("migration 0002 must be idempotent and add recovery_notified_at plus its partial index")
	}
	requiredTables := []string{
		"recon_leases",
		"recon_watermarks",
		"recon_runs",
		"recon_findings",
		"recon_evaluations",
		"PARTITION BY RANGE (evaluated_at)",
	}
	for _, want := range requiredTables {
		if !strings.Contains(files[0].SQL, want) {
			t.Errorf("migration 0001_init.sql missing expected snippet %q", want)
		}
	}
}

func TestPartitionHelpers(t *testing.T) {
	if got := PartitionName(2026, time.December); got != "recon_evaluations_2026_12" {
		t.Fatalf("PartitionName mismatch: %q", got)
	}
	if got := PartitionName(2027, time.January); got != "recon_evaluations_2027_01" {
		t.Fatalf("PartitionName mismatch: %q", got)
	}

	validCases := map[string]bool{
		"recon_evaluations_2026_01":       true,
		"recon_evaluations_2026_12":       true,
		"recon_evaluations_2026_13":       false,
		"recon_evaluations_2026_00":       false,
		"recon_evaluations_2026_12; DROP": false,
		"other_table_2026_12":             false,
	}
	for name, want := range validCases {
		if got := IsValidPartitionName(name); got != want {
			t.Errorf("IsValidPartitionName(%q) = %v, want %v", name, got, want)
		}
	}

	now := time.Date(2026, time.December, 16, 12, 0, 0, 0, time.UTC)
	specs := PartitionsToCreate(now, 1)
	if len(specs) != 2 {
		t.Fatalf("expected 2 partitions, got %d", len(specs))
	}
	if specs[0].Name != "recon_evaluations_2026_12" || !specs[0].Start.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !specs[0].End.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected current month spec: %+v", specs[0])
	}
	if specs[1].Name != "recon_evaluations_2027_01" || !specs[1].Start.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) || !specs[1].End.Equal(time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected next month spec: %+v", specs[1])
	}

	// On 2026-12-16 with retention=3 months, cutoff is 2026-09-16.
	// 2026_09 ends 2026-10-01 (> cutoff) -> keep.
	// 2026_08 ends 2026-09-01 (<= cutoff) -> drop.
	existing := []string{
		"recon_evaluations_2026_07",
		"recon_evaluations_2026_08",
		"recon_evaluations_2026_09",
		"recon_evaluations_2026_10",
		"recon_evaluations_2026_12",
		"invalid_name",
	}
	drop := PartitionsToDrop(existing, now, 3)
	if len(drop) != 2 || drop[0] != "recon_evaluations_2026_07" || drop[1] != "recon_evaluations_2026_08" {
		t.Fatalf("unexpected PartitionsToDrop: %+v", drop)
	}

	// Month-end overflow check: on 2026-05-31 with retention=3 months, February must NOT be dropped early.
	may31 := time.Date(2026, time.May, 31, 23, 0, 0, 0, time.UTC)
	mayDrop := PartitionsToDrop([]string{
		"recon_evaluations_2026_01",
		"recon_evaluations_2026_02",
		"recon_evaluations_2026_03",
	}, may31, 3)
	if len(mayDrop) != 1 || mayDrop[0] != "recon_evaluations_2026_01" {
		t.Fatalf("month-end PartitionsToDrop dropped Feb early: %+v", mayDrop)
	}
}

func TestMemoryStoreContract(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	runStoreContractSuite(t, ctx, st)
}

func TestPostgresStoreIntegration(t *testing.T) {
	dsn := os.Getenv("RECONPROBE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("RECONPROBE_TEST_PG_DSN not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	schemaDSN := isolatedSchemaDSN(t, dsn)

	// Migrate must succeed with max_open_conns=1 (partition DDL reuses the reserved lock connection).
	singleConn, err := OpenPostgres(schemaDSN, 1)
	if err != nil {
		t.Fatalf("OpenPostgres(1): %v", err)
	}
	migrateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := singleConn.Migrate(migrateCtx); err != nil {
		_ = singleConn.Close()
		t.Fatalf("Migrate (max_open_conns=1): %v", err)
	}
	_ = singleConn.Close()

	st, err := OpenPostgres(schemaDSN, 4)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	// Verify Migrate is idempotent.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	runStoreContractSuite(t, ctx, st)
}

func runStoreContractSuite(t *testing.T, ctx context.Context, st ReconStore) {
	t.Helper()

	base := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	if err := st.EnsureMonthlyPartitions(ctx, base, 0); err != nil {
		t.Fatalf("EnsureMonthlyPartitions(base): %v", err)
	}

	// 1. Lease contention, renewal, expiry, and release.
	ok, err := st.AcquireLease(ctx, "test_check", "holder-a", 30*time.Second, base)
	if err != nil || !ok {
		t.Fatalf("holder-a AcquireLease = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = st.AcquireLease(ctx, "test_check", "holder-b", 30*time.Second, base.Add(10*time.Second))
	if err != nil || ok {
		t.Fatalf("holder-b before expiry = (%v, %v), want (false, nil)", ok, err)
	}
	ok, err = st.AcquireLease(ctx, "test_check", "holder-b", 30*time.Second, base.Add(31*time.Second))
	if err != nil || !ok {
		t.Fatalf("holder-b after expiry = (%v, %v), want (true, nil)", ok, err)
	}
	if err := st.ReleaseLease(ctx, "test_check", "holder-b"); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}

	// 2. SaveRunAndResults: evaluation filtering, finding upsert, consecutive_hits, watermark.
	lag1 := int64(12000)
	drift1 := decimal.RequireFromString("18.90")
	res1, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run: core.RunSummary{
			RunID:          "run_1",
			CheckName:      "test_check",
			WindowStart:    base.Add(-15 * time.Minute),
			WindowEnd:      base.Add(-10 * time.Minute),
			EvaluatedCount: 3,
			OKCount:        2,
			MissedCount:    1,
			Status:         core.RunStatusOK,
			DurationMs:     45,
			StartedAt:      base,
			FinishedAt:     base.Add(45 * time.Millisecond),
		},
		Evaluations: []core.Evaluation{
			{
				CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1",
				EntityType: "wallet", EntityID: "w_ok_steady", Fingerprint: "fp_ok_steady",
				Verdict: core.VerdictOK, RecordHistory: false,
			},
			{
				CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1",
				EntityType: "wallet", EntityID: "w_ok_hist", Fingerprint: "fp_ok_hist",
				Verdict: core.VerdictOK, RecordHistory: true, LagMs: &lag1,
			},
			{
				CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1", CustomerID: "cus_1",
				EntityType: "wallet", EntityID: "w_bad", Fingerprint: "fp_bad",
				Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "webhook_delivered",
				LagMs: &lag1, DriftValue: &drift1, Currency: "USD",
				Hops: []core.Hop{{Name: "webhook_delivered", Status: core.HopFailed, Detail: "svix 503"}},
			},
		},
		AdvanceWatermark: true,
		NewWatermark:     base.Add(-10 * time.Minute),
		Now:              base,
	})
	if err != nil {
		t.Fatalf("SaveRunAndResults #1: %v", err)
	}
	if len(res1.OpenFindings) != 1 || res1.OpenFindings[0].ConsecutiveHits != 1 {
		t.Fatalf("unexpected open findings after run 1: %+v", res1.OpenFindings)
	}
	if ms, ok := st.(*MemoryStore); ok {
		// Steady-state OK without RecordHistory must NOT be recorded.
		if got := len(ms.RecordedEvaluations()); got != 2 {
			t.Fatalf("expected 2 recorded evaluations (1 history OK + 1 missed), got %d", got)
		}
	}

	wm, found, err := st.GetWatermark(ctx, "test_check")
	if err != nil || !found || !wm.Equal(base.Add(-10*time.Minute)) {
		t.Fatalf("GetWatermark = (%v, %v, %v)", wm, found, err)
	}

	// Mark notified and run #2 hitting same fingerprint -> consecutive_hits increments to 2.
	if err := st.MarkFindingsNotified(ctx, []string{res1.OpenFindings[0].ID}, base.Add(1*time.Second)); err != nil {
		t.Fatalf("MarkFindingsNotified: %v", err)
	}
	res2, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run: core.RunSummary{
			RunID:          "run_2",
			CheckName:      "test_check",
			WindowStart:    base.Add(-10 * time.Minute),
			WindowEnd:      base.Add(-5 * time.Minute),
			EvaluatedCount: 1,
			MissedCount:    1,
			Status:         core.RunStatusOK,
			DurationMs:     30,
			StartedAt:      base.Add(5 * time.Minute),
			FinishedAt:     base.Add(5*time.Minute + 30*time.Millisecond),
		},
		Evaluations: []core.Evaluation{
			{
				CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1", CustomerID: "cus_1",
				EntityType: "wallet", EntityID: "w_bad", Fingerprint: "fp_bad",
				Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "webhook_delivered",
			},
		},
		AdvanceWatermark: true,
		NewWatermark:     base.Add(-5 * time.Minute),
		Now:              base.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SaveRunAndResults #2: %v", err)
	}
	if len(res2.OpenFindings) != 1 || res2.OpenFindings[0].ConsecutiveHits != 2 || res2.OpenFindings[0].NotifyCount != 1 {
		t.Fatalf("expected consecutive_hits=2, notify_count=1, got %+v", res2.OpenFindings)
	}

	// Run #3 resolves the open entity.
	res3, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run: core.RunSummary{
			RunID:          "run_3",
			CheckName:      "test_check",
			WindowStart:    base.Add(-5 * time.Minute),
			WindowEnd:      base,
			EvaluatedCount: 1,
			OKCount:        1,
			Status:         core.RunStatusOK,
			DurationMs:     20,
			StartedAt:      base.Add(10 * time.Minute),
			FinishedAt:     base.Add(10*time.Minute + 20*time.Millisecond),
		},
		OpenEntities: []core.OpenEntityRef{
			{FindingID: res2.OpenFindings[0].ID, Fingerprint: "fp_bad", EntityType: "wallet", EntityID: "w_bad"},
		},
		Evaluations: []core.Evaluation{
			{
				CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1",
				EntityType: "wallet", EntityID: "w_bad", Fingerprint: "fp_bad",
				Verdict: core.VerdictOK, RecordHistory: true,
			},
		},
		AdvanceWatermark: true,
		NewWatermark:     base,
		Now:              base.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SaveRunAndResults #3: %v", err)
	}
	if len(res3.OpenFindings) != 0 {
		t.Fatalf("expected 0 open findings, got %d", len(res3.OpenFindings))
	}
	if len(res3.ResolvedFindings) != 1 || res3.ResolvedFindings[0].State != core.FindingResolved {
		t.Fatalf("expected 1 resolved finding, got %+v", res3.ResolvedFindings)
	}

	// Digest stats & latest runs.
	latest, err := st.GetLatestRuns(ctx)
	if err != nil || latest["test_check"].RunID != "run_3" {
		t.Fatalf("GetLatestRuns = (%+v, %v)", latest, err)
	}
	digest, err := st.GetDigestStats(ctx, base.Add(-1*time.Hour), base.Add(1*time.Hour))
	if err != nil {
		t.Fatalf("GetDigestStats: %v", err)
	}
	if digest.TotalRuns != 3 || digest.ResolvedInWindow != 1 || digest.P50LagMs == nil || digest.WorstDrift == nil {
		t.Fatalf("unexpected digest stats: %+v", digest)
	}

	// Pending recoveries: the resolved finding was announced (notify_count=1) and its
	// recovery notice is outstanding until MarkRecoveryNotified.
	resolvedAt := base.Add(10 * time.Minute)
	pendingTests := []struct {
		name      string
		checkName string
		notBefore time.Time
		limit     int
		want      int
	}{
		{"pending within age", "test_check", resolvedAt.Add(-time.Hour), 10, 1},
		{"resolved exactly at the bound is kept", "test_check", resolvedAt, 10, 1},
		{"aged out", "test_check", resolvedAt.Add(time.Second), 10, 0},
		{"zero limit", "test_check", resolvedAt.Add(-time.Hour), 0, 0},
		{"other check", "other_check", resolvedAt.Add(-time.Hour), 10, 0},
	}
	for _, tt := range pendingTests {
		got, err := st.ListPendingRecoveries(ctx, tt.checkName, tt.notBefore, tt.limit)
		if err != nil {
			t.Fatalf("ListPendingRecoveries(%s): %v", tt.name, err)
		}
		if len(got) != tt.want {
			t.Fatalf("ListPendingRecoveries(%s) = %d rows, want %d", tt.name, len(got), tt.want)
		}
		if tt.want == 1 && (got[0].ID != res3.ResolvedFindings[0].ID || got[0].NotifyCount != 1 || got[0].RecoveryNotifiedAt != nil) {
			t.Fatalf("ListPendingRecoveries(%s) unexpected row: %+v", tt.name, got[0])
		}
	}
	if err := st.MarkRecoveryNotified(ctx, nil, resolvedAt); err != nil {
		t.Fatalf("MarkRecoveryNotified(empty): %v", err)
	}
	if err := st.MarkRecoveryNotified(ctx, res3.ResolvedFindings, resolvedAt.Add(time.Minute)); err != nil {
		t.Fatalf("MarkRecoveryNotified: %v", err)
	}
	if got, err := st.ListPendingRecoveries(ctx, "test_check", time.Time{}, 10); err != nil || len(got) != 0 {
		t.Fatalf("ListPendingRecoveries after mark = (%d rows, %v), want (0, nil)", len(got), err)
	}

	// A resolved finding that is never announced (notify_count=0) is never pending, and a
	// reopened finding clears recovery_notified_at so its next recovery is announced again.
	reopen, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run: core.RunSummary{
			RunID: "run_4", CheckName: "test_check", Status: core.RunStatusOK,
			StartedAt: base.Add(11 * time.Minute), FinishedAt: base.Add(11 * time.Minute),
		},
		Evaluations: []core.Evaluation{{
			CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1",
			EntityType: "wallet", EntityID: "w_bad", Fingerprint: "fp_bad",
			Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "webhook_delivered",
		}},
		Now: base.Add(11 * time.Minute),
	})
	if err != nil {
		t.Fatalf("SaveRunAndResults reopen: %v", err)
	}
	if len(reopen.OpenFindings) != 1 || reopen.OpenFindings[0].RecoveryNotifiedAt != nil || reopen.OpenFindings[0].NotifyCount != 0 {
		t.Fatalf("reopened finding must reset notification state, got %+v", reopen.OpenFindings)
	}
	resolveAgain, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run: core.RunSummary{
			RunID: "run_5", CheckName: "test_check", Status: core.RunStatusOK,
			StartedAt: base.Add(12 * time.Minute), FinishedAt: base.Add(12 * time.Minute),
		},
		OpenEntities: []core.OpenEntityRef{{FindingID: reopen.OpenFindings[0].ID, Fingerprint: "fp_bad", EntityType: "wallet", EntityID: "w_bad"}},
		Evaluations: []core.Evaluation{{
			CheckName: "test_check", TenantID: "t1", EnvironmentID: "env1",
			EntityType: "wallet", EntityID: "w_bad", Fingerprint: "fp_bad", Verdict: core.VerdictOK,
		}},
		Now: base.Add(12 * time.Minute),
	})
	if err != nil || len(resolveAgain.ResolvedFindings) != 1 {
		t.Fatalf("SaveRunAndResults resolve again = (%+v, %v)", resolveAgain, err)
	}
	if got, err := st.ListPendingRecoveries(ctx, "test_check", time.Time{}, 10); err != nil || len(got) != 0 {
		t.Fatalf("never-announced finding must not be pending, got (%d rows, %v)", len(got), err)
	}
	if err := st.MarkFindingsNotified(ctx, []string{reopen.OpenFindings[0].ID}, base.Add(13*time.Minute)); err != nil {
		t.Fatalf("MarkFindingsNotified (resolved row): %v", err)
	}
	if got, err := st.ListPendingRecoveries(ctx, "test_check", time.Time{}, 10); err != nil || len(got) != 1 || got[0].ID != reopen.OpenFindings[0].ID {
		t.Fatalf("announced resolved finding must be pending, got (%+v, %v)", got, err)
	}
	if err := st.MarkRecoveryNotified(ctx, resolveAgain.ResolvedFindings, base.Add(14*time.Minute)); err != nil {
		t.Fatalf("MarkRecoveryNotified #2: %v", err)
	}

	// Prune old resolved findings.
	pruned, err := st.PruneResolvedFindings(ctx, base.Add(20*time.Minute), 100)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneResolvedFindings = (%d, %v), want (1, nil)", pruned, err)
	}

	// Partition maintenance.
	if err := st.EnsureMonthlyPartitions(ctx, base, 1); err != nil {
		t.Fatalf("EnsureMonthlyPartitions: %v", err)
	}
	if err := st.EnsureMonthlyPartitions(ctx, base.AddDate(0, -5, 0), 0); err != nil {
		t.Fatalf("EnsureMonthlyPartitions old: %v", err)
	}
	dropped, err := st.DropOldPartitions(ctx, base, 3)
	if err != nil {
		t.Fatalf("DropOldPartitions: %v", err)
	}
	if len(dropped) == 0 || dropped[0] != "recon_evaluations_2026_07" {
		t.Fatalf("expected recon_evaluations_2026_07 dropped, got %+v", dropped)
	}
}

func TestMemoryStoreLeaseFencing(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)

	ok, err := st.AcquireLease(ctx, "c1", "holder-a", 10*time.Second, now)
	if err != nil || !ok {
		t.Fatalf("AcquireLease: %v, %v", ok, err)
	}
	// Wrong holder must fail with ErrLeaseLost.
	if _, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run:           core.RunSummary{RunID: "r1", CheckName: "c1", Status: core.RunStatusOK, StartedAt: now, FinishedAt: now},
		Now:           now,
		LeaseHolderID: "holder-b",
	}); err != ErrLeaseLost {
		t.Fatalf("expected ErrLeaseLost for wrong holder, got %v", err)
	}
	// Expired lease must fail with ErrLeaseLost.
	if _, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run:           core.RunSummary{RunID: "r2", CheckName: "c1", Status: core.RunStatusOK, StartedAt: now, FinishedAt: now.Add(20 * time.Second)},
		Now:           now.Add(20 * time.Second),
		LeaseHolderID: "holder-a",
	}); err != ErrLeaseLost {
		t.Fatalf("expected ErrLeaseLost for expired lease, got %v", err)
	}
	// Active lease succeeds.
	if _, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run:           core.RunSummary{RunID: "r3", CheckName: "c1", Status: core.RunStatusOK, StartedAt: now, FinishedAt: now.Add(5 * time.Second)},
		Now:           now.Add(5 * time.Second),
		LeaseHolderID: "holder-a",
	}); err != nil {
		t.Fatalf("expected active lease save to succeed, got %v", err)
	}
}

// recoveryBackends opens a fresh, migrated store per case: memory always, Postgres when
// RECONPROBE_TEST_PG_DSN is set.
func recoveryBackends() []struct {
	name string
	open func(t *testing.T) ReconStore
} {
	return []struct {
		name string
		open func(t *testing.T) ReconStore
	}{
		{"memory", func(*testing.T) ReconStore { return NewMemoryStore() }},
		{"postgres", func(t *testing.T) ReconStore {
			dsn := os.Getenv("RECONPROBE_TEST_PG_DSN")
			if dsn == "" {
				t.Skip("RECONPROBE_TEST_PG_DSN not set; skipping Postgres case")
			}
			st, err := OpenPostgres(isolatedSchemaDSN(t, dsn), 4)
			if err != nil {
				t.Fatalf("OpenPostgres: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })
			if err := st.Migrate(context.Background()); err != nil {
				t.Fatalf("Migrate: %v", err)
			}
			return st
		}},
	}
}

// seedAnnouncedFindings opens every spec'd finding, marks it announced, then resolves the
// ones with resolveMin > 0 (minutes after base, one run per distinct minute). It returns
// the resolved findings by fingerprint.
type recoverySeed struct {
	fp, tenant, hop string
	resolveMin      int // 0 leaves the finding open
}

func seedAnnouncedFindings(t *testing.T, ctx context.Context, st ReconStore, base time.Time, seeds []recoverySeed) map[string]core.Finding {
	t.Helper()
	if err := st.EnsureMonthlyPartitions(ctx, base, 1); err != nil {
		t.Fatalf("EnsureMonthlyPartitions: %v", err)
	}
	eval := func(s recoverySeed, v core.Verdict) core.Evaluation {
		e := core.Evaluation{
			CheckName: "chk", TenantID: s.tenant, EnvironmentID: "env1",
			EntityType: "wallet", EntityID: "w_" + s.fp, Fingerprint: s.fp, Verdict: v,
		}
		if v != core.VerdictOK {
			e.Severity, e.FailedHop = core.SeverityCritical, s.hop
		}
		return e
	}
	var evals []core.Evaluation
	for _, s := range seeds {
		evals = append(evals, eval(s, core.VerdictMissed))
	}
	opened, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run:         core.RunSummary{RunID: "seed_open", CheckName: "chk", Status: core.RunStatusOK, StartedAt: base, FinishedAt: base},
		Evaluations: evals, Now: base,
	})
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	idByFP := make(map[string]string)
	var ids []string
	for _, f := range opened.OpenFindings {
		idByFP[f.Fingerprint] = f.ID
		ids = append(ids, f.ID)
	}
	if err := st.MarkFindingsNotified(ctx, ids, base); err != nil {
		t.Fatalf("seed notify: %v", err)
	}
	byMinute := make(map[int][]recoverySeed)
	var minutes []int
	for _, s := range seeds {
		if s.resolveMin > 0 {
			if _, ok := byMinute[s.resolveMin]; !ok {
				minutes = append(minutes, s.resolveMin)
			}
			byMinute[s.resolveMin] = append(byMinute[s.resolveMin], s)
		}
	}
	sort.Ints(minutes)
	resolved := make(map[string]core.Finding)
	for _, m := range minutes {
		at := base.Add(time.Duration(m) * time.Minute)
		in := core.SaveRunInput{
			Run: core.RunSummary{RunID: "seed_resolve_" + at.Format("1504"), CheckName: "chk", Status: core.RunStatusOK, StartedAt: at, FinishedAt: at},
			Now: at,
		}
		for _, s := range byMinute[m] {
			in.OpenEntities = append(in.OpenEntities, core.OpenEntityRef{FindingID: idByFP[s.fp], Fingerprint: s.fp, EntityType: "wallet", EntityID: "w_" + s.fp})
			in.Evaluations = append(in.Evaluations, eval(s, core.VerdictOK))
		}
		res, err := st.SaveRunAndResults(ctx, in)
		if err != nil {
			t.Fatalf("seed resolve @%dm: %v", m, err)
		}
		for _, f := range res.ResolvedFindings {
			resolved[f.Fingerprint] = f
		}
	}
	return resolved
}

func TestListPendingRecoveriesKeepsGroupsWhole(t *testing.T) {
	base := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		seeds []recoverySeed
		limit int
		want  []string // fingerprints of the returned groups, sorted
	}{
		{
			name: "oversized first group is returned whole, later groups wait",
			seeds: []recoverySeed{
				{"a1", "t1", "hop", 1}, {"a2", "t1", "hop", 1}, {"a3", "t1", "hop", 1},
				{"b1", "t2", "hop", 2},
			},
			limit: 2,
			want:  []string{"a1", "a2", "a3"},
		},
		{
			name: "group that does not fit the remaining budget is deferred whole",
			seeds: []recoverySeed{
				{"a1", "t1", "hop", 1}, {"a2", "t1", "hop", 1},
				{"b1", "t2", "hop", 2}, {"b2", "t2", "hop", 2},
			},
			limit: 3,
			want:  []string{"a1", "a2"},
		},
		{
			name: "groups that fit are batched together, oldest first",
			seeds: []recoverySeed{
				{"b1", "t2", "hop", 2},
				{"a1", "t1", "hop", 1}, {"a2", "t1", "hop", 1},
			},
			limit: 3,
			want:  []string{"a1", "a2", "b1"},
		},
		{
			name: "group with an open sibling is skipped before the limit applies",
			seeds: []recoverySeed{
				{"a1", "t1", "hop", 1}, {"a2", "t1", "hop", 0},
				{"b1", "t2", "hop", 2},
			},
			limit: 1,
			want:  []string{"b1"},
		},
		{
			name: "same tenant, different failed hop is a separate group",
			seeds: []recoverySeed{
				{"a1", "t1", "hop_x", 1}, {"a2", "t1", "hop_y", 0},
				{"b1", "t1", "hop_z", 2},
			},
			limit: 5,
			want:  []string{"a1", "b1"},
		},
	}
	for _, be := range recoveryBackends() {
		for _, tt := range tests {
			t.Run(be.name+"/"+tt.name, func(t *testing.T) {
				ctx := context.Background()
				st := be.open(t)
				seedAnnouncedFindings(t, ctx, st, base, tt.seeds)
				got, err := st.ListPendingRecoveries(ctx, "chk", time.Time{}, tt.limit)
				if err != nil {
					t.Fatalf("ListPendingRecoveries: %v", err)
				}
				var gotFPs []string
				for _, f := range got {
					gotFPs = append(gotFPs, f.Fingerprint)
				}
				// Rows of one group share a resolved_at, so only their set is defined.
				sort.Strings(gotFPs)
				if strings.Join(gotFPs, ",") != strings.Join(tt.want, ",") {
					t.Fatalf("ListPendingRecoveries(limit=%d) = %v, want %v", tt.limit, gotFPs, tt.want)
				}
			})
		}
	}
}

func TestMarkRecoveryNotifiedIgnoresSupersededResolution(t *testing.T) {
	base := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		ackStale    bool // acknowledge the first resolution instead of the current one
		wantPending int
	}{
		{"ack for the delivered resolution retires it", false, 0},
		{"late ack for a superseded resolution leaves the new one pending", true, 1},
	}
	for _, be := range recoveryBackends() {
		for _, tt := range tests {
			t.Run(be.name+"/"+tt.name, func(t *testing.T) {
				ctx := context.Background()
				st := be.open(t)
				first := seedAnnouncedFindings(t, ctx, st, base, []recoverySeed{{"a1", "t1", "hop", 1}})["a1"]
				stale := first

				// Reopen and resolve again; the same finding ID now has a newer resolution.
				later := base.Add(10 * time.Minute)
				reopen := core.Evaluation{
					CheckName: "chk", TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w_a1",
					Fingerprint: "a1", Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "hop",
				}
				opened, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
					Run:         core.RunSummary{RunID: "reopen", CheckName: "chk", Status: core.RunStatusOK, StartedAt: later, FinishedAt: later},
					Evaluations: []core.Evaluation{reopen}, Now: later,
				})
				if err != nil || len(opened.OpenFindings) != 1 {
					t.Fatalf("reopen = (%+v, %v)", opened, err)
				}
				if err := st.MarkFindingsNotified(ctx, []string{first.ID}, later); err != nil {
					t.Fatalf("MarkFindingsNotified: %v", err)
				}
				ok := reopen
				ok.Verdict, ok.Severity, ok.FailedHop = core.VerdictOK, "", ""
				resolveAt := later.Add(time.Minute)
				res, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
					Run:          core.RunSummary{RunID: "re_resolve", CheckName: "chk", Status: core.RunStatusOK, StartedAt: resolveAt, FinishedAt: resolveAt},
					OpenEntities: []core.OpenEntityRef{{FindingID: first.ID, Fingerprint: "a1", EntityType: "wallet", EntityID: "w_a1"}},
					Evaluations:  []core.Evaluation{ok}, Now: resolveAt,
				})
				if err != nil || len(res.ResolvedFindings) != 1 {
					t.Fatalf("re-resolve = (%+v, %v)", res, err)
				}
				ack := res.ResolvedFindings
				if tt.ackStale {
					ack = []core.Finding{stale}
				}
				if err := st.MarkRecoveryNotified(ctx, ack, resolveAt.Add(time.Minute)); err != nil {
					t.Fatalf("MarkRecoveryNotified: %v", err)
				}
				pending, err := st.ListPendingRecoveries(ctx, "chk", time.Time{}, 10)
				if err != nil {
					t.Fatalf("ListPendingRecoveries: %v", err)
				}
				if len(pending) != tt.wantPending {
					t.Fatalf("pending recoveries = %d, want %d (%+v)", len(pending), tt.wantPending, pending)
				}
			})
		}
	}
}

func TestSaveRunDuplicateFingerprintMatchesPostgres(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	now := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)

	missed := core.Evaluation{
		CheckName: "chk", TenantID: "t1", EnvironmentID: "env1",
		EntityType: "wallet", EntityID: "w1", Fingerprint: "fp_dup",
		Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "hop",
	}
	okEval := missed
	okEval.Verdict, okEval.Severity, okEval.FailedHop = core.VerdictOK, "", ""

	if _, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run:         core.RunSummary{RunID: "r1", CheckName: "chk", Status: core.RunStatusOK, StartedAt: now, FinishedAt: now},
		Evaluations: []core.Evaluation{missed},
		Now:         now,
	}); err != nil {
		t.Fatalf("open: %v", err)
	}

	later := now.Add(time.Minute)
	res, err := st.SaveRunAndResults(ctx, core.SaveRunInput{
		Run:          core.RunSummary{RunID: "r2", CheckName: "chk", Status: core.RunStatusOK, StartedAt: later, FinishedAt: later},
		OpenEntities: []core.OpenEntityRef{{Fingerprint: "fp_dup"}},
		Evaluations:  []core.Evaluation{okEval, missed},
		Now:          later,
	})
	if err != nil {
		t.Fatalf("duplicate batch: %v", err)
	}
	if len(res.OpenFindings) != 0 || len(res.ResolvedFindings) != 1 {
		t.Fatalf("expected finding resolved consistently with Postgres, open=%d resolved=%d", len(res.OpenFindings), len(res.ResolvedFindings))
	}
}
