package wallet_alerts

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/shopspring/decimal"
)

type fakeWalletAlertSources struct {
	scope               sources.Scope
	envConfigs          []sources.EnvAlertConfig
	debitedWallets      []sources.WalletRecord
	latestAlertLogs     map[string]sources.AlertLogRecord
	alertLogs           []sources.AlertLogRecord
	systemEvents        []sources.SystemEventRecord
	customerMap         map[string]string
	hasClickHouse       bool
	usageActivities     []sources.UsageActivity
	hasTemporal         bool
	workflows           map[string][]sources.WorkflowExecution
	seenExtraWallets    []string
	seenExtraLogs       []string
	seenUsageEnvs       []sources.TenantEnv
	seenWorkflowStart   time.Time
	workflowQueryCalled bool
	balancesBefore      map[string]decimal.Decimal
}

var _ sources.WalletAlertSources = (*fakeWalletAlertSources)(nil)

func (f *fakeWalletAlertSources) Ping(context.Context) error { return nil }
func (f *fakeWalletAlertSources) Close() error               { return nil }
func (f *fakeWalletAlertSources) Scope() sources.Scope       { return f.scope }
func (f *fakeWalletAlertSources) HasClickHouse() bool        { return f.hasClickHouse }
func (f *fakeWalletAlertSources) HasTemporal() bool          { return f.hasTemporal }

func (f *fakeWalletAlertSources) ListEnvAlertConfigs(_ context.Context, scope sources.Scope) ([]sources.EnvAlertConfig, error) {
	var out []sources.EnvAlertConfig
	for _, c := range f.envConfigs {
		if scope.AllowsTenant(c.TenantID) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeWalletAlertSources) ListDebitedWallets(_ context.Context, _ []sources.TenantEnv, _, _ time.Time, extraWalletIDs []string, _ int) ([]sources.WalletRecord, error) {
	f.seenExtraWallets = append([]string(nil), extraWalletIDs...)
	return f.debitedWallets, nil
}

func (f *fakeWalletAlertSources) GetLatestAlertLogs(_ context.Context, _ []sources.TenantEnv, entityIDs []string, _ string) (map[string]sources.AlertLogRecord, error) {
	out := make(map[string]sources.AlertLogRecord)
	for _, id := range entityIDs {
		if al, ok := f.latestAlertLogs[id]; ok {
			out[id] = al
		}
	}
	return out, nil
}

func (f *fakeWalletAlertSources) ListAlertLogs(_ context.Context, scope sources.Scope, _, _ time.Time, extraAlertLogIDs []string, _ int) ([]sources.AlertLogRecord, error) {
	f.seenExtraLogs = append([]string(nil), extraAlertLogIDs...)
	var out []sources.AlertLogRecord
	for _, al := range f.alertLogs {
		if scope.AllowsTenant(al.TenantID) {
			out = append(out, al)
		}
	}
	return out, nil
}

func (f *fakeWalletAlertSources) ListSystemEventsForEntities(_ context.Context, _ []sources.TenantEnv, _ []string, _ []string, _, _ time.Time) ([]sources.SystemEventRecord, error) {
	return f.systemEvents, nil
}

func (f *fakeWalletAlertSources) GetBalancesBeforeAlerts(_ context.Context, alerts []sources.AlertLogRecord) (map[string]decimal.Decimal, error) {
	out := make(map[string]decimal.Decimal)
	for _, al := range alerts {
		if before, ok := f.balancesBefore[al.ID]; ok {
			out[al.ID] = before
		}
	}
	return out, nil
}

func (f *fakeWalletAlertSources) MapExternalCustomersWithPrepaidWallets(_ context.Context, _ []sources.TenantEnv, _ []string) (map[string]string, error) {
	if f.customerMap == nil {
		return map[string]string{}, nil
	}
	return f.customerMap, nil
}

func (f *fakeWalletAlertSources) ListActiveUsageCustomers(_ context.Context, envs []sources.TenantEnv, from, to time.Time, _ int) ([]sources.UsageActivity, error) {
	f.seenUsageEnvs = append([]sources.TenantEnv(nil), envs...)
	allowed := make(map[sources.TenantEnv]struct{}, len(envs))
	for _, e := range envs {
		allowed[e] = struct{}{}
	}
	var out []sources.UsageActivity
	for _, act := range f.usageActivities {
		if act.MaxIngestedAt.Before(from) || act.MaxIngestedAt.After(to) {
			continue
		}
		if _, ok := allowed[sources.TenantEnv{TenantID: act.TenantID, EnvironmentID: act.EnvironmentID}]; ok {
			out = append(out, act)
		}
	}
	return out, nil
}

func (f *fakeWalletAlertSources) ListUsageAlertWorkflows(_ context.Context, startAfter time.Time) (map[string][]sources.WorkflowExecution, error) {
	f.workflowQueryCalled = true
	f.seenWorkflowStart = startAfter
	if f.workflows == nil {
		return map[string][]sources.WorkflowExecution{}, nil
	}
	return f.workflows, nil
}

func boolPtr(b bool) *bool           { return &b }
func strPtr(s string) *string        { return &s }
func timePtr(t time.Time) *time.Time { return &t }

func defaultTestCheck(now time.Time) *Check {
	cfg := config.Default().Checks.WalletAlerts
	chk := New(cfg, nil)
	chk.now = func() time.Time { return now }
	return chk
}

func belowSettings(enabled bool, crit, warn, info string) *sources.AlertSettings {
	s := &sources.AlertSettings{
		AlertEnabled:       boolPtr(enabled),
		AlertThresholdType: sources.AlertThresholdTypeAbsolute,
	}
	if crit != "" {
		s.Critical = &sources.AlertThreshold{Threshold: decimal.RequireFromString(crit), Condition: sources.AlertConditionBelow}
	}
	if warn != "" {
		s.Warning = &sources.AlertThreshold{Threshold: decimal.RequireFromString(warn), Condition: sources.AlertConditionBelow}
	}
	if info != "" {
		s.Info = &sources.AlertThreshold{Threshold: decimal.RequireFromString(info), Condition: sources.AlertConditionBelow}
	}
	return s
}

func TestEvaluateAlertState(t *testing.T) {
	below := belowSettings(true, "10", "50", "100")
	above := &sources.AlertSettings{
		AlertEnabled: boolPtr(true),
		Critical:     &sources.AlertThreshold{Threshold: decimal.NewFromInt(100), Condition: sources.AlertConditionAbove},
		Warning:      &sources.AlertThreshold{Threshold: decimal.NewFromInt(50), Condition: sources.AlertConditionAbove},
		Info:         &sources.AlertThreshold{Threshold: decimal.NewFromInt(10), Condition: sources.AlertConditionAbove},
	}

	tests := []struct {
		name      string
		settings  *sources.AlertSettings
		value     string
		wantState sources.AlertState
		wantOK    bool
	}{
		{"nil settings", nil, "5", "", false},
		{"empty settings", &sources.AlertSettings{AlertEnabled: boolPtr(true)}, "5", "", false},
		{"below critical exact boundary", below, "10", sources.AlertStateInAlarm, true},
		{"below critical negative", below, "-5", sources.AlertStateInAlarm, true},
		{"below warning exact boundary", below, "50", sources.AlertStateWarning, true},
		{"below warning mid", below, "25", sources.AlertStateWarning, true},
		{"below info exact boundary", below, "100", sources.AlertStateInfo, true},
		{"below ok", below, "100.01", sources.AlertStateOK, true},
		{"above critical exact boundary", above, "100", sources.AlertStateInAlarm, true},
		{"above warning exact boundary", above, "50", sources.AlertStateWarning, true},
		{"above info exact boundary", above, "10", sources.AlertStateInfo, true},
		{"above ok", above, "9.99", sources.AlertStateOK, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state, _, ok := EvaluateAlertState(tc.settings, decimal.RequireFromString(tc.value))
			if ok != tc.wantOK || state != tc.wantState {
				t.Fatalf("EvaluateAlertState(%s) = (%q, %v), want (%q, %v)", tc.value, state, ok, tc.wantState, tc.wantOK)
			}
		})
	}
}

