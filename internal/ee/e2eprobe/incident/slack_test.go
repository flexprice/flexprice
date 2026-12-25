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
		if !strings.Contains(text, want) || !strings.Contains(text, "tenant `tnt_1` · env `env_1`") {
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
