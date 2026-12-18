package incident_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/incident"
	"github.com/shopspring/decimal"
)

type spyNotifier struct {
	mu        sync.Mutex
	incidents []incident.IncidentGroup
	resolved  []incident.ResolvedGroup
	infra     []incident.InfraAlert
	digests   []core.DigestStats
	failNext  error
	// failResolved, when set, makes NotifyResolved fail without recording a delivery.
	failResolved error
}

func (s *spyNotifier) NotifyIncident(_ context.Context, g incident.IncidentGroup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext != nil {
		err := s.failNext
		s.failNext = nil
		return err
	}
	s.incidents = append(s.incidents, g)
	return nil
}

func (s *spyNotifier) NotifyResolved(_ context.Context, g incident.ResolvedGroup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failResolved != nil {
		return s.failResolved
	}
	s.resolved = append(s.resolved, g)
	return nil
}

func (s *spyNotifier) NotifyInfraError(_ context.Context, a incident.InfraAlert) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.infra = append(s.infra, a)
	return nil
}

func (s *spyNotifier) NotifyDigest(_ context.Context, d core.DigestStats) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.digests = append(s.digests, d)
	return nil
}

type spyMarker struct {
	mu        sync.Mutex
	marked    map[string]time.Time
	counts    map[string]int
	recovered map[string]time.Time
}

func newSpyMarker() *spyMarker {
	return &spyMarker{
		marked:    make(map[string]time.Time),
		counts:    make(map[string]int),
		recovered: make(map[string]time.Time),
	}
}

func (m *spyMarker) MarkRecoveryNotified(_ context.Context, findings []core.Finding, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range findings {
		m.recovered[f.ID] = at
	}
	return nil
}

func (m *spyMarker) MarkFindingsNotified(_ context.Context, ids []string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		m.marked[id] = at
		m.counts[id]++
	}
	return nil
}

func TestTrackerGroups50FindingsIntoOneMessage(t *testing.T) {
	ctx := context.Background()
	spy := &spyNotifier{}
	marker := newSpyMarker()
	tr := incident.NewTracker(spy, marker, incident.TrackerConfig{RenotifyEvery: 4 * time.Hour})

	now := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	findings := make([]core.Finding, 50)
	for i := 0; i < 50; i++ {
		lag := int64((i + 1) * 1000)
		findings[i] = core.Finding{
			ID:              fmt.Sprintf("fnd_%02d", i),
			CheckName:       "wallet_alerts",
			Fingerprint:     fmt.Sprintf("fp_%02d", i),
			TenantID:        "t_acme",
			EnvironmentID:   "env_prod",
			CustomerID:      fmt.Sprintf("cus_%02d", i),
			EntityType:      "wallet",
			EntityID:        fmt.Sprintf("wlt_%02d", i),
			Verdict:         core.VerdictMissed,
			Severity:        core.SeverityCritical,
			FailedHop:       "webhook_delivered",
			LagMs:           &lag,
			State:           core.FindingOpen,
			ConsecutiveHits: 1,
			FirstSeenAt:     now.Add(-5 * time.Minute),
			LastSeenAt:      now,
		}
	}

	err := tr.ProcessRun(ctx, "wallet_alerts", core.AlertingPolicy{AfterHitsWarning: 2, AfterHitsCritical: 1}, core.SaveRunResult{
		OpenFindings: findings,
	}, now)
	if err != nil {
		t.Fatalf("ProcessRun: %v", err)
	}
	if len(spy.incidents) != 1 {
		t.Fatalf("expected 1 grouped message for 50 findings, got %d", len(spy.incidents))
	}
	grp := spy.incidents[0]
	if grp.AffectedCount != 50 || grp.IsReminder {
		t.Fatalf("unexpected group: affected=%d isReminder=%v", grp.AffectedCount, grp.IsReminder)
	}
	if grp.MaxLagMs == nil || *grp.MaxLagMs != 50_000 {
		t.Fatalf("expected MaxLagMs=50000, got %v", grp.MaxLagMs)
	}
	if len(marker.marked) != 50 {
		t.Fatalf("expected all 50 findings marked notified, got %d", len(marker.marked))
	}

	// Verify Slack formatter caps traces at 3 and includes "+47 more".
	rendered := slackTexts(t, incident.FormatIncident(grp))
	if !strings.Contains(rendered, "+47 more with the same broken hop") {
		t.Fatalf("expected overflow summary in Slack text, got:\n%s", rendered)
	}
	if n := strings.Count(rendered, "*wallet* `"); n != 3 {
		t.Fatalf("expected 3 entity traces, got %d:\n%s", n, rendered)
	}
}

