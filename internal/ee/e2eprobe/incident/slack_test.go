package incident

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
)

var testIdentity = Identity{Region: "staging-mumbai", Host: "api-dev.cloud.flexprice.io", TenantID: "tnt_1", EnvironmentID: "env_1"}

func lines(s string) []string { return strings.Split(s, "\n") }

func TestFormatOpened_FailureNamesSeverityPlaceAndIds(t *testing.T) {
	opened := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	mismatches := []string{"a: want 1, got 2", "b: want 1, got 2", "c: want 1, got 2", "d: want 1, got 2", "e: want 1, got 2", "f: want 1, got 2", "g: want 1, got 2"}
	st := BindingState{
		Key:          Key{Scenario: "usage", Persona: "taxed"},
		Consecutive:  4,
		FailingSince: opened,
		Last:         e2eprobe.Mismatch("assert_usage", mismatches, map[string]string{"tenant_id": "t1", "run_id": "r1", "external_customer_id": "e2eprobe-cust-persistent-0", "subscription_id": "sub_1"}),
	}
	inc := Incident{Key: st.Key, Kind: KindFailure, OpenedAt: opened.Add(25 * time.Minute), Summary: st.Last.Summary(), Runs: 4}
	out := FormatOpened(inc, st, testIdentity)
	got := lines(out)
	if got[0] != ":rotating_light: *FAILING* · *usage · taxed* · staging-mumbai" {
		t.Errorf("header = %q", got[0])
	}
	if got[len(got)-1] != "tenant tnt_1 · env env_1" {
		t.Errorf("last line = %q, want the tenant and environment", got[len(got)-1])
	}
	for _, want := range []string{"• a: want 1, got 2", "• e: want 1, got 2", "• +2 more", "failing for 25m (4 runs)", "step `assert_usage`", "external_customer_id=e2eprobe-cust-persistent-0", "subscription_id=sub_1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, hidden := range []string{"tenant_id=", "run_id", "• f:", "• g:"} {
		if strings.Contains(out, hidden) {
			t.Errorf("%q must be hidden in:\n%s", hidden, out)
		}
	}
}

func TestFormatOpened_EveryKindHasItsOwnSeverity(t *testing.T) {
	now := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	cov := FormatOpened(Incident{Key: Key{Scenario: "lifecycle", Persona: "baseline-a"}, Kind: KindCoverage, OpenedAt: now.Add(24 * time.Hour), Summary: "skip persona: not provisioned"},
		BindingState{SkippingSince: now, Last: e2eprobe.Skip("persona", "not provisioned")}, testIdentity)
	if l := lines(cov); l[0] != ":warning: *NO COVERAGE* · *lifecycle · baseline-a* · staging-mumbai" || !strings.Contains(cov, "skipping for 24h0m") || !strings.Contains(cov, "not provisioned") {
		t.Errorf("coverage text:\n%s", cov)
	}
	infra := FormatOpened(Incident{Key: Key{Scenario: "api"}, Kind: KindInfra, OpenedAt: now, Summary: "3 bindings saw infrastructure errors in the last 15m: a, b, c"}, BindingState{}, testIdentity)
	if l := lines(infra); l[0] != ":fire: *API ERRORS* · staging-mumbai" || !strings.Contains(infra, "• 3 bindings saw infrastructure errors") {
		t.Errorf("infra text:\n%s", infra)
	}
	need := "setting wallet_balance_alert_config.alert_enabled is false; enable it in the console"
	setup := FormatOpened(Incident{Key: Key{Scenario: "preflight"}, Kind: KindSetup, OpenedAt: now, Summary: "preflight: " + need, Runs: 1},
		BindingState{Last: e2eprobe.SetupNeeded("preflight", []string{need}, nil)}, testIdentity)
	if l := lines(setup); l[0] != ":wrench: *SETUP NEEDED* · *preflight* · staging-mumbai" || !strings.Contains(setup, "• "+need) || !strings.Contains(setup, "daily digest") {
		t.Errorf("setup text:\n%s", setup)
	}
}

func TestFormatOpened_FallsBackToHostWithoutRegion(t *testing.T) {
	out := FormatOpened(Incident{Key: Key{Scenario: "usage", Persona: "taxed"}, Kind: KindFailure}, BindingState{Last: e2eprobe.Mismatch("assert", []string{"x"}, nil)}, Identity{Host: "api-dev.cloud.flexprice.io"})
	got := lines(out)
	if !strings.HasSuffix(got[0], "· api-dev.cloud.flexprice.io") {
		t.Errorf("header must fall back to the API host: %q", got[0])
	}
	if strings.HasPrefix(got[len(got)-1], "tenant") {
		t.Errorf("unknown tenant and environment must not render an empty line: %q", got[len(got)-1])
	}
}

