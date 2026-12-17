package httpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/httpserver"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/store"
)

type stubCheck struct {
	name   string
	policy core.Policy
}

func (s *stubCheck) Name() string               { return s.name }
func (s *stubCheck) DefaultPolicy() core.Policy { return s.policy }
func (s *stubCheck) Run(context.Context, core.Window, sources.Sources) ([]core.Evaluation, error) {
	return []core.Evaluation{
		{
			TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w1",
			Fingerprint: "fp_1", Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "event_persisted",
		},
	}, nil
}

func TestHealthzAndStatusEndpoints(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()

	now := time.Date(2026, time.December, 16, 15, 0, 0, 0, time.UTC)
	reg := core.NewRegistry()
	_ = reg.Register(&stubCheck{
		name:   "wallet_alerts",
		policy: core.Policy{Enabled: true, Interval: 5 * time.Minute, Timeout: 1 * time.Minute},
	})

	runner := core.NewRunner(reg, sources.NewNopSources(sources.Scope{}), st, nil, core.RunnerConfig{
		Now: func() time.Time { return now },
	})
	srv := httpserver.New(":0", st, runner, nil)

	// 1. Healthy during startup grace.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK during startup grace, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. DB unreachable -> 503.
	st.SetPingError(errors.New("rds down"))
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when store ping fails, got %d", rec.Code)
	}
	var hResp httpserver.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &hResp); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if hResp.StoreOK || hResp.Status != "unhealthy" || hResp.StoreError != "store_unavailable" {
		t.Fatalf("unexpected healthz payload (must not leak raw error): %+v", hResp)
	}
	if strings.Contains(rec.Body.String(), "rds down") {
		t.Fatalf("healthz leaked raw internal DB error: %s", rec.Body.String())
	}
	st.SetPingError(nil)

	// 3. Run once and verify /status reports open findings and latest run.
	if _, _, err := runner.RunOnce(ctx, "wallet_alerts", core.RunOnceOptions{}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	now = now.Add(2 * time.Minute)

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /status, got %d", rec.Code)
	}
	var sResp httpserver.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sResp); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if sResp.UptimeSeconds != 120 || len(sResp.Checks) != 1 {
		t.Fatalf("unexpected status response: %+v", sResp)
	}
	if sResp.Checks[0].OpenFindings != 1 || sResp.Checks[0].LatestRun == nil || sResp.Checks[0].LatestRun.MissedCount != 1 {
		t.Fatalf("unexpected check status entry: %+v", sResp.Checks[0])
	}

	// 4. Advance past 3*interval (16m after last run) -> /healthz returns 503.
	now = now.Add(16 * time.Minute)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when check heartbeat is stale, got %d: %s", rec.Code, rec.Body.String())
	}
}

type failingRunsStore struct {
	*store.MemoryStore
	err error
}

func (f failingRunsStore) GetLatestRuns(context.Context) (map[string]core.RunSummary, error) {
	return nil, f.err
}

func TestStatusReturns503WhenGetLatestRunsFails(t *testing.T) {
	srv := httpserver.New(":0", failingRunsStore{MemoryStore: store.NewMemoryStore(), err: errors.New("db timeout")}, nil, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "db timeout") {
		t.Fatalf("status leaked internal error: %s", rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body["error"] != "store_unavailable" {
		t.Fatalf("expected store_unavailable, got %+v", body)
	}
}