func TestTrackerDebounceRenotifyAndRecovery(t *testing.T) {
	ctx := context.Background()
	spy := &spyNotifier{}
	marker := newSpyMarker()
	tr := incident.NewTracker(spy, marker, incident.TrackerConfig{RenotifyEvery: 4 * time.Hour})

	base := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	policy := core.AlertingPolicy{AfterHitsWarning: 2, AfterHitsCritical: 1}

	f1 := core.Finding{
		ID: "fnd_1", CheckName: "wallet_alerts", Fingerprint: "fp_1",
		TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: "w1",
		Verdict: core.VerdictLate, Severity: core.SeverityWarning, FailedHop: "webhook_delivered",
		State: core.FindingOpen, ConsecutiveHits: 1, FirstSeenAt: base, LastSeenAt: base,
	}

	// Hit 1 (warning, threshold=2) -> debounced, no notification.
	_ = tr.ProcessRun(ctx, "wallet_alerts", policy, core.SaveRunResult{OpenFindings: []core.Finding{f1}}, base)
	if len(spy.incidents) != 0 {
		t.Fatalf("expected debounce on hit 1, got %d alerts", len(spy.incidents))
	}

	// Hit 2 -> passes threshold -> opens incident.
	f1.ConsecutiveHits = 2
	t2 := base.Add(5 * time.Minute)
	_ = tr.ProcessRun(ctx, "wallet_alerts", policy, core.SaveRunResult{OpenFindings: []core.Finding{f1}}, t2)
	if len(spy.incidents) != 1 || spy.incidents[0].IsReminder {
		t.Fatalf("expected 1 open alert on hit 2, got %+v", spy.incidents)
	}

	// Simulate store update after notification.
	f1.NotifyCount = 1
	f1.LastNotifiedAt = &t2

	// 1h later (< 4h renotify_every) -> suppressed.
	t3 := t2.Add(1 * time.Hour)
	_ = tr.ProcessRun(ctx, "wallet_alerts", policy, core.SaveRunResult{OpenFindings: []core.Finding{f1}}, t3)
	if len(spy.incidents) != 1 {
		t.Fatalf("expected reminder suppressed before renotify_every, got %d", len(spy.incidents))
	}

	// 4h later -> sends reminder.
	t4 := t2.Add(4 * time.Hour)
	_ = tr.ProcessRun(ctx, "wallet_alerts", policy, core.SaveRunResult{OpenFindings: []core.Finding{f1}}, t4)
	if len(spy.incidents) != 2 || !spy.incidents[1].IsReminder {
		t.Fatalf("expected reminder at +4h, got %+v", spy.incidents)
	}

	// Partial recovery (f2 still open in same group) -> must NOT send resolved yet.
	f2 := f1
	f2.ID = "fnd_2"
	f2.EntityID = "w2"
	f1Resolved := f1
	f1Resolved.State = core.FindingResolved
	t5 := t4.Add(10 * time.Minute)
	f1Resolved.ResolvedAt = &t5
	_ = tr.ProcessRun(ctx, "wallet_alerts", policy, core.SaveRunResult{
		OpenFindings:     []core.Finding{f2},
		ResolvedFindings: []core.Finding{f1Resolved},
	}, t5)
	if len(spy.resolved) != 0 {
		t.Fatalf("expected no recovery while another finding in group is still open, got %d", len(spy.resolved))
	}

	// Full group recovery -> sends 1 green recovery notice.
	f2Resolved := f2
	f2Resolved.State = core.FindingResolved
	t6 := t5.Add(5 * time.Minute)
	f2Resolved.ResolvedAt = &t6
	_ = tr.ProcessRun(ctx, "wallet_alerts", policy, core.SaveRunResult{
		OpenFindings:     nil,
		ResolvedFindings: []core.Finding{f2Resolved},
	}, t6)
	if len(spy.resolved) != 1 || spy.resolved[0].ResolvedCount != 1 {
		t.Fatalf("expected 1 recovery alert on full group resolve, got %+v", spy.resolved)
	}
}