func TestSanitizeFailureReason(t *testing.T) {
	got := sanitizeFailureReason("Post https://hooks.example.com/a(b)/token=abc: dial tcp: refused")
	if strings.Contains(got, "token") || strings.Contains(got, "hooks.example.com") {
		t.Fatalf("url leaked: %q", got)
	}
}

func TestAlertSettingsHelpers(t *testing.T) {
	walletS := belowSettings(true, "5", "", "")
	envS := belowSettings(true, "20", "", "")

	if got := ResolveWalletAlertSettings(walletS, envS); got != walletS {
		t.Fatalf("expected wallet settings to win over env settings")
	}
	if got := ResolveWalletAlertSettings(nil, envS); got != envS {
		t.Fatalf("expected env fallback when wallet settings are nil")
	}

	if got := ExpectedWebhookEvent(alertTypeLowCreditBalance, sources.AlertStateInAlarm); got != eventCreditBalanceDropped {
		t.Fatalf("ExpectedWebhookEvent credit in_alarm = %q", got)
	}
	if got := ExpectedWebhookEvent(alertTypeLowCreditBalance, sources.AlertStateOK); got != eventCreditBalanceRecovered {
		t.Fatalf("ExpectedWebhookEvent credit ok = %q", got)
	}
	if got := ExpectedWebhookEvent(alertTypeLowOngoingBalance, sources.AlertStateWarning); got != eventOngoingBalanceDropped {
		t.Fatalf("ExpectedWebhookEvent ongoing warning = %q", got)
	}
	if got := ExpectedWebhookEvent(alertTypeLowOngoingBalance, sources.AlertStateOK); got != eventOngoingBalanceRecovered {
		t.Fatalf("ExpectedWebhookEvent ongoing ok = %q", got)
	}

	thrBelow := &sources.AlertThreshold{Threshold: decimal.NewFromInt(100), Condition: sources.AlertConditionBelow}
	if got := ComputeOvershoot(decimal.NewFromInt(70), thrBelow); !got.Equal(decimal.NewFromInt(30)) {
		t.Fatalf("ComputeOvershoot below = %s, want 30", got)
	}
	if got := ComputeOvershoot(decimal.NewFromInt(120), thrBelow); !got.Equal(decimal.Zero) {
		t.Fatalf("ComputeOvershoot clamped = %s, want 0", got)
	}
	if !ExceedsOvershootSLA(decimal.NewFromInt(60), thrBelow, 50, 0) {
		t.Fatal("expected absolute currency overshoot to exceed SLA")
	}
	if !ExceedsOvershootSLA(decimal.NewFromInt(30), thrBelow, 500, 25) {
		t.Fatal("expected percentage overshoot (30% > 25%) to exceed SLA")
	}
	if ExceedsOvershootSLA(decimal.NewFromInt(10), thrBelow, 50, 25) {
		t.Fatal("expected small overshoot to stay within SLA")
	}
	if ExceedsOvershootSLA(decimal.NewFromInt(10), thrBelow, math.Inf(1), math.NaN()) {
		t.Fatal("expected non-finite limits to be ignored without panicking")
	}

	if got := WorkflowID("t1", "e1", "cust_1"); got != "wf_UsageAlertWorkflow_t1_e1_cust_1" {
		t.Fatalf("WorkflowID = %q", got)
	}
}

