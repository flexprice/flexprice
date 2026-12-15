package incident

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
)

func TestFormatDigest_StartupReportIsTheFirstDigest(t *testing.T) {
	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	d := Digest{
		GeneratedAt: now,
		Startup:     true,
		Open:        []Incident{{Key: Key{Scenario: "preflight"}, Kind: KindSetup, OpenedAt: now.Add(-time.Minute), Summary: "preflight: connection stripe is not configured", Runs: 1, Verdict: e2eprobe.SetupNeeded("preflight", []string{"connection stripe is not configured; connect it in the console"}, nil)}},
		Bindings:    []BindingState{{Key: Key{Scenario: "preflight"}, Runs: 1}, {Key: Key{Scenario: "usage", Persona: "taxed"}, Runs: 1, Passes: 1}},
	}
	out := FormatDigest(d, testIdentity)
	got := strings.Split(out, "\n")
	if got[0] != ":clipboard: *STARTED* · staging-mumbai · 2026-11-19 10:00 UTC" || got[1] != "2 bindings · 2 runs · 1 passed" {
		t.Errorf("startup report:\n%s", out)
	}
	if !strings.Contains(out, ":wrench: *Setup needed (1)*") || !strings.Contains(out, "  - connection stripe is not configured; connect it in the console") {
		t.Errorf("the first cycle's setup needs are listed with their fix:\n%s", out)
	}
}

func TestFormatDigest_GroupsOpenIncidentsBySeverity(t *testing.T) {
	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	d := Digest{
		GeneratedAt: now,
		Open: []Incident{
			{Key: Key{Scenario: "preflight"}, Kind: KindSetup, OpenedAt: now.Add(-30 * time.Hour), Summary: "preflight: setting wallet_balance_alert_config.alert_enabled is false; enable it in the console", Runs: 5},
			{Key: Key{Scenario: "usage", Persona: "taxed"}, Kind: KindFailure, OpenedAt: now.Add(-3 * time.Hour), Summary: "assert: sum: want 30, got 20", Runs: 12, Verdict: e2eprobe.Result{Status: e2eprobe.StatusFail, Step: "assert"}},
			{Key: Key{Scenario: "api"}, Kind: KindInfra, OpenedAt: now.Add(-10 * time.Minute), Summary: "3 bindings saw infrastructure errors in the last 15m: a, b, c", Runs: 3},
		},
		Bindings: []BindingState{
			{Key: Key{Scenario: "lifecycle", Persona: "baseline-a"}, Runs: 10, Passes: 0, SkippingSince: now.Add(-2 * time.Hour), Last: e2eprobe.Skip("persona", "not provisioned")},
			{Key: Key{Scenario: "invoice-freshness", Persona: "taxed"}, SkippingSince: now.Add(-2 * time.Hour), Last: e2eprobe.Skip("invoice", "first invoice not due")},
			{Key: Key{Scenario: "invoice-freshness", Persona: "wallet-a"}, SkippingSince: now.Add(-2 * time.Hour), Last: e2eprobe.Skip("invoice", "first invoice not due")},
			{Key: Key{Scenario: "usage", Persona: "taxed"}, Runs: 20, Passes: 8},
			{Key: Key{Scenario: "wallet-debit", Persona: "wallet-a"}, Runs: 5, Passes: 5},
		},
		Extra: map[string]string{"webhooks received": "42", "events/day": "28080"},
	}
	out := FormatDigest(d, testIdentity)
	got := strings.Split(out, "\n")
	if got[0] != ":clipboard: *DIGEST* · staging-mumbai · 2026-11-19 10:00 UTC" {
		t.Errorf("header = %q", got[0])
	}
	if got[1] != "5 bindings · 35 runs · 13 passed · events/day: 28080 · webhooks received: 42" {
		t.Errorf("totals = %q", got[1])
	}
	if got[len(got)-1] != "tenant `tnt_1` · env `env_1`" {
		t.Errorf("last line = %q", got[len(got)-1])
	}
	order := []string{":rotating_light: *Failing (1)*", ":fire: *API errors (1)*", ":wrench: *Setup needed (1)*", ":fast_forward: *Skipping (3)*"}
	last := -1
	for _, heading := range order {
		at := strings.Index(out, heading)
		if at < 0 || at < last {
			t.Errorf("sections must appear in order %v, got:\n%s", order, out)
		}
		last = at
	}
	for _, want := range []string{
		"• *usage · taxed* · open 3h0m · 12 runs · `assert` sum: want 30, got 20",
		"• *preflight* · open 30h0m · 5 runs · preflight: setting wallet_balance_alert_config.alert_enabled is false; enable it in the console",
		"• *api* · open 10m · 3 runs · 3 bindings saw infrastructure errors",
		":fast_forward: *Skipping (3)* · lifecycle · invoice-freshness ×2\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "No coverage") || strings.Contains(out, "Open incidents") {
		t.Errorf("empty sections are left out:\n%s", out)
	}
	if strings.Contains(out, "not provisioned") || strings.Contains(out, "first invoice not due") {
		t.Errorf("skip reasons stay on the dashboard, the report only counts them:\n%s", out)
	}
}

func TestFormatDigest_ListsEveryNeedOfASetupIncident(t *testing.T) {
	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	needs := []string{"connection stripe is not configured; connect stripe in the console", "setting wallet_balance_alert_config.alert_enabled is false, the suite expects true; change it in the console"}
	d := Digest{
		GeneratedAt: now,
		Open:        []Incident{{Key: Key{Scenario: "preflight"}, Kind: KindSetup, OpenedAt: now.Add(-30 * time.Hour), Summary: "preflight: " + needs[0] + " (+1 more)", Runs: 5, Verdict: e2eprobe.SetupNeeded("preflight", needs, nil)}},
		// The binding's latest run is an API error: the digest still names every need.
		Bindings: []BindingState{{Key: Key{Scenario: "preflight"}, Runs: 6, Last: e2eprobe.Fail("connections", errors.New("503"), nil)}},
	}
	out := FormatDigest(d, testIdentity)
	for _, want := range []string{"Setup needed (1)", "• *preflight* · open 30h0m · 5 runs", "  - " + needs[0], "  - " + needs[1]} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "+1 more") {
		t.Errorf("the digest is the only repeat of a setup need, so it names every one:\n%s", out)
	}
}

func TestFormatDigest_ShowsWhatAFailureWaitsOn(t *testing.T) {
	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	d := Digest{
		GeneratedAt: now,
		Open: []Incident{{Key: Key{Scenario: "low-balance-alert", Persona: "alert-canary"}, Kind: KindFailure, OpenedAt: now.Add(-3 * time.Hour), Runs: 6,
			Summary: "webhook_not_delivered: alert raised but no webhook reached the probe", WaitingOn: "alert raised; delivery cannot be judged until a webhook reaches this probe (see webhook-wiring)"}},
	}
	out := FormatDigest(d, testIdentity)
	want := "• *low-balance-alert · alert-canary* · open 3h0m · 6 runs · webhook_not_delivered: alert raised but no webhook reached the probe · waiting on: alert raised; delivery cannot be judged until a webhook reaches this probe (see webhook-wiring)"
	if !strings.Contains(out, want) {
		t.Errorf("the verdict stays and the wait is reported beside it:\n%s", out)
	}
}