func TestTrackerRecoveryIndependentOfResolvedRowOrder(t *testing.T) {
	base := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	resolvedAt := base.Add(10 * time.Minute)
	mk := func(id string, notifyCount int, firstSeen time.Time) core.Finding {
		return core.Finding{
			ID: id, CheckName: "wallet_alerts", Fingerprint: "fp_" + id,
			TenantID: "t1", EnvironmentID: "env1", EntityType: "wallet", EntityID: id,
			Verdict: core.VerdictMissed, Severity: core.SeverityCritical, FailedHop: "webhook_delivered",
			State: core.FindingResolved, NotifyCount: notifyCount, FirstSeenAt: firstSeen, ResolvedAt: &resolvedAt,
		}
	}
	notified := mk("a", 1, base)
	unnotified := mk("b", 0, base.Add(-time.Minute))

	tests := []struct {
		name     string
		resolved []core.Finding
	}{
		{"unnotified row first", []core.Finding{unnotified, notified}},
		{"notified row first", []core.Finding{notified, unnotified}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spy := &spyNotifier{}
			// Fresh tracker simulates a restart: notification history only comes from the rows.
			tr := incident.NewTracker(spy, newSpyMarker(), incident.TrackerConfig{})
			err := tr.ProcessRun(context.Background(), "wallet_alerts", core.AlertingPolicy{}, core.SaveRunResult{ResolvedFindings: tt.resolved}, resolvedAt)
			if err != nil {
				t.Fatalf("ProcessRun: %v", err)
			}
			if len(spy.resolved) != 1 {
				t.Fatalf("expected exactly 1 recovery, got %d", len(spy.resolved))
			}
			got := spy.resolved[0]
			if got.ResolvedCount != 2 || !got.FirstSeenAt.Equal(unnotified.FirstSeenAt) {
				t.Fatalf("expected 2 resolved findings with first_seen %v, got count=%d first_seen=%v", unnotified.FirstSeenAt, got.ResolvedCount, got.FirstSeenAt)
			}
		})
	}
}

func TestTrackerInfraErrorsThresholdAndBackoff(t *testing.T) {
	ctx := context.Background()
	spy := &spyNotifier{}
	tr := incident.NewTracker(spy, nil, incident.TrackerConfig{
		RenotifyEvery:       4 * time.Hour,
		InfraErrorThreshold: 3,
	})
	base := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	dbErr := errors.New("connection refused")

	_ = tr.ReportInfraError(ctx, "wallet_alerts", 1, dbErr, base)
	_ = tr.ReportInfraError(ctx, "wallet_alerts", 2, dbErr, base.Add(5*time.Minute))
	if len(spy.infra) != 0 {
		t.Fatalf("expected no infra alert below threshold 3, got %d", len(spy.infra))
	}

	_ = tr.ReportInfraError(ctx, "wallet_alerts", 3, dbErr, base.Add(10*time.Minute))
	if len(spy.infra) != 1 {
		t.Fatalf("expected infra alert at consecutive=3, got %d", len(spy.infra))
	}

	// Consecutive=4 within renotify window -> suppressed.
	_ = tr.ReportInfraError(ctx, "wallet_alerts", 4, dbErr, base.Add(15*time.Minute))
	if len(spy.infra) != 1 {
		t.Fatalf("expected infra alert backoff, got %d", len(spy.infra))
	}

	// After a successful run, backoff resets.
	_ = tr.ProcessRun(ctx, "wallet_alerts", core.AlertingPolicy{}, core.SaveRunResult{}, base.Add(20*time.Minute))
	_ = tr.ReportInfraError(ctx, "wallet_alerts", 3, dbErr, base.Add(25*time.Minute))
	if len(spy.infra) != 2 {
		t.Fatalf("expected infra alert after recovery reset, got %d", len(spy.infra))
	}
}