func TestFormatReminder_UsesNowAndListsEveryIncident(t *testing.T) {
	opened := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	r := Reminder{At: opened.Add(12 * time.Hour), Incidents: []Incident{
		{Key: Key{Scenario: "usage", Persona: "taxed"}, Kind: KindFailure, OpenedAt: opened, LastNotified: opened.Add(6 * time.Hour), Runs: 36, Summary: "assert_usage: sum: want 30, got 20"},
		{Key: Key{Scenario: "api"}, Kind: KindInfra, OpenedAt: opened.Add(11 * time.Hour), Runs: 3, Summary: "3 bindings saw infrastructure errors in the last 15m: a, b, c"},
	}}
	out := FormatReminder(r, testIdentity)
	got := lines(out)
	if got[0] != ":hourglass_flowing_sand: *STILL OPEN* · staging-mumbai · 2 incidents" {
		t.Errorf("header = %q", got[0])
	}
	for _, want := range []string{
		"• FAILING *usage · taxed* · open 12h0m (36 runs) · assert_usage: sum: want 30, got 20",
		"• API ERRORS · open 1h0m (3 runs) · 3 bindings saw infrastructure errors in the last 15m: a, b, c",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if got[len(got)-1] != "tenant tnt_1 · env env_1" {
		t.Errorf("last line = %q", got[len(got)-1])
	}
	one := FormatReminder(Reminder{At: r.At, Incidents: r.Incidents[:1]}, testIdentity)
	if !strings.Contains(lines(one)[0], "1 incident\n") && !strings.HasSuffix(lines(one)[0], "1 incident") {
		t.Errorf("a single incident reads as one: %q", lines(one)[0])
	}
}

func TestFormatResolved_NamesTheKind(t *testing.T) {
	opened := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	out := FormatResolved(Incident{Key: Key{Scenario: "usage", Persona: "taxed"}, Kind: KindFailure, OpenedAt: opened}, BindingState{}, opened.Add(95*time.Minute), testIdentity)
	got := lines(out)
	if got[0] != ":white_check_mark: *RECOVERED* · *usage · taxed* · staging-mumbai · after 1h35m" || got[len(got)-1] != "tenant tnt_1 · env env_1" {
		t.Errorf("resolved text:\n%s", out)
	}
	setup := FormatResolved(Incident{Key: Key{Scenario: "preflight"}, Kind: KindSetup, OpenedAt: opened}, BindingState{}, opened.Add(time.Hour), testIdentity)
	if !strings.HasPrefix(setup, ":white_check_mark: *SETUP COMPLETE* · *preflight*") {
		t.Errorf("setup resolved text:\n%s", setup)
	}
	cov := FormatResolved(Incident{Key: Key{Scenario: "lifecycle", Persona: "baseline-a"}, Kind: KindCoverage, OpenedAt: opened}, BindingState{}, opened.Add(time.Hour), testIdentity)
	if !strings.HasPrefix(cov, ":white_check_mark: *RUNNING AGAIN* · *lifecycle · baseline-a*") {
		t.Errorf("coverage resolved text:\n%s", cov)
	}
}

func TestSlackNotifier_PostsToWebhookWithIdentity(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		got = append(got, m)
		if r.Header.Get("Authorization") != "" {
			t.Error("webhook delivery must not carry a bearer token")
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	n := SlackNotifier(SlackOptions{WebhookURL: srv.URL, Channel: "#probes", Client: srv.Client(), Identity: func() Identity { return testIdentity }})
	inc := Incident{Key: Key{Scenario: "usage", Persona: "taxed"}, Kind: KindFailure, Summary: "assert: x"}
	if err := n.Opened(context.Background(), inc, BindingState{}); err != nil {
		t.Fatal(err)
	}
	if err := n.Reminded(context.Background(), Reminder{At: time.Now(), Incidents: []Incident{inc}}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["channel"] != "#probes" {
		t.Fatalf("posted = %v", got)
	}
	for i, want := range []string{"*FAILING* · *usage · taxed* · staging-mumbai", "*STILL OPEN* · staging-mumbai"} {
		text, _ := got[i]["text"].(string)
		if !strings.Contains(text, want) || !strings.Contains(text, "tenant tnt_1 · env env_1") {
			t.Errorf("message %d = %q, want %q with the identity line", i, text, want)
		}
	}
}

func TestSlackNotifier_UsesBotTokenAndChannel(t *testing.T) {
	var auth, channel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		channel, _ = body["channel"].(string)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	n := SlackNotifier(SlackOptions{WebhookURL: "https://hooks.example/ignored", BotToken: "xoxb-token", Channel: "C123", Client: srv.Client()}).(*slackNotifier)
	n.endpoint = srv.URL
	n.Resolved(context.Background(), Incident{Key: Key{Scenario: "usage"}, Kind: KindFailure}, BindingState{}, time.Now())
	if auth != "Bearer xoxb-token" || channel != "C123" {
		t.Errorf("auth = %q channel = %q", auth, channel)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSlackNotifier_TransportErrorHidesTheWebhookURL(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp: connection refused")
	})}
	n := SlackNotifier(SlackOptions{WebhookURL: "https://hooks.example/services/T000/B000/SECRETTOKEN", Client: client})
	err := n.Opened(context.Background(), Incident{Key: Key{Scenario: "usage"}, Kind: KindFailure}, BindingState{})
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("a transport failure must keep the cause and drop the webhook URL, got %v", err)
	}
}

func TestFormatOpened_RendersTheIncidentsVerdictNotTheLatestRun(t *testing.T) {
	opened := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	verdict := e2eprobe.Mismatch("assert_usage", []string{"sum: want 30, got 20"}, map[string]string{"subscription_id": "sub_A"})
	inc := Incident{Key: Key{Scenario: "usage", Persona: "taxed"}, Kind: KindFailure, OpenedAt: opened, Runs: 4, Verdict: verdict}
	st := BindingState{Key: inc.Key, FailingSince: opened, Last: e2eprobe.Fail("get", errors.New("503 down"), map[string]string{"subscription_id": "sub_B"})}
	out := FormatOpened(inc, st, testIdentity)
	for _, want := range []string{"• sum: want 30, got 20", "step `assert_usage`", "subscription_id=sub_A"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, stale := range []string{"503", "sub_B"} {
		if strings.Contains(out, stale) {
			t.Errorf("a retried open must describe the run that judged, not the error after it; found %q in:\n%s", stale, out)
		}
	}
}