func TestTrackCredit(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	win := core.Window{Start: now.Add(-15 * time.Minute), End: now}

	t.Run("breached wallet missing alert_logs critical when <=0 and warning when >0", func(t *testing.T) {
		src := &fakeWalletAlertSources{
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "50", "")},
			},
			debitedWallets: []sources.WalletRecord{
				{
					ID: "w_crit", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c1", Currency: "USD",
					CreditBalance: decimal.Zero, UpdatedAt: now, LastDebitAt: timePtr(now.Add(-2 * time.Minute)),
				},
				{
					ID: "w_warn", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c2", Currency: "USD",
					CreditBalance: decimal.NewFromInt(25), UpdatedAt: now, LastDebitAt: timePtr(now.Add(-2 * time.Minute)),
				},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 2 {
			t.Fatalf("len(evals) = %d, want 2", len(evals))
		}
		byID := map[string]core.Evaluation{}
		for _, e := range evals {
			byID[e.EntityID] = e
		}
		if e := byID["w_crit"]; e.Verdict != core.VerdictMissed || e.Severity != core.SeverityCritical || e.FailedHop != "alert_evaluated" {
			t.Fatalf("w_crit unexpected: %+v", e)
		}
		if e := byID["w_warn"]; e.Verdict != core.VerdictMissed || e.Severity != core.SeverityWarning || e.FailedHop != "alert_evaluated" {
			t.Fatalf("w_warn unexpected: %+v", e)
		}
	})

	t.Run("already in_alarm produces ok without false positive on state-transition dedup", func(t *testing.T) {
		recentAt := now.Add(-10 * time.Minute)
		ancientAt := now.Add(-48 * time.Hour)
		src := &fakeWalletAlertSources{
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")},
			},
			debitedWallets: []sources.WalletRecord{
				{ID: "w_recent", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c1", CreditBalance: decimal.NewFromInt(5), UpdatedAt: now},
				{ID: "w_ancient", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c2", CreditBalance: decimal.NewFromInt(3), UpdatedAt: now},
			},
			latestAlertLogs: map[string]sources.AlertLogRecord{
				"w_recent":  {ID: "al_1", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_recent", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", CreatedAt: recentAt},
				"w_ancient": {ID: "al_2", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_ancient", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", CreatedAt: ancientAt},
			},
			systemEvents: []sources.SystemEventRecord{
				{
					ID: "se_1", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_recent",
					EventName: eventCreditBalanceDropped, WebhookMessageID: strPtr("msg_1"),
					CreatedAt: recentAt.Add(200 * time.Millisecond), PublishedAt: timePtr(recentAt.Add(2 * time.Second)),
				},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 2 {
			t.Fatalf("len(evals) = %d, want 2", len(evals))
		}
		for _, e := range evals {
			if e.Verdict != core.VerdictOK {
				t.Fatalf("wallet %s verdict = %s, want ok (hops=%+v)", e.EntityID, e.Verdict, e.Hops)
			}
		}
	})

	t.Run("escalation warning to in_alarm without new alert_logs is missed", func(t *testing.T) {
		src := &fakeWalletAlertSources{
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "50", "")},
			},
			debitedWallets: []sources.WalletRecord{
				{ID: "w_esc", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c1", CreditBalance: decimal.NewFromInt(5), UpdatedAt: now},
			},
			latestAlertLogs: map[string]sources.AlertLogRecord{
				"w_esc": {ID: "al_warn", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_esc", AlertType: alertTypeLowCreditBalance, AlertStatus: "warning", CreatedAt: now.Add(-5 * time.Minute)},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 1 || evals[0].Verdict != core.VerdictMissed || evals[0].FailedHop != "alert_evaluated" {
			t.Fatalf("unexpected escalation eval: %+v", evals)
		}
	})

	t.Run("disabled or percentage wallets are skipped", func(t *testing.T) {
		pctSettings := belowSettings(true, "20", "", "")
		pctSettings.AlertThresholdType = sources.AlertThresholdTypePercentage

		src := &fakeWalletAlertSources{
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")},
			},
			debitedWallets: []sources.WalletRecord{
				{ID: "w_disabled", TenantID: "t1", EnvironmentID: "e1", CreditBalance: decimal.Zero, AlertSettings: belowSettings(false, "10", "", "")},
				{ID: "w_pct", TenantID: "t1", EnvironmentID: "e1", CreditBalance: decimal.Zero, AlertSettings: pctSettings},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 0 {
			t.Fatalf("expected 0 evals for disabled/percentage wallets, got %d: %+v", len(evals), evals)
		}
	})

	t.Run("wallet recovered back above threshold auto-resolves Set C open finding", func(t *testing.T) {
		fp := creditBreachFingerprint("t1", "e1", "w_rec")
		wOpen := core.Window{
			Start: now.Add(-15 * time.Minute),
			End:   now,
			OpenEntities: []core.OpenEntityRef{
				{TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w_rec", Fingerprint: fp},
			},
		}
		src := &fakeWalletAlertSources{
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")},
			},
			debitedWallets: []sources.WalletRecord{
				{ID: "w_rec", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c1", CreditBalance: decimal.NewFromInt(200), UpdatedAt: now},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), wOpen, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(src.seenExtraWallets) != 1 || src.seenExtraWallets[0] != "w_rec" {
			t.Fatalf("expected w_rec passed in extraWalletIDs, got %v", src.seenExtraWallets)
		}
		if len(evals) != 1 || evals[0].Verdict != core.VerdictOK || evals[0].Fingerprint != fp {
			t.Fatalf("expected auto-resolve ok eval, got %+v", evals)
		}
	})
}

func TestTrackWorkflow(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	win := core.Window{Start: now.Add(-30 * time.Minute), End: now.Add(-5 * time.Minute)}

	t.Run("skipped gracefully when ClickHouse or Temporal absent or disabled", func(t *testing.T) {
		src := &fakeWalletAlertSources{
			envConfigs:    []sources.EnvAlertConfig{{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")}},
			hasClickHouse: false,
			hasTemporal:   true,
			usageActivities: []sources.UsageActivity{
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext1", MinIngestedAt: now.Add(-20 * time.Minute), MaxIngestedAt: now.Add(-15 * time.Minute), EventCount: 5},
			},
			customerMap: map[string]string{sources.ExternalCustomerKey("t1", "e1", "ext1"): "c1"},
		}
		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run without CH: %v", err)
		}
		if len(evals) != 0 {
			t.Fatalf("expected 0 evals without CH, got %d", len(evals))
		}

		src.hasClickHouse = true
		src.hasTemporal = false
		evals, err = defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run without Temporal: %v", err)
		}
		if len(evals) != 0 {
			t.Fatalf("expected 0 evals without Temporal, got %d", len(evals))
		}

		src.hasTemporal = true
		chk := defaultTestCheck(now)
		chk.cfg.UsageAlertsEnabled = false
		evals, err = chk.Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run with UsageAlertsEnabled=false: %v", err)
		}
		if len(evals) != 0 {
			t.Fatalf("expected 0 evals when UsageAlertsEnabled=false, got %d", len(evals))
		}
	})

	t.Run("disabled wallet_balance_alert_config skips tenant", func(t *testing.T) {
		src := &fakeWalletAlertSources{
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t_off", EnvironmentID: "e1", WalletAlert: belowSettings(false, "10", "", "")},
				{TenantID: "t_nil", EnvironmentID: "e1", WalletAlert: nil},
			},
			usageActivities: []sources.UsageActivity{
				{TenantID: "t_off", EnvironmentID: "e1", ExternalCustomerID: "ext1", MinIngestedAt: now.Add(-25 * time.Minute), MaxIngestedAt: now.Add(-20 * time.Minute), EventCount: 2},
			},
			customerMap: map[string]string{
				sources.ExternalCustomerKey("t_off", "e1", "ext1"): "c_off",
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 0 {
			t.Fatalf("expected 0 evals for disabled tenant, got %+v", evals)
		}
	})

	t.Run("workflow statuses, lag SLA, delay buffer, and custom schedule_delay_seconds", func(t *testing.T) {
		// Default delay = 5m30s, buffer = 5m, max_workflow_lag = 20m.
		// Custom env e_fast has schedule_delay_seconds = 60 (1m).
		t20Ago := now.Add(-20 * time.Minute)
		t6Ago := now.Add(-6 * time.Minute)

		src := &fakeWalletAlertSources{
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")},
				{TenantID: "t1", EnvironmentID: "e_fast", WalletAlert: belowSettings(true, "10", "", ""), UsageAlert: &sources.UsageAlertConfig{ScheduleDelaySeconds: 60}},
			},
			usageActivities: []sources.UsageActivity{
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_ok", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 3},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_late", MinIngestedAt: now.Add(-30 * time.Minute), MaxIngestedAt: now.Add(-30 * time.Minute), EventCount: 3},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_run_ok", MinIngestedAt: t6Ago, MaxIngestedAt: t6Ago, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_run_late", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_run_pending", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_failed_retry", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_failed", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_missing", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_grace", MinIngestedAt: t6Ago, MaxIngestedAt: t6Ago, EventCount: 1},
				// e_fast: 1m delay + 5m buffer = 6m; ingested 7m ago -> past deadline -> missed (while default 5m30s+5m=10m30s would still be ok)
				{TenantID: "t1", EnvironmentID: "e_fast", ExternalCustomerID: "ext_fast_miss", MinIngestedAt: now.Add(-7 * time.Minute), MaxIngestedAt: now.Add(-7 * time.Minute), EventCount: 1},
				// Continuous usage for 20h; the workflow picked up the newest event promptly. The lag SLA is
				// anchored on the newest event, so this must be OK (regression: staging false-LATE).
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_long_span", MinIngestedAt: now.Add(-20 * time.Hour), MaxIngestedAt: now.Add(-12 * time.Minute), EventCount: 12500},
				// A later execution (for newer usage past the window end) must not be judged against this
				// older event: the earlier on-time execution is the responsible one.
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_two_runs", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 4},
				// The only execution closed BEFORE the newest event, so it cannot have processed it: past deadline -> missed.
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_stale_only", MinIngestedAt: t20Ago, MaxIngestedAt: t20Ago, EventCount: 1},
			},
			customerMap: map[string]string{
				sources.ExternalCustomerKey("t1", "e1", "ext_ok"):            "c_ok",
				sources.ExternalCustomerKey("t1", "e1", "ext_late"):          "c_late",
				sources.ExternalCustomerKey("t1", "e1", "ext_run_ok"):        "c_run_ok",
				sources.ExternalCustomerKey("t1", "e1", "ext_run_late"):      "c_run_late",
				sources.ExternalCustomerKey("t1", "e1", "ext_run_pending"):   "c_run_pending",
				sources.ExternalCustomerKey("t1", "e1", "ext_failed_retry"):  "c_failed_retry",
				sources.ExternalCustomerKey("t1", "e1", "ext_failed"):        "c_failed",
				sources.ExternalCustomerKey("t1", "e1", "ext_missing"):       "c_missing",
				sources.ExternalCustomerKey("t1", "e1", "ext_grace"):         "c_grace",
				sources.ExternalCustomerKey("t1", "e_fast", "ext_fast_miss"): "c_fast_miss",
				sources.ExternalCustomerKey("t1", "e1", "ext_long_span"):     "c_long_span",
				sources.ExternalCustomerKey("t1", "e1", "ext_two_runs"):      "c_two_runs",
				sources.ExternalCustomerKey("t1", "e1", "ext_stale_only"):    "c_stale_only",
			},
			workflows: map[string][]sources.WorkflowExecution{
				WorkflowID("t1", "e1", "c_ok"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_ok"), RunID: "r1", Status: sources.WorkflowStatusCompleted,
					StartTime: t20Ago.Add(5 * time.Minute), CloseTime: timePtr(t20Ago.Add(6 * time.Minute)),
				}},
				WorkflowID("t1", "e1", "c_late"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_late"), RunID: "r2", Status: sources.WorkflowStatusCompleted,
					StartTime: now.Add(-24 * time.Minute), CloseTime: timePtr(now.Add(-2 * time.Minute)), // > 30m ago + 5m30s + 15m
				}},
				WorkflowID("t1", "e1", "c_run_ok"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_run_ok"), RunID: "r3", Status: sources.WorkflowStatusRunning,
					StartTime: t6Ago.Add(10 * time.Second),
				}},
				WorkflowID("t1", "e1", "c_run_late"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_run_late"), RunID: "r4", Status: sources.WorkflowStatusRunning,
					StartTime: t20Ago.Add(12 * time.Minute),
				}},
				WorkflowID("t1", "e1", "c_run_pending"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_run_pending"), RunID: "r4b", Status: sources.WorkflowStatusRunning,
					StartTime: t20Ago.Add(10 * time.Second),
				}},
				WorkflowID("t1", "e1", "c_failed_retry"): {
					{WorkflowID: WorkflowID("t1", "e1", "c_failed_retry"), RunID: "r5a", Status: sources.WorkflowStatusFailed,
						StartTime: t20Ago.Add(time.Minute), CloseTime: timePtr(t20Ago.Add(2 * time.Minute))},
					{WorkflowID: WorkflowID("t1", "e1", "c_failed_retry"), RunID: "r5b", Status: sources.WorkflowStatusCompleted,
						StartTime: t20Ago.Add(3 * time.Minute), CloseTime: timePtr(t20Ago.Add(4 * time.Minute))},
				},
				WorkflowID("t1", "e1", "c_failed"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_failed"), RunID: "r5", Status: sources.WorkflowStatusFailed,
					StartTime: t20Ago.Add(5 * time.Minute), CloseTime: timePtr(t20Ago.Add(6 * time.Minute)),
				}},
				WorkflowID("t1", "e1", "c_two_runs"): {
					{WorkflowID: WorkflowID("t1", "e1", "c_two_runs"), RunID: "r7a", Status: sources.WorkflowStatusCompleted,
						StartTime: t20Ago.Add(5 * time.Minute), CloseTime: timePtr(t20Ago.Add(6 * time.Minute))},
					{WorkflowID: WorkflowID("t1", "e1", "c_two_runs"), RunID: "r7b", Status: sources.WorkflowStatusCompleted,
						StartTime: now.Add(-4 * time.Minute), CloseTime: timePtr(now.Add(-3 * time.Minute))},
				},
				WorkflowID("t1", "e1", "c_stale_only"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_stale_only"), RunID: "r8", Status: sources.WorkflowStatusCompleted,
					StartTime: t20Ago.Add(-6 * time.Minute), CloseTime: timePtr(t20Ago.Add(-5 * time.Minute)),
				}},
				WorkflowID("t1", "e1", "c_long_span"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_long_span"), RunID: "r6", Status: sources.WorkflowStatusCompleted,
					StartTime: now.Add(-10 * time.Minute), CloseTime: timePtr(now.Add(-7 * time.Minute)),
				}},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		byCust := map[string]core.Evaluation{}
		for _, e := range evals {
			byCust[e.CustomerID] = e
		}

		want := map[string]struct {
			verdict core.Verdict
			sev     core.Severity
			hop     string
		}{
			"c_ok":           {core.VerdictOK, core.SeverityInfo, ""},
			"c_late":         {core.VerdictLate, core.SeverityWarning, "workflow_executed"},
			"c_run_ok":       {core.VerdictOK, core.SeverityInfo, ""},
			"c_run_late":     {core.VerdictLate, core.SeverityWarning, "workflow_executed"},
			"c_run_pending":  {core.VerdictOK, core.SeverityInfo, ""},
			"c_failed_retry": {core.VerdictOK, core.SeverityInfo, ""},
			"c_failed":       {core.VerdictMissed, core.SeverityCritical, "workflow_executed"},
			"c_missing":      {core.VerdictMissed, core.SeverityCritical, "workflow_executed"},
			"c_grace":        {core.VerdictOK, core.SeverityInfo, ""},
			"c_fast_miss":    {core.VerdictMissed, core.SeverityCritical, "workflow_executed"},
			"c_long_span":    {core.VerdictOK, core.SeverityInfo, ""},
			"c_two_runs":     {core.VerdictOK, core.SeverityInfo, ""},
			"c_stale_only":   {core.VerdictMissed, core.SeverityCritical, "workflow_executed"},
		}

		for custID, w := range want {
			got, ok := byCust[custID]
			if !ok {
				t.Fatalf("missing evaluation for %s", custID)
			}
			if got.Verdict != w.verdict || got.Severity != w.sev || got.FailedHop != w.hop {
				t.Errorf("%s: got (%s, %s, %q), want (%s, %s, %q)", custID, got.Verdict, got.Severity, got.FailedHop, w.verdict, w.sev, w.hop)
			}
		}
	})

	t.Run("Set C open workflow finding auto-resolves on subsequent completion", func(t *testing.T) {
		fp := usageWorkflowFingerprint("t1", "e1", "c_open")
		wOpen := core.Window{
			Start: win.Start,
			End:   win.End,
			OpenEntities: []core.OpenEntityRef{
				{
					TenantID: "t1", EnvironmentID: "e1", CustomerID: "c_open",
					EntityType: "customer", EntityID: "c_open", Fingerprint: fp,
					FirstSeenAt: now.Add(-40 * time.Minute),
				},
			},
		}
		src := &fakeWalletAlertSources{
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")},
			},
			workflows: map[string][]sources.WorkflowExecution{
				WorkflowID("t1", "e1", "c_open"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_open"), RunID: "r_recover",
					Status:    sources.WorkflowStatusCompleted,
					StartTime: now.Add(-10 * time.Minute),
					CloseTime: timePtr(now.Add(-9 * time.Minute)),
				}},
			},
		}

		evals, err := defaultTestCheck(now).Run(context.Background(), wOpen, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 1 || evals[0].Verdict != core.VerdictOK || evals[0].Fingerprint != fp {
			t.Fatalf("expected auto-resolve ok for open customer, got %+v", evals)
		}
	})

	t.Run("Set C open workflow finding does not resolve against older completion", func(t *testing.T) {
		fp := usageWorkflowFingerprint("t1", "e1", "c_stale_open")
		usageAt := now.Add(-30 * time.Minute)
		wOpen := core.Window{
			Start: win.Start,
			End:   win.End,
			OpenEntities: []core.OpenEntityRef{
				{
					TenantID: "t1", EnvironmentID: "e1", CustomerID: "c_stale_open",
					EntityType: "customer", EntityID: "c_stale_open", Fingerprint: fp,
					FirstSeenAt: now.Add(-15 * time.Minute),
					Hops: []core.Hop{
						{Name: "usage_ingested", Metadata: map[string]any{"max_ingested_at": usageAt.UTC().Format(time.RFC3339Nano)}},
					},
				},
			},
		}
		src := &fakeWalletAlertSources{
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs: []sources.EnvAlertConfig{
				{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")},
			},
			workflows: map[string][]sources.WorkflowExecution{
				WorkflowID("t1", "e1", "c_stale_open"): {{
					WorkflowID: WorkflowID("t1", "e1", "c_stale_open"), RunID: "r_old",
					Status:    sources.WorkflowStatusCompleted,
					StartTime: usageAt.Add(-5 * time.Minute),
					CloseTime: timePtr(usageAt.Add(-2 * time.Minute)),
				}},
			},
		}
		evals, err := defaultTestCheck(now).Run(context.Background(), wOpen, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 1 || evals[0].Verdict != core.VerdictMissed {
			t.Fatalf("expected stale completion not to resolve open finding, got %+v", evals)
		}
	})

	t.Run("CONTINUED_AS_NEW follows to completed successor", func(t *testing.T) {
		usageAt := now.Add(-30 * time.Minute)
		canAt := usageAt.Add(time.Minute)
		wfID := WorkflowID("t1", "e1", "c_can")
		execs := []sources.WorkflowExecution{
			{WorkflowID: wfID, RunID: "r1", Status: sources.WorkflowStatusContinuedAsNew, StartTime: usageAt.Add(-10 * time.Minute), CloseTime: &canAt},
			{WorkflowID: wfID, RunID: "r2", Status: sources.WorkflowStatusCompleted, StartTime: canAt.Add(time.Second), CloseTime: timePtr(canAt.Add(30 * time.Second))},
		}
		got := selectResponsibleExecution(execs, usageAt)
		if got == nil || got.RunID != "r2" {
			t.Fatalf("expected successor r2, got %+v", got)
		}
	})

	t.Run("CONTINUED_AS_NEW to failed successor uses completed retry", func(t *testing.T) {
		usageAt := now.Add(-30 * time.Minute)
		canAt := usageAt.Add(time.Minute)
		wfID := WorkflowID("t1", "e1", "c_can_retry")
		execs := []sources.WorkflowExecution{
			{WorkflowID: wfID, RunID: "r1", Status: sources.WorkflowStatusContinuedAsNew, StartTime: usageAt.Add(-10 * time.Minute), CloseTime: &canAt},
			{WorkflowID: wfID, RunID: "r2", Status: sources.WorkflowStatusFailed, StartTime: canAt.Add(time.Second), CloseTime: timePtr(canAt.Add(30 * time.Second))},
			{WorkflowID: wfID, RunID: "r3", Status: sources.WorkflowStatusCompleted, StartTime: canAt.Add(time.Minute), CloseTime: timePtr(canAt.Add(2 * time.Minute))},
		}
		got := selectResponsibleExecution(execs, usageAt)
		if got == nil || got.RunID != "r3" {
			t.Fatalf("expected retry r3, got %+v", got)
		}
	})
}

func TestTrackDelivery(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	win := core.Window{Start: now.Add(-15 * time.Minute), End: now}
	t10Ago := now.Add(-10 * time.Minute)
	t1Ago := now.Add(-1 * time.Minute)

	settings := belowSettings(true, "100", "", "")

	src := &fakeWalletAlertSources{
		alertLogs: []sources.AlertLogRecord{
			{ID: "al_no_se", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w1", CustomerID: "c1", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(90), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_ok_svix", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w2", CustomerID: "c2", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(95), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_ok_native", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w3", CustomerID: "c3", AlertType: alertTypeLowOngoingBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(95), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_late", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w4", CustomerID: "c4", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(95), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_failed", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w5", CustomerID: "c5", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(95), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_retry_grace", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w6", CustomerID: "c6", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(95), AlertSettings: settings, CreatedAt: t1Ago},
			{ID: "al_drift", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w7", CustomerID: "c7", AlertType: alertTypeLowOngoingBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(-100), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_jump", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w9", CustomerID: "c9", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(-100), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_drift_after_breach", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w10", CustomerID: "c10", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(-100), AlertSettings: settings, CreatedAt: t10Ago},
			{ID: "al_recovered", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w8", CustomerID: "c8", AlertType: alertTypeLowOngoingBalance, AlertStatus: "ok", ValueAtTime: decimal.NewFromInt(500), AlertSettings: settings, CreatedAt: t10Ago},
		},
		systemEvents: []sources.SystemEventRecord{
			{ID: "se_ok_svix", TenantID: "t1", EnvironmentID: "e1", EntityID: "w2", EventName: eventCreditBalanceDropped, WebhookMessageID: strPtr("svix_1"), CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(5 * time.Second))},
			{ID: "se_ok_native", TenantID: "t1", EnvironmentID: "e1", EntityID: "w3", EventName: eventOngoingBalanceDropped, WebhookMessageID: nil, CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(3 * time.Second))},
			{ID: "se_late", TenantID: "t1", EnvironmentID: "e1", EntityID: "w4", EventName: eventCreditBalanceDropped, WebhookMessageID: strPtr("svix_4"), CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(16 * time.Minute))},
			{ID: "se_failed", TenantID: "t1", EnvironmentID: "e1", EntityID: "w5", EventName: eventCreditBalanceDropped, CreatedAt: t10Ago.Add(time.Second), PublishedAt: nil, FailureCount: 5, FailureReason: strPtr("502 Bad Gateway")},
			{ID: "se_retry", TenantID: "t1", EnvironmentID: "e1", EntityID: "w6", EventName: eventCreditBalanceDropped, CreatedAt: t1Ago.Add(time.Second), PublishedAt: nil, FailureCount: 1},
			{ID: "se_drift", TenantID: "t1", EnvironmentID: "e1", EntityID: "w7", EventName: eventOngoingBalanceDropped, WebhookMessageID: strPtr("svix_7"), CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(4 * time.Second))},
			{ID: "se_jump", TenantID: "t1", EnvironmentID: "e1", EntityID: "w9", EventName: eventCreditBalanceDropped, WebhookMessageID: strPtr("svix_9"), CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(2 * time.Second))},
			{ID: "se_after_breach", TenantID: "t1", EnvironmentID: "e1", EntityID: "w10", EventName: eventCreditBalanceDropped, WebhookMessageID: strPtr("svix_10"), CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(2 * time.Second))},
			{ID: "se_rec", TenantID: "t1", EnvironmentID: "e1", EntityID: "w8", EventName: eventOngoingBalanceRecovered, WebhookMessageID: strPtr("svix_8"), CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(2 * time.Second))},
		},
		balancesBefore: map[string]decimal.Decimal{
			// One debit took 150 straight past 100.
			"al_jump": decimal.NewFromInt(150),
			// Already at threshold before last debit.
			"al_drift_after_breach": decimal.NewFromInt(100),
			// Ongoing balance ignores ledger history.
			"al_drift": decimal.NewFromInt(150),
		},
	}

	evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	byFP := map[string]core.Evaluation{}
	retryFP := deliveryFingerprint("t1", "e1", "al_retry_grace")
	for _, e := range evals {
		byFP[e.Fingerprint] = e
		if e.Fingerprint == retryFP {
			if e.RecordHistory {
				t.Errorf("pending Track C eval %s must set RecordHistory=false", e.Fingerprint)
			}
			continue
		}
		if !e.RecordHistory {
			t.Errorf("Track C eval %s must set RecordHistory=true", e.Fingerprint)
		}
	}

	checks := []struct {
		id      string
		verdict core.Verdict
		sev     core.Severity
		hop     string
	}{
		{"al_no_se", core.VerdictMissed, core.SeverityCritical, "event_persisted"},
		{"al_ok_svix", core.VerdictOK, core.SeverityInfo, ""},
		{"al_ok_native", core.VerdictOK, core.SeverityInfo, ""},
		{"al_late", core.VerdictLate, core.SeverityWarning, "webhook_delivered"},
		{"al_failed", core.VerdictMissed, core.SeverityCritical, "webhook_delivered"},
		{"al_retry_grace", core.VerdictOK, core.SeverityInfo, ""},
		{"al_drift", core.VerdictDrift, core.SeverityWarning, "alert_evaluated"},
		{"al_jump", core.VerdictOK, core.SeverityInfo, ""},
		{"al_drift_after_breach", core.VerdictDrift, core.SeverityWarning, "alert_evaluated"},
		{"al_recovered", core.VerdictOK, core.SeverityInfo, ""},
	}

	for _, c := range checks {
		fp := deliveryFingerprint("t1", "e1", c.id)
		got, ok := byFP[fp]
		if !ok {
			t.Fatalf("missing delivery eval for %s", c.id)
		}
		if got.Verdict != c.verdict || got.Severity != c.sev || got.FailedHop != c.hop {
			t.Errorf("%s: got (%s, %s, %q), want (%s, %s, %q)", c.id, got.Verdict, got.Severity, got.FailedHop, c.verdict, c.sev, c.hop)
		}
	}

	nativeEval := byFP[deliveryFingerprint("t1", "e1", "al_ok_native")]
	if len(nativeEval.Hops) < 3 || !strings.Contains(nativeEval.Hops[2].Detail, "native_or_unsubscribed") {
		t.Fatalf("expected native_or_unsubscribed detail on al_ok_native, got hops=%+v", nativeEval.Hops)
	}

	failedEval := byFP[deliveryFingerprint("t1", "e1", "al_failed")]
	if len(failedEval.Hops) < 3 || !strings.Contains(failedEval.Hops[2].Detail, "502 Bad Gateway") {
		t.Fatalf("expected failure_reason in al_failed hop detail, got hops=%+v", failedEval.Hops)
	}

	t.Run("one system event is not credited to two alert transitions", func(t *testing.T) {
		dupSrc := &fakeWalletAlertSources{
			alertLogs: []sources.AlertLogRecord{
				{ID: "al_warn", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w_dup", AlertType: alertTypeLowCreditBalance, AlertStatus: "warning", ValueAtTime: decimal.NewFromInt(20), CreatedAt: t10Ago},
				{ID: "al_crit", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w_dup", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(5), CreatedAt: t10Ago.Add(30 * time.Second)},
			},
			systemEvents: []sources.SystemEventRecord{
				{ID: "se_only_one", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_dup", EventName: eventCreditBalanceDropped, CreatedAt: t10Ago.Add(31 * time.Second), PublishedAt: timePtr(t10Ago.Add(32 * time.Second))},
			},
		}
		dupEvals, err := defaultTestCheck(now).Run(context.Background(), win, dupSrc)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		missed := 0
		for _, e := range dupEvals {
			if e.Verdict == core.VerdictMissed {
				missed++
			}
		}
		if missed != 1 {
			t.Fatalf("expected exactly 1 missed transition when only 1 event exists, got %d (%+v)", missed, dupEvals)
		}
	})

	t.Run("percentage alert skips currency overshoot limit", func(t *testing.T) {
		pctSettings := belowSettings(true, "90", "", "")
		pctSettings.AlertThresholdType = sources.AlertThresholdTypePercentage
		chk := defaultTestCheck(now)
		chk.cfg.SLA.MaxOvershootCurrency = 10
		chk.cfg.SLA.MaxOvershootPercent = 15
		pctSrc := &fakeWalletAlertSources{
			alertLogs: []sources.AlertLogRecord{
				// 90% -> 79% is 11pp overshoot (>10 currency limit, but ~12.2% < 15% relative limit).
				{ID: "al_pct", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w_pct", AlertType: alertTypeLowOngoingBalance, AlertStatus: "in_alarm", ValueAtTime: decimal.NewFromInt(79), AlertSettings: pctSettings, CreatedAt: t10Ago},
			},
			systemEvents: []sources.SystemEventRecord{
				{ID: "se_pct", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_pct", EventName: eventOngoingBalanceDropped, CreatedAt: t10Ago.Add(time.Second), PublishedAt: timePtr(t10Ago.Add(2 * time.Second))},
			},
		}
		pctEvals, err := chk.Run(context.Background(), win, pctSrc)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(pctEvals) != 1 || pctEvals[0].Verdict != core.VerdictOK {
			t.Fatalf("expected percentage alert within 15%% relative limit to be OK, got %+v", pctEvals)
		}
	})
}

func TestTrackDeliveryOpenEntityReverify(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	fp := deliveryFingerprint("t1", "e1", "al_old")
	wOpen := core.Window{
		Start: now.Add(-15 * time.Minute),
		End:   now,
		OpenEntities: []core.OpenEntityRef{
			{TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w1", Fingerprint: fp},
		},
	}
	oldAt := now.Add(-25 * time.Minute)
	src := &fakeWalletAlertSources{
		alertLogs: []sources.AlertLogRecord{
			{ID: "al_old", TenantID: "t1", EnvironmentID: "e1", EntityType: "wallet", EntityID: "w1", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", CreatedAt: oldAt},
		},
		systemEvents: []sources.SystemEventRecord{
			{ID: "se_old", TenantID: "t1", EnvironmentID: "e1", EntityID: "w1", EventName: eventCreditBalanceDropped, WebhookMessageID: strPtr("msg_old"), CreatedAt: oldAt.Add(time.Second), PublishedAt: timePtr(oldAt.Add(3 * time.Second))},
		},
	}

	evals, err := defaultTestCheck(now).Run(context.Background(), wOpen, src)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(src.seenExtraLogs) != 1 || src.seenExtraLogs[0] != "al_old" {
		t.Fatalf("expected al_old passed in extraAlertLogIDs, got %v", src.seenExtraLogs)
	}
	if len(evals) != 1 || evals[0].Verdict != core.VerdictOK || evals[0].Fingerprint != fp {
		t.Fatalf("expected open delivery finding to auto-resolve, got %+v", evals)
	}
}

func TestTrackWorkflowReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	win := core.Window{Start: now.Add(-15 * time.Minute), End: now}

	t.Run("excluded tenant open finding does not widen Temporal query", func(t *testing.T) {
		fpOther := usageWorkflowFingerprint("t_other", "e1", "c_other")
		wOpen := core.Window{
			Start: win.Start,
			End:   win.End,
			OpenEntities: []core.OpenEntityRef{{
				TenantID: "t_other", EnvironmentID: "e1", CustomerID: "c_other",
				EntityType: "customer", EntityID: "c_other", Fingerprint: fpOther,
				FirstSeenAt: now.Add(-24 * time.Hour),
			}},
		}
		src := &fakeWalletAlertSources{
			scope:         sources.Scope{TenantAllowlist: []string{"t1"}},
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs:    []sources.EnvAlertConfig{{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")}},
		}
		if _, err := defaultTestCheck(now).Run(context.Background(), wOpen, src); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if src.workflowQueryCalled {
			t.Fatalf("expected Temporal query to be skipped when only excluded tenant has open findings, got startAfter=%s", src.seenWorkflowStart)
		}
	})

	t.Run("late workflow finding requires strictly subsequent completion to clear", func(t *testing.T) {
		fp := usageWorkflowFingerprint("t1", "e1", "c_late")
		wfID := WorkflowID("t1", "e1", "c_late")
		usageAt := now.Add(-2 * time.Hour)
		lateClose := usageAt.Add(1 * time.Hour)
		wOpen := core.Window{
			Start: win.Start,
			End:   win.End,
			OpenEntities: []core.OpenEntityRef{{
				TenantID: "t1", EnvironmentID: "e1", CustomerID: "c_late",
				EntityType: "customer", EntityID: "c_late", Fingerprint: fp,
				Verdict: core.VerdictLate, FailedHop: "workflow_executed",
				FirstSeenAt: lateClose,
				Hops: []core.Hop{
					{Name: "usage_ingested", Metadata: map[string]any{"max_ingested_at": usageAt.UTC().Format(time.RFC3339Nano)}},
					{Name: "workflow_executed", Status: core.HopLate, RefID: "run_late", ObservedAt: &lateClose},
				},
			}},
		}
		src := &fakeWalletAlertSources{
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs:    []sources.EnvAlertConfig{{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")}},
			workflows: map[string][]sources.WorkflowExecution{
				wfID: {{WorkflowID: wfID, RunID: "run_late", Status: sources.WorkflowStatusCompleted, StartTime: usageAt.Add(10 * time.Minute), CloseTime: &lateClose}},
			},
		}
		evals, err := defaultTestCheck(now).Run(context.Background(), wOpen, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(evals) != 1 || evals[0].Verdict != core.VerdictLate {
			t.Fatalf("expected same late run to keep finding Late, got %+v", evals)
		}

		// Adding a strictly subsequent completed run clears it.
		laterClose := lateClose.Add(10 * time.Minute)
		src.workflows[wfID] = append(src.workflows[wfID], sources.WorkflowExecution{
			WorkflowID: wfID, RunID: "run_later", Status: sources.WorkflowStatusCompleted,
			StartTime: lateClose.Add(time.Minute), CloseTime: &laterClose,
		})
		evals, err = defaultTestCheck(now).Run(context.Background(), wOpen, src)
		if err != nil {
			t.Fatalf("Run with subsequent completion: %v", err)
		}
		if len(evals) != 1 || evals[0].Verdict != core.VerdictOK {
			t.Fatalf("expected subsequent completed run to clear Late finding, got %+v", evals)
		}
	})

	t.Run("pending new usage within grace does not resolve open missing workflow finding", func(t *testing.T) {
		fp := usageWorkflowFingerprint("t1", "e1", "c_pending")
		oldUsage := now.Add(-1 * time.Hour)
		newUsage := now.Add(-1 * time.Minute)
		wOpen := core.Window{
			Start: win.Start,
			End:   win.End,
			OpenEntities: []core.OpenEntityRef{{
				TenantID: "t1", EnvironmentID: "e1", CustomerID: "c_pending",
				EntityType: "customer", EntityID: "c_pending", Fingerprint: fp,
				Verdict: core.VerdictMissed, FailedHop: "workflow_executed",
				FirstSeenAt: oldUsage.Add(15 * time.Minute),
				Hops: []core.Hop{
					{Name: "usage_ingested", Metadata: map[string]any{"max_ingested_at": oldUsage.UTC().Format(time.RFC3339Nano)}},
				},
			}},
		}
		src := &fakeWalletAlertSources{
			hasClickHouse:   true,
			hasTemporal:     true,
			envConfigs:      []sources.EnvAlertConfig{{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")}},
			usageActivities: []sources.UsageActivity{{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_pending", MinIngestedAt: newUsage, MaxIngestedAt: newUsage, EventCount: 1}},
			customerMap:     map[string]string{sources.ExternalCustomerKey("t1", "e1", "ext_pending"): "c_pending"},
		}
		evals, err := defaultTestCheck(now).Run(context.Background(), wOpen, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		for _, e := range evals {
			if e.Fingerprint == fp && e.Verdict == core.VerdictOK {
				t.Fatalf("pending new usage must not resolve open missing finding: %+v", e)
			}
		}
	})

	t.Run("usage before the window is re-read until max_workflow_lag passes", func(t *testing.T) {
		stuckUsage := now.Add(-30 * time.Minute)
		doneUsage := now.Add(-25 * time.Minute)
		stuckWF := WorkflowID("t1", "e1", "c_stuck")
		doneWF := WorkflowID("t1", "e1", "c_done")
		src := &fakeWalletAlertSources{
			hasClickHouse: true,
			hasTemporal:   true,
			envConfigs:    []sources.EnvAlertConfig{{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "10", "", "")}},
			usageActivities: []sources.UsageActivity{
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_stuck", MinIngestedAt: stuckUsage, MaxIngestedAt: stuckUsage, EventCount: 1},
				{TenantID: "t1", EnvironmentID: "e1", ExternalCustomerID: "ext_done", MinIngestedAt: doneUsage, MaxIngestedAt: doneUsage, EventCount: 1},
			},
			customerMap: map[string]string{
				sources.ExternalCustomerKey("t1", "e1", "ext_stuck"): "c_stuck",
				sources.ExternalCustomerKey("t1", "e1", "ext_done"):  "c_done",
			},
			workflows: map[string][]sources.WorkflowExecution{
				stuckWF: {{WorkflowID: stuckWF, RunID: "r_stuck", Status: sources.WorkflowStatusRunning, StartTime: stuckUsage.Add(6 * time.Minute)}},
				doneWF:  {{WorkflowID: doneWF, RunID: "r_done", Status: sources.WorkflowStatusCompleted, StartTime: doneUsage.Add(6 * time.Minute), CloseTime: timePtr(doneUsage.Add(7 * time.Minute))}},
			},
		}
		evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		byCust := map[string]core.Evaluation{}
		for _, e := range evals {
			byCust[e.CustomerID] = e
		}
		if got, ok := byCust["c_stuck"]; !ok || got.Verdict != core.VerdictLate {
			t.Fatalf("expected on-time run still pending past max_workflow_lag to be Late, got %+v", byCust["c_stuck"])
		}
		if got, ok := byCust["c_done"]; ok {
			t.Fatalf("completion already judged by an earlier tick must not be re-recorded, got %+v", got)
		}
	})
}

func TestTrackCreditKeepsDeliveryRecheckPastCutoffForOpenFailure(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	win := core.Window{Start: now.Add(-15 * time.Minute), End: now}
	fp := creditBreachFingerprint("t1", "e1", "w_old_fail")
	win.OpenEntities = []core.OpenEntityRef{{
		TenantID: "t1", EnvironmentID: "e1", CustomerID: "c1",
		EntityType: "wallet", EntityID: "w_old_fail", Fingerprint: fp,
		Verdict: core.VerdictMissed, FailedHop: "webhook_delivered",
	}}
	oldAlertAt := now.Add(-48 * time.Hour)
	src := &fakeWalletAlertSources{
		envConfigs: []sources.EnvAlertConfig{{TenantID: "t1", EnvironmentID: "e1", WalletAlert: belowSettings(true, "100", "", "")}},
		debitedWallets: []sources.WalletRecord{{
			ID: "w_old_fail", TenantID: "t1", EnvironmentID: "e1", CustomerID: "c1",
			Currency: "USD", WalletType: "PRE_PAID", WalletStatus: "active",
			CreditBalance: decimal.NewFromInt(10), AlertState: "in_alarm", UpdatedAt: oldAlertAt,
		}},
		latestAlertLogs: map[string]sources.AlertLogRecord{
			"w_old_fail": {ID: "al_old", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_old_fail", AlertType: alertTypeLowCreditBalance, AlertStatus: "in_alarm", CreatedAt: oldAlertAt},
		},
		systemEvents: []sources.SystemEventRecord{
			{ID: "se_old", TenantID: "t1", EnvironmentID: "e1", EntityID: "w_old_fail", EventName: eventCreditBalanceDropped, CreatedAt: oldAlertAt.Add(time.Second), PublishedAt: nil, FailureCount: 5, FailureReason: strPtr("Post \"https://user:pass@hook.example.com/cb?token=secret123\": context deadline exceeded")},
		},
	}
	evals, err := defaultTestCheck(now).Run(context.Background(), win, src)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(evals) != 1 || evals[0].Verdict != core.VerdictMissed {
		t.Fatalf("expected open delivery failure past 24h cutoff to stay Missed, got %+v", evals)
	}
	lastDetail := evals[0].Hops[len(evals[0].Hops)-1].Detail
	if strings.Contains(lastDetail, "secret123") || strings.Contains(lastDetail, "hook.example.com") {
		t.Fatalf("expected endpoint URL redacted from failure_reason, got %q", lastDetail)
	}
	if !strings.Contains(lastDetail, "context deadline exceeded") {
		t.Fatalf("expected failure class preserved, got %q", lastDetail)
	}
}