func TestTrackerNopNotifierDoesNotMarkFindings(t *testing.T) {
	marker := newSpyMarker()
	tr := incident.NewTracker(incident.NopNotifier{}, marker, incident.TrackerConfig{})
	now := time.Date(2026, time.December, 16, 14, 0, 0, 0, time.UTC)
	resolvedAt := now.Add(time.Minute)

	open := core.Finding{
		ID: "f1", CheckName: "wallet_alerts", TenantID: "t1", EnvironmentID: "env1",
		FailedHop: "hop", Severity: core.SeverityCritical, ConsecutiveHits: 1,
		State: core.FindingOpen, FirstSeenAt: now, LastSeenAt: now,
	}
	if err := tr.ProcessRun(context.Background(), "wallet_alerts", core.AlertingPolicy{AfterHitsCritical: 1}, core.SaveRunResult{OpenFindings: []core.Finding{open}}, now); err != nil {
		t.Fatalf("ProcessRun open: %v", err)
	}
	resolved := open
	resolved.State = core.FindingResolved
	resolved.ResolvedAt = &resolvedAt
	resolved.NotifyCount = 1
	if err := tr.ProcessRun(context.Background(), "wallet_alerts", core.AlertingPolicy{AfterHitsCritical: 1}, core.SaveRunResult{ResolvedFindings: []core.Finding{resolved}}, resolvedAt); err != nil {
		t.Fatalf("ProcessRun resolved: %v", err)
	}
	if len(marker.marked) != 0 || len(marker.recovered) != 0 {
		t.Fatalf("expected NopNotifier not to mark delivery metadata, marked=%v recovered=%v", marker.marked, marker.recovered)
	}
}

func TestSlackNotifierWebhookPayloadAndSecretSafety(t *testing.T) {
	ctx := context.Background()

	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	n := incident.NewSlackNotifier(srv.URL+"/services/T/B/SECRET_TOKEN", "", "#billing-recon-alerts", srv.Client(), nil)

	obs1 := time.Date(2026, 12, 16, 14, 7, 15, 0, time.UTC)
	obs2 := time.Date(2026, 12, 16, 14, 7, 16, 0, time.UTC)
	lag1 := int64(1000)
	maxLag := int64((18*time.Minute + 40*time.Second) / time.Millisecond)
	val := decimal.RequireFromString("-18.90")
	exp := decimal.RequireFromString("0.00")
	drift := decimal.RequireFromString("18.90")

	grp := incident.IncidentGroup{
		Key: incident.GroupKey{
			CheckName:     "wallet_alerts",
			TenantID:      "t_acme",
			EnvironmentID: "env_prod",
			FailedHop:     "webhook_delivered",
		},
		Verdict:       core.VerdictMissed,
		Severity:      core.SeverityCritical,
		AffectedCount: 1,
		MaxLagMs:      &maxLag,
		WorstValue:    &val,
		Currency:      "USD",
		Findings: []core.Finding{
			{
				EntityType:    "wallet",
				EntityID:      "wlt_01J9",
				CustomerID:    "cus_01J2",
				ActualValue:   &val,
				ExpectedValue: &exp,
				DriftValue:    &drift,
				Hops: []core.Hop{
					{Name: "alert_evaluated", Status: core.HopOK, ObservedAt: &obs1, Detail: "value=-18.90"},
					{Name: "event_persisted", Status: core.HopOK, ObservedAt: &obs2, LagMs: &lag1, RefID: "se_123"},
					{Name: "webhook_delivered", Status: core.HopFailed, Detail: `reason="svix 503" <!channel>`},
				},
			},
		},
	}

	if err := n.NotifyIncident(ctx, grp); err != nil {
		t.Fatalf("NotifyIncident: %v", err)
	}
	// Webhook mode must not send a channel override (Slack returns 404 for it).
	if ch, ok := received["channel"]; ok {
		t.Errorf("webhook payload must not carry channel override, got %v", ch)
	}
	fallback, _ := received["text"].(string)
	if want := "[RECON MISSED] wallet_alerts | tenant=t_acme (env_prod) | failed_hop=webhook_delivered | 1 wallet"; !strings.Contains(fallback, want) {
		t.Errorf("notification fallback missing %q, got %q", want, fallback)
	}
	attachments, _ := received["attachments"].([]any)
	if len(attachments) != 1 || attachments[0].(map[string]any)["color"] != "#E01E5A" {
		t.Errorf("expected one critical-red attachment, got %v", received["attachments"])
	}

	text := slackTexts(t, received)
	for _, want := range []string{
		"wallet_alerts: webhook_delivered missing · 1 wallet",
		"max lag 18m 40s",
		"worst value -18.90 USD",
		"*wallet* `wlt_01J9` · customer `cus_01J2`",
		"alert_evaluated",
		"event_persisted +1s",
		"*webhook_delivered*",
		`reason="svix 503" &lt;!channel&gt;`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Slack payload missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "<!channel>") {
		t.Errorf("check detail must be escaped so it cannot ping the channel:\n%s", text)
	}

	// Verify transport errors do NOT leak webhook secret URL.
	badClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp: connection refused")
		}),
	}
	secretURL := "https://hooks.slack.com/services/T000/B000/SUPER_SECRET_WEBHOOK"
	badNotifier := incident.NewSlackNotifier(secretURL, "", "", badClient, nil)
	err := badNotifier.NotifyInfraError(ctx, incident.InfraAlert{CheckName: "wallet_alerts", ConsecutiveErrors: 3, Error: "boom"})
	if err == nil {
		t.Fatal("expected error from broken transport")
	}
	if strings.Contains(err.Error(), "SUPER_SECRET_WEBHOOK") {
		t.Fatalf("webhook secret leaked in error string: %v", err)
	}
}

func TestFormatIncidentDriftSummary(t *testing.T) {
	alertedAt := time.Date(2026, 12, 17, 7, 2, 54, 0, time.UTC)
	actual := decimal.RequireFromString("40")
	threshold := decimal.RequireFromString("50")
	overshoot := decimal.RequireFromString("10")
	finding := func(alertID string) core.Finding {
		return core.Finding{
			EntityType: "wallet", EntityID: "wlt_1", CustomerID: "cus_1",
			ActualValue: &actual, ExpectedValue: &threshold, DriftValue: &overshoot,
			Hops: []core.Hop{{Name: "alert_evaluated", Status: core.HopLate, ObservedAt: &alertedAt, RefID: alertID}},
		}
	}
	lag := int64(665)
	grp := incident.IncidentGroup{
		Key:           incident.GroupKey{CheckName: "wallet_alerts", TenantID: "t1", EnvironmentID: "env1", FailedHop: "alert_evaluated"},
		Verdict:       core.VerdictDrift,
		Severity:      core.SeverityWarning,
		AffectedCount: 2,
		MaxLagMs:      &lag,
		WorstValue:    &actual,
		Findings:      []core.Finding{finding("al_1"), finding("al_2")},
	}

	text := slackTexts(t, incident.FormatIncident(grp))
	for _, want := range []string{
		"wallet_alerts: alert_evaluated fired past threshold · 1 wallet, 2 findings",
		"overshoot 10.00 (20% past 50.00)",
		"2026-12-17 07:02:54Z",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("drift card missing %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"max lag", "worst value", "2 wallets"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("drift card must not show %q:\n%s", unwanted, text)
		}
	}
}

// slackTexts joins every "text" value in a payload.
func slackTexts(t *testing.T, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	var texts []string
	var walk func(any)
	walk = func(node any) {
		switch v := node.(type) {
		case map[string]any:
			for key, child := range v {
				if s, ok := child.(string); ok && key == "text" {
					texts = append(texts, s)
					continue
				}
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(tree)
	return strings.Join(texts, "\n")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
