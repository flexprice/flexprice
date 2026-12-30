package incident

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	sdkerrors "github.com/flexprice/go-sdk/v2/models/errors"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// recorder keeps one line per notification so tests assert order and count;
// failNext rejects that many deliveries first, as a Slack outage would.
type recorder struct {
	events    []string
	opened    []Incident
	reminders []Reminder
	failNext  int
}

func (r *recorder) deliver(line string) error {
	if r.failNext > 0 {
		r.failNext--
		r.events = append(r.events, "rejected:"+line)
		return errors.New("slack: 429")
	}
	r.events = append(r.events, line)
	return nil
}

func (r *recorder) Opened(_ context.Context, inc Incident, _ BindingState) error {
	r.opened = append(r.opened, inc)
	return r.deliver(fmt.Sprintf("opened:%s:%s", inc.Key, inc.Kind))
}
func (r *recorder) Reminded(_ context.Context, rem Reminder) error {
	r.reminders = append(r.reminders, rem)
	keys := make([]string, 0, len(rem.Incidents))
	for _, inc := range rem.Incidents {
		keys = append(keys, inc.Key.String())
	}
	return r.deliver("reminded:" + strings.Join(keys, ","))
}
func (r *recorder) Resolved(_ context.Context, inc Incident, _ BindingState, _ time.Time) error {
	return r.deliver(fmt.Sprintf("resolved:%s:%s", inc.Key, inc.Kind))
}
func (r *recorder) Digest(_ context.Context, _ Digest) error { return r.deliver("digest") }

var testPolicy = Policy{AfterFailures: 3, AfterDuration: 20 * time.Minute, RenotifyEvery: 6 * time.Hour, SkipAfter: 24 * time.Hour}

func newTestTracker(t *testing.T, store Store) (*Tracker, *recorder, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)}
	rec := &recorder{}
	tr, err := NewTracker(func(Key) Policy { return testPolicy }, DefaultRollup(), rec, store, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	return tr, rec, clock
}

var usageTaxed = Key{Scenario: "usage", Persona: "taxed"}

func fail(step string) e2eprobe.Result {
	return e2eprobe.Mismatch(step, []string{"sum: want 30, got 20"}, map[string]string{"persona": "taxed"})
}

func TestKey_String(t *testing.T) {
	if got := usageTaxed.String(); got != "usage · taxed" {
		t.Errorf("got %q", got)
	}
	if got := (Key{Scenario: "preflight"}).String(); got != "preflight" {
		t.Errorf("got %q", got)
	}
}

func TestTracker_OpensAfterFailuresAndDuration(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	tr.Observe(ctx, usageTaxed, fail("assert"))
	tr.Observe(ctx, usageTaxed, fail("assert"))
	if len(rec.events) != 0 {
		t.Fatalf("two failures must not open: %v", rec.events)
	}
	clock.Advance(5 * time.Minute)
	tr.Observe(ctx, usageTaxed, fail("assert"))
	if len(rec.events) != 0 {
		t.Fatalf("three failures inside 5m must not open: %v", rec.events)
	}
	clock.Advance(15 * time.Minute)
	tr.Observe(ctx, usageTaxed, fail("assert"))
	if len(rec.events) != 1 || rec.events[0] != "opened:usage · taxed:failure" {
		t.Fatalf("expected one opened, got %v", rec.events)
	}
	open := tr.Open()
	if len(open) != 1 || open[0].Runs != 4 || open[0].Summary != "assert: sum: want 30, got 20" {
		t.Errorf("open incident = %+v", open)
	}
}

func TestTracker_NoSecondOpened(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 1 {
		t.Fatalf("expected exactly one opened, got %v", rec.events)
	}
	st := tr.Snapshot().Bindings[usageTaxed.String()]
	if st.Consecutive != 6 || st.Incident == nil || st.Incident.Runs != 6 {
		t.Errorf("state = %+v", st)
	}
}

func TestTracker_RemindsOnTick(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	tr.Tick(ctx)
	if len(rec.events) != 1 {
		t.Fatalf("no reminder before renotify_every: %v", rec.events)
	}
	clock.Advance(6 * time.Hour)
	tr.Tick(ctx)
	tr.Tick(ctx)
	if len(rec.events) != 2 || rec.events[1] != "reminded:usage · taxed" {
		t.Fatalf("expected one reminder after 6h, got %v", rec.events)
	}
	if len(rec.reminders) != 1 || !rec.reminders[0].At.Equal(clock.Now()) {
		t.Fatalf("a reminder carries the time it was sent, so durations read as of now: %+v", rec.reminders)
	}
}

func TestTracker_ReminderBundlesEveryOpenIncident(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	usageA := Key{Scenario: "usage", Persona: "a"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	clock.Advance(2 * time.Hour)
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageA, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	clock.Advance(4 * time.Hour)
	tr.Tick(ctx)
	if len(rec.events) != 3 || rec.events[2] != "reminded:usage · a,usage · taxed" {
		t.Fatalf("the first reminder due carries every open incident, got %v", rec.events)
	}
	clock.Advance(2*time.Hour + 30*time.Minute)
	tr.Tick(ctx)
	if len(rec.events) != 3 {
		t.Fatalf("an incident carried along is stamped too, so it does not remind alone later: %v", rec.events)
	}
	clock.Advance(3*time.Hour + 30*time.Minute)
	tr.Tick(ctx)
	if len(rec.events) != 4 || rec.events[3] != "reminded:usage · a,usage · taxed" {
		t.Fatalf("one bundled reminder per renotify window, got %v", rec.events)
	}
}

func TestTracker_SetupNeedsNeverPageTheDigestListsThem(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	preflight := Key{Scenario: "preflight"}
	need := "setting wallet_balance_alert_config.alert_enabled is false; enable it in the console"
	tr.Observe(ctx, preflight, e2eprobe.SetupNeeded("preflight", []string{need}, nil))
	if len(rec.events) != 0 {
		t.Fatalf("a setup need is an operator's job, not an alert; the startup report and the digest carry it: %v", rec.events)
	}
	if open := tr.Open(); len(open) != 1 || open[0].Kind != KindSetup || open[0].Summary != "preflight: "+need {
		t.Fatalf("open = %+v", open)
	}
	clock.Advance(48 * time.Hour)
	tr.Tick(ctx)
	tr.Tick(ctx)
	if len(rec.events) != 0 {
		t.Fatalf("no retry and no reminder for a setup need: %v", rec.events)
	}
	if d := tr.Digest(nil); len(d.Open) != 1 || d.Open[0].Kind != KindSetup {
		t.Fatalf("digest = %+v", d.Open)
	}
	tr.Observe(ctx, preflight, e2eprobe.Pass())
	if len(rec.events) != 0 || len(tr.Open()) != 0 {
		t.Fatalf("what was never announced closes without a message: %v %+v", rec.events, tr.Open())
	}
}

func TestTracker_ResolvesOnPass(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	tr.Observe(ctx, usageTaxed, e2eprobe.Pass())
	tr.Observe(ctx, usageTaxed, e2eprobe.Pass())
	if len(rec.events) != 2 || rec.events[1] != "resolved:usage · taxed:failure" {
		t.Fatalf("expected opened then one resolved, got %v", rec.events)
	}
	st := tr.Snapshot().Bindings[usageTaxed.String()]
	if st.Incident != nil || st.Consecutive != 0 || !st.FailingSince.IsZero() || st.Passes != 2 || st.Runs != 5 {
		t.Errorf("state after pass = %+v", st)
	}
	if len(tr.Open()) != 0 {
		t.Error("no incident should stay open")
	}
}

func TestTracker_InfraFailsPageAfterThresholds(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, infra)
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 0 {
		t.Fatalf("infra pages wait for the rollup evaluation on Tick, got %v", rec.events)
	}
	tr.Tick(ctx)
	if len(rec.events) != 1 || rec.events[0] != "opened:usage · taxed:failure" {
		t.Fatalf("a single endpoint failing for 20 minutes must page, got %v", rec.events)
	}
	if st := tr.Snapshot().Bindings[usageTaxed.String()]; st.Consecutive != 3 || st.Last.Infra != true {
		t.Errorf("infra runs must count: %+v", st)
	}
}

func TestTracker_InfraFailsDoNotOpenWhileRollupOpen(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	keys := []Key{{Scenario: "usage", Persona: "a"}, {Scenario: "usage", Persona: "b"}, {Scenario: "wallet-debit", Persona: "wallet-a"}}
	for i := 0; i < 3; i++ {
		for _, k := range keys {
			tr.Observe(ctx, k, infra)
		}
		tr.Tick(ctx)
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 1 || rec.events[0] != "opened:api:infra" {
		t.Fatalf("a region-wide outage pages once, as the rollup: %v", rec.events)
	}
}

func TestTracker_InfraRollupOpensAtThreeBindings(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	tr.Observe(ctx, Key{Scenario: "usage", Persona: "a"}, infra)
	tr.Observe(ctx, Key{Scenario: "usage", Persona: "b"}, infra)
	tr.Tick(ctx)
	if len(rec.events) != 0 {
		t.Fatalf("two bindings are below the rollup threshold: %v", rec.events)
	}
	tr.Observe(ctx, Key{Scenario: "wallet-debit", Persona: "wallet-a"}, infra)
	tr.Tick(ctx)
	if len(rec.events) != 1 || rec.events[0] != "opened:api:infra" {
		t.Fatalf("expected the infra rollup to open, got %v", rec.events)
	}
	tr.Tick(ctx)
	if len(rec.events) != 1 {
		t.Fatalf("rollup must open once: %v", rec.events)
	}
	clock.Advance(20 * time.Minute)
	tr.Tick(ctx)
	if len(rec.events) != 2 || rec.events[1] != "resolved:api:infra" {
		t.Fatalf("rollup must resolve once the window is quiet, got %v", rec.events)
	}
}

func TestTracker_InfraRollupSaysWhatEachBindingHit(t *testing.T) {
	tr, rec, _ := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	down := e2eprobe.Fail("wallet_balance", sdkerrors.NewAPIError("down", 503, "balance served from cache", nil), nil)
	page := e2eprobe.Fail("ingest", sdkerrors.NewAPIError("down", 502, "bad gateway "+strings.Repeat("界", 1700), nil), nil)
	slow := e2eprobe.Mismatch("slow_call", []string{"POST /v1/customers took 21.4s (limit 5s)"}, nil)
	slow.Infra = true
	tr.Observe(ctx, Key{Scenario: "pulse", Persona: "pulse"}, slow)
	tr.Observe(ctx, Key{Scenario: "pulse", Persona: "pulse"}, down)
	tr.Observe(ctx, Key{Scenario: "lifecycle", Persona: "baseline-a"}, slow)
	tr.Observe(ctx, Key{Scenario: "low-balance-alert", Persona: "alert-canary"}, page)
	tr.Observe(ctx, Key{Scenario: "low-balance-alert", Persona: "alert-canary"}, e2eprobe.Skip("ledger", "partial window"))
	tr.Tick(ctx)
	if len(rec.opened) != 1 || rec.opened[0].Kind != KindInfra {
		t.Fatalf("opened = %+v", rec.opened)
	}
	message := FormatOpened(rec.opened[0], BindingState{}, testIdentity)
	for _, want := range []string{
		"• 3 bindings hit API errors, timeouts or slow calls in the last 15m: ",
		"\n• lifecycle · baseline-a: slow_call: POST /v1/customers took 21.4s (limit 5s)",
		"\n• pulse · pulse: wallet_balance: 503 balance served from cache",
		"\n• low-balance-alert · alert-canary: ingest: 502 bad gateway",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("the page lacks %q:\n%s", want, message)
		}
	}
	if len(message) > 1500 {
		t.Errorf("an API's error page must not bury the rest of the message: %d bytes", len(message))
	}
	if !utf8.ValidString(message) {
		t.Errorf("a clipped error must not end inside a character:\n%q", message)
	}
}

func TestTracker_ConfirmIn(t *testing.T) {
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	setup := e2eprobe.SetupNeeded("wiring", []string{"no webhook route"}, nil)
	cases := []struct {
		name  string
		runs  []e2eprobe.Result
		wider bool // three other bindings fail on infrastructure, so the rollup opens
		want  time.Duration
	}{
		{"nothing observed", nil, false, 0},
		{"passing", []e2eprobe.Result{e2eprobe.Pass()}, false, 0},
		{"first failure re-runs in half the 20m gate", []e2eprobe.Result{fail("assert")}, false, 10 * time.Minute},
		{"an infrastructure failure is confirmed too", []e2eprobe.Result{infra}, false, 10 * time.Minute},
		{"second failure needs one more", []e2eprobe.Result{fail("assert"), fail("assert")}, false, 10 * time.Minute},
		{"enough failures too soon wait out the rest of the gate", []e2eprobe.Result{fail("assert"), fail("assert"), fail("assert")}, false, 6 * time.Minute},
		{"a pass ends the confirmation", []e2eprobe.Result{fail("assert"), e2eprobe.Pass()}, false, 0},
		{"an open incident needs no confirming", []e2eprobe.Result{setup}, false, 0},
		{"the rollup already covers it", []e2eprobe.Result{infra}, true, 0},
		{"the rollup does not cover a wrong answer", []e2eprobe.Result{fail("assert")}, true, 10 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr, _, clock := newTestTracker(t, FileStore(""))
			ctx := context.Background()
			for i, r := range tc.runs {
				if i > 0 {
					clock.Advance(7 * time.Minute)
				}
				tr.Observe(ctx, usageTaxed, r)
			}
			if tc.wider {
				for _, scenario := range []string{"lifecycle", "cancel", "tax-preview"} {
					tr.Observe(ctx, Key{Scenario: scenario}, infra)
				}
				tr.Tick(ctx)
			}
			if got := tr.ConfirmIn(usageTaxed); got != tc.want {
				t.Errorf("ConfirmIn = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestTracker_CoverageIncidentAfterSkipAfter(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	skip := e2eprobe.Skip("window", "partial hour")
	tr.Observe(ctx, usageTaxed, skip)
	clock.Advance(23 * time.Hour)
	tr.Observe(ctx, usageTaxed, skip)
	tr.Tick(ctx)
	if len(rec.events) != 0 {
		t.Fatalf("skipping under skip_after must stay quiet: %v", rec.events)
	}
	clock.Advance(2 * time.Hour)
	tr.Tick(ctx)
	if open := tr.Open(); len(open) != 1 || open[0].Kind != KindCoverage || len(rec.events) != 0 {
		t.Fatalf("missing coverage is informational: a quiet incident the digest lists, got %+v %v", open, rec.events)
	}
	clock.Advance(7 * time.Hour)
	tr.Tick(ctx)
	tr.Observe(ctx, usageTaxed, fail("assert"))
	if len(tr.Open()) != 0 || len(rec.events) != 0 {
		t.Fatalf("no reminder, and a run that evaluates closes it quietly, got %+v %v", tr.Open(), rec.events)
	}
}

func TestTracker_SkipDoesNotResolveFailureIncident(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	tr.Observe(ctx, usageTaxed, e2eprobe.Skip("persona", "not provisioned"))
	if len(rec.events) != 1 || len(tr.Open()) != 1 {
		t.Fatalf("a skip must leave the failure incident open: %v", rec.events)
	}
}

func TestTracker_RestoresOpenIncidentWithoutRenotify(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tr, rec, clock := newTestTracker(t, FileStore(path))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 1 {
		t.Fatalf("setup: %v", rec.events)
	}

	rec2 := &recorder{}
	restarted, err := NewTracker(func(Key) Policy { return testPolicy }, DefaultRollup(), rec2, FileStore(path), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec2.events) != 0 {
		t.Fatalf("loading state must not notify: %v", rec2.events)
	}
	if open := restarted.Open(); len(open) != 1 || !open[0].OpenedAt.Equal(tr.Open()[0].OpenedAt) {
		t.Fatalf("open incident not restored: %+v", open)
	}
	restarted.Observe(ctx, usageTaxed, e2eprobe.Pass())
	if len(rec2.events) != 1 || rec2.events[0] != "resolved:usage · taxed:failure" {
		t.Fatalf("expected one resolved after restart, got %v", rec2.events)
	}
}

func TestTracker_DigestCarriesOpenSkippingAndExtra(t *testing.T) {
	tr, _, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	tr.Observe(ctx, Key{Scenario: "lifecycle", Persona: "baseline-a"}, e2eprobe.Skip("persona", "not provisioned"))
	d := tr.Digest(map[string]string{"inbox.total": "12"})
	if len(d.Open) != 1 || len(d.Bindings) != 2 || d.Extra["inbox.total"] != "12" || !d.GeneratedAt.Equal(clock.Now()) {
		t.Errorf("digest = %+v", d)
	}
	if d.Bindings[0].Key.Scenario != "lifecycle" {
		t.Errorf("bindings must be sorted by key, got %v", d.Bindings[0].Key)
	}
}

func TestTracker_PolicyPerKey(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)}
	rec := &recorder{}
	tr, err := NewTracker(func(k Key) Policy {
		if k.Scenario == "preflight" {
			return Policy{AfterFailures: 1, AfterDuration: 0, RenotifyEvery: 0, SkipAfter: time.Hour}
		}
		return testPolicy
	}, DefaultRollup(), rec, FileStore(""), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(context.Background(), Key{Scenario: "preflight"}, e2eprobe.Fail("connections", errors.New("stripe missing"), nil))
	if len(rec.events) != 1 || rec.events[0] != "opened:preflight:failure" {
		t.Fatalf("after_failures 1 with no duration must open immediately: %v", rec.events)
	}
	clock.Advance(48 * time.Hour)
	tr.Tick(context.Background())
	if len(rec.events) != 1 {
		t.Fatalf("renotify_every 0 must never remind: %v", rec.events)
	}
}

func TestTracker_InfraRollupSuppressesBindingPages(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)}
	rec := &recorder{}
	eager := Policy{AfterFailures: 1, RenotifyEvery: 6 * time.Hour, SkipAfter: 24 * time.Hour}
	tr, err := NewTracker(func(Key) Policy { return eager }, DefaultRollup(), rec, FileStore(""), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	for _, k := range []Key{{Scenario: "usage", Persona: "a"}, {Scenario: "usage", Persona: "b"}, {Scenario: "wallet-debit", Persona: "wallet-a"}} {
		tr.Observe(ctx, k, infra)
	}
	tr.Tick(ctx)
	if len(rec.events) != 1 || rec.events[0] != "opened:api:infra" {
		t.Fatalf("three infra failures page once, as the rollup, got %v", rec.events)
	}
	if s := rec.opened[0].Summary; !strings.Contains(s, "usage · a") || !strings.Contains(s, "wallet-debit · wallet-a") {
		t.Errorf("the rollup must name the bindings it covers: %q", s)
	}
	// Six hours of an ongoing outage: the rollup reminds once and no binding pages on its own.
	for elapsed := time.Duration(0); elapsed < 6*time.Hour; elapsed += 10 * time.Minute {
		clock.Advance(10 * time.Minute)
		for _, k := range []Key{{Scenario: "usage", Persona: "a"}, {Scenario: "usage", Persona: "b"}, {Scenario: "wallet-debit", Persona: "wallet-a"}} {
			tr.Observe(ctx, k, infra)
		}
		tr.Tick(ctx)
	}
	if len(rec.events) != 2 || rec.events[1] != "reminded:api" {
		t.Errorf("only the rollup reminds while it is open, got %v", rec.events)
	}
}

func TestTracker_RestoredInfraRollupDoesNotRecoverOnRestart(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tr, rec, clock := newTestTracker(t, FileStore(path))
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	for _, k := range []Key{{Scenario: "usage", Persona: "a"}, {Scenario: "usage", Persona: "b"}, {Scenario: "wallet-debit", Persona: "wallet-a"}} {
		tr.Observe(ctx, k, infra)
	}
	tr.Tick(ctx)
	if len(rec.events) != 1 {
		t.Fatalf("setup: %v", rec.events)
	}
	rec2 := &recorder{}
	restarted, err := NewTracker(func(Key) Policy { return testPolicy }, DefaultRollup(), rec2, FileStore(path), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	restarted.Tick(ctx)
	if len(rec2.events) != 0 {
		t.Fatalf("a restart inside the window must not resolve the outage: %v", rec2.events)
	}
	clock.Advance(20 * time.Minute)
	restarted.Tick(ctx)
	if len(rec2.events) != 1 || rec2.events[0] != "resolved:api:infra" {
		t.Fatalf("a quiet window resolves the restored rollup, got %v", rec2.events)
	}
}

func TestTracker_RestoredAnnouncedIncidentStillRecovers(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tr, rec, clock := newTestTracker(t, FileStore(path))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 1 {
		t.Fatalf("setup: %v", rec.events)
	}
	// A snapshot written before incidents recorded their announcement.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	announced := regexp.MustCompile(`,\s*"announced": true`)
	if !announced.Match(raw) {
		t.Fatalf("setup: the delivered open must be recorded in the snapshot: %s", raw)
	}
	if err := os.WriteFile(path, announced.ReplaceAll(raw, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	rec2 := &recorder{}
	restarted, err := NewTracker(func(Key) Policy { return testPolicy }, DefaultRollup(), rec2, FileStore(path), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	restarted.Observe(ctx, usageTaxed, e2eprobe.Pass())
	if len(rec2.events) != 1 || rec2.events[0] != "resolved:usage · taxed:failure" {
		t.Fatalf("an incident the previous version delivered (last_notified set) still gets its recovery: %v", rec2.events)
	}
}

func TestTracker_RetriesOpenedUntilDelivered(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	rec.failNext = 1
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 1 || rec.events[0] != "rejected:opened:usage · taxed:failure" {
		t.Fatalf("setup: %v", rec.events)
	}
	if open := tr.Open(); len(open) != 1 || !open[0].LastNotified.IsZero() {
		t.Fatalf("a rejected delivery leaves the incident undelivered: %+v", open)
	}
	tr.Tick(ctx)
	tr.Tick(ctx)
	if len(rec.events) != 2 || rec.events[1] != "opened:usage · taxed:failure" {
		t.Fatalf("the next tick retries the delivery once, got %v", rec.events)
	}
	if open := tr.Open(); open[0].LastNotified.IsZero() {
		t.Error("a delivered open must stamp last_notified")
	}
}

func TestTracker_RetriesResolvedUntilDelivered(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, usageTaxed, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	rec.failNext = 1
	tr.Observe(ctx, usageTaxed, e2eprobe.Pass())
	if len(rec.events) != 2 || rec.events[1] != "rejected:resolved:usage · taxed:failure" {
		t.Fatalf("setup: %v", rec.events)
	}
	tr.Tick(ctx)
	if len(rec.events) != 3 || rec.events[2] != "resolved:usage · taxed:failure" {
		t.Fatalf("the next tick retries the recovery message, got %v", rec.events)
	}
	tr.Tick(ctx)
	if len(rec.events) != 3 {
		t.Fatalf("a delivered recovery is not repeated: %v", rec.events)
	}
}

func TestTracker_PruneDropsBindingsNoLongerScheduled(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(t.TempDir()+"/state.json"))
	ctx := context.Background()
	stale := Key{Scenario: "usage", Persona: "gone"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, stale, fail("assert"))
		clock.Advance(10 * time.Minute)
	}
	tr.Observe(ctx, usageTaxed, e2eprobe.Skip("window", "partial"))
	if len(rec.events) != 1 {
		t.Fatalf("setup: %v", rec.events)
	}
	if dropped := tr.Prune(ctx, []Key{usageTaxed}); !reflect.DeepEqual(dropped, []string{stale.String()}) {
		t.Fatalf("dropped = %v, want the retired binding", dropped)
	}
	if len(rec.events) != 2 || rec.events[1] != "resolved:usage · gone:failure" {
		t.Fatalf("an open incident on a retired binding is closed, got %v", rec.events)
	}
	clock.Advance(25 * time.Hour)
	tr.Tick(ctx)
	if open := tr.Open(); len(open) != 1 || open[0].Key != usageTaxed || open[0].Kind != KindCoverage {
		t.Fatalf("only live bindings keep producing incidents, got %+v", open)
	}
	if _, still := tr.Snapshot().Bindings[stale.String()]; still {
		t.Error("pruned state must not come back")
	}
}

func TestTracker_RollupResolvesWhenOutageNarrows(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	keys := []Key{{Scenario: "usage", Persona: "a"}, {Scenario: "usage", Persona: "b"}, {Scenario: "low-balance-alert", Persona: "alert-canary"}}
	for i := 0; i < 3; i++ {
		for _, k := range keys {
			tr.Observe(ctx, k, infra)
		}
		tr.Tick(ctx)
		clock.Advance(10 * time.Minute)
	}
	if len(rec.events) != 1 || rec.events[0] != "opened:api:infra" {
		t.Fatalf("setup: %v", rec.events)
	}
	tr.Observe(ctx, keys[0], e2eprobe.Pass())
	tr.Observe(ctx, keys[1], e2eprobe.Pass())
	tr.Observe(ctx, keys[2], infra)
	tr.Tick(ctx)
	want := []string{"opened:api:infra", "resolved:api:infra", "opened:low-balance-alert · alert-canary:failure"}
	if !reflect.DeepEqual(rec.events, want) {
		t.Fatalf("one endpoint left failing becomes its own incident, got %v", rec.events)
	}
}

func TestTracker_KeepsRecentRunsBounded(t *testing.T) {
	tr, _, clock := newTestTracker(t, FileStore(t.TempDir()+"/state.json"))
	ctx := context.Background()
	for i := 0; i < recentRuns+12; i++ {
		clock.Advance(10 * time.Minute)
		res := e2eprobe.Pass()
		res.Duration = time.Duration(i) * time.Millisecond
		tr.Observe(ctx, usageTaxed, res)
	}
	st := tr.Snapshot().Bindings[usageTaxed.String()]
	if len(st.Recent) != recentRuns {
		t.Fatalf("recent runs = %d, want the bound %d", len(st.Recent), recentRuns)
	}
	newest := st.Recent[len(st.Recent)-1]
	if !newest.At.Equal(clock.Now()) || newest.Status != e2eprobe.StatusPass || newest.Duration != time.Duration(recentRuns+11)*time.Millisecond {
		t.Fatalf("newest run = %+v", newest)
	}
	if st.Recent[0].Duration != 12*time.Millisecond {
		t.Fatalf("the oldest surviving run must be the 13th observed, got %+v", st.Recent[0])
	}
	tr.Observe(ctx, usageTaxed, e2eprobe.Mismatch("assert", []string{"a", "b"}, map[string]string{"invoice_id": "inv_1", "request_id": "req-1", "error_body": strings.Repeat("y", 2000)}))
	last := tr.Snapshot().Bindings[usageTaxed.String()].Recent
	if got := last[len(last)-1]; got.Status != e2eprobe.StatusFail || got.Step != "assert" || got.Mismatches != 2 || got.Attrs["invoice_id"] != "inv_1" || got.Attrs["request_id"] != "req-1" {
		t.Fatalf("a failure is recorded with its step, mismatch count and the ids it touched: %+v", got)
	}
	if got := last[len(last)-1].Attrs["error_body"]; len(got) > maxAttrLen+8 {
		t.Fatalf("a kept attribute is clipped to %d bytes so the state file stays small, got %d", maxAttrLen, len(got))
	}
	if last[0].Attrs != nil {
		t.Fatalf("a passing run keeps no attributes, got %+v", last[0].Attrs)
	}
}

func TestTracker_KeepsAWholeDayOfAOneMinuteBinding(t *testing.T) {
	tr, _, clock := newTestTracker(t, FileStore(""))
	for range 30 * 60 {
		clock.Advance(time.Minute)
		tr.Observe(context.Background(), usageTaxed, e2eprobe.Pass())
	}
	recent := tr.Snapshot().Bindings[usageTaxed.String()].Recent
	if span := clock.Now().Sub(recent[0].At); span != recentFor {
		t.Fatalf("the dashboard's 24h pass rate needs a day of runs, got %s in %d runs", span, len(recent))
	}
}

func TestTracker_ReclassifiesInPlaceInsteadOfRecovering(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	preflight := Key{Scenario: "preflight"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, preflight, e2eprobe.Mismatch("preflight", []string{"fixtures provisioned"}, nil))
		clock.Advance(10 * time.Minute)
	}
	id := tr.Open()[0].ID
	need := "setting wallet_balance_alert_config.alert_enabled is false; enable it"
	tr.Observe(ctx, preflight, e2eprobe.SetupNeeded("preflight", []string{need}, nil))
	want := []string{"opened:preflight:failure"}
	if !reflect.DeepEqual(rec.events, want) {
		t.Fatalf("a failure that turns out to be setup goes quiet: no recovery and no setup page: %v", rec.events)
	}
	if open := tr.Open(); len(open) != 1 || open[0].ID != id || open[0].Kind != KindSetup || open[0].Summary != "preflight: "+need {
		t.Fatalf("the incident must keep its identity and change kind: %+v", open)
	}
	tr.Observe(ctx, preflight, e2eprobe.Mismatch("preflight", []string{"fixtures provisioned"}, nil))
	want = append(want, "opened:preflight:failure")
	if !reflect.DeepEqual(rec.events, want) {
		t.Fatalf("setup done but the product failing is announced as failing again, never as setup complete: %v", rec.events)
	}
	if open := tr.Open(); open[0].ID != id || open[0].Kind != KindFailure {
		t.Fatalf("open = %+v", open)
	}
}

func TestTracker_AFailureReclassifiedAsSetupStillRecovers(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	preflight := Key{Scenario: "preflight"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, preflight, e2eprobe.Mismatch("preflight", []string{"fixtures provisioned"}, nil))
		clock.Advance(10 * time.Minute)
	}
	tr.Observe(ctx, preflight, e2eprobe.SetupNeeded("preflight", []string{"setting x is false; enable it"}, nil))
	tr.Observe(ctx, preflight, e2eprobe.Pass())
	want := []string{"opened:preflight:failure", "resolved:preflight:setup"}
	if !reflect.DeepEqual(rec.events, want) {
		t.Fatalf("a page always gets its closure, whatever the incident was reclassified to in between: %v", rec.events)
	}
}

func TestTracker_SetupIncidentSurvivesInconclusiveRuns(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	preflight := Key{Scenario: "preflight"}
	need := "setting wallet_balance_alert_config.alert_enabled is false; enable it"
	tr.Observe(ctx, preflight, e2eprobe.SetupNeeded("preflight", []string{need}, nil))
	clock.Advance(6 * time.Hour)
	tr.Observe(ctx, preflight, e2eprobe.Fail("connections", sdkerrors.NewAPIError("down", 503, "", nil), nil))
	clock.Advance(6 * time.Hour)
	tr.Observe(ctx, preflight, e2eprobe.Fail("settings", sdkerrors.NewAPIError("forbidden", 403, "", nil), nil))
	if len(rec.events) != 0 {
		t.Fatalf("a setup need never pages and an API error verifies nothing: %v", rec.events)
	}
	if open := tr.Open(); len(open) != 1 || open[0].Kind != KindSetup || open[0].Summary != "preflight: "+need || open[0].Runs != 3 {
		t.Fatalf("open = %+v", open)
	}
}

func TestTracker_SetupSkipKeepsAFailureOpenQuietly(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	canary := Key{Scenario: "low-balance-alert", Persona: "alert-canary"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, canary, e2eprobe.Fail("webhook_not_delivered", errors.New("alert raised but no webhook reached the probe"), nil))
		clock.Advance(10 * time.Minute)
	}
	waiting := e2eprobe.Skip("webhook", "alert raised; delivery cannot be judged until a webhook reaches this probe (see webhook-wiring)")
	waiting.Setup = true
	tr.Observe(ctx, canary, waiting)
	if len(rec.events) != 1 {
		t.Fatalf("a run that could not judge delivery is no recovery: %v", rec.events)
	}
	if open := tr.Open(); len(open) != 1 || open[0].Kind != KindFailure || open[0].Summary != "webhook_not_delivered: alert raised but no webhook reached the probe" || open[0].WaitingOn != waiting.Reason {
		t.Fatalf("the incident keeps its verdict and records what the binding waits on: %+v", open)
	}
	for i := 0; i < 30; i++ {
		clock.Advance(time.Hour)
		tr.Observe(ctx, canary, waiting)
		tr.Tick(ctx)
	}
	if len(rec.events) != 1 {
		t.Fatalf("no reminder and no coverage incident while the binding waits on setup: %v", rec.events)
	}
	if st := tr.Snapshot().Bindings[canary.String()]; st.SkippingSince.IsZero() || st.Last.Reason == "" {
		t.Fatalf("the digest still lists it as skipping with its reason: %+v", st)
	}
	tr.Observe(ctx, canary, e2eprobe.Fail("balance", sdkerrors.NewAPIError("down", 503, "", nil), nil))
	clock.Advance(7 * time.Hour)
	tr.Tick(ctx)
	if len(rec.events) != 1 || tr.Open()[0].WaitingOn != waiting.Reason {
		t.Fatalf("an API error in between does not end the wait: %v %+v", rec.events, tr.Open()[0])
	}
	tr.Observe(ctx, canary, e2eprobe.Pass())
	if len(rec.events) != 2 || rec.events[1] != "resolved:low-balance-alert · alert-canary:failure" {
		t.Fatalf("only a pass resolves it: %v", rec.events)
	}
}

func TestTracker_SetupIncidentReclassifiesOnAJudgedFailure(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	canary := Key{Scenario: "low-balance-alert", Persona: "alert-canary"}
	tr.Observe(ctx, canary, e2eprobe.SetupNeeded("webhook_not_delivered", []string{"no webhook of any kind has reached this probe; route the tenant's webhooks"}, nil))
	clock.Advance(30 * time.Minute)
	judged := e2eprobe.Fail("webhook_not_delivered", errors.New("alert raised but no wallet.ongoing_balance.dropped webhook reached the probe"), nil)
	tr.Observe(ctx, canary, judged)
	want := []string{"opened:low-balance-alert · alert-canary:failure"}
	if !reflect.DeepEqual(rec.events, want) {
		t.Fatalf("a failure the scenario judged (no API status behind it) reclassifies the quiet setup incident and pages: %v", rec.events)
	}
	if open := tr.Open(); open[0].Kind != KindFailure || open[0].Summary != judged.Summary() {
		t.Fatalf("open = %+v", open)
	}
}

func TestTracker_IncidentKeepsItsVerdictThroughAPIErrors(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	rec.failNext = 1
	ctx := context.Background()
	preflight := Key{Scenario: "preflight"}
	lines := []string{"connection stripe is not configured; connect it", "fixtures provisioned"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, preflight, e2eprobe.Mismatch("preflight", lines, nil))
		clock.Advance(10 * time.Minute)
	}
	clock.Advance(6 * time.Hour)
	tr.Observe(ctx, preflight, e2eprobe.Fail("connections", sdkerrors.NewAPIError("down", 503, "", nil), nil))
	open := tr.Open()[0]
	if !reflect.DeepEqual(open.Verdict.Mismatches, lines) || open.Verdict.Step != "preflight" {
		t.Fatalf("the incident carries the lines it was judged on, not the latest error: %+v", open)
	}
	tr.Tick(ctx)
	if len(rec.events) != 2 || rec.events[1] != "opened:preflight:failure" {
		t.Fatalf("the undelivered open is retried: %v", rec.events)
	}

	change := Key{Scenario: "line-item-change", Persona: "baseline-a"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, change, e2eprobe.Mismatch("assert_line_items", []string{"line items: want 3, got 2"}, map[string]string{"ephemeral_customer_id": "cust_A"}))
		clock.Advance(10 * time.Minute)
	}
	tr.Observe(ctx, change, e2eprobe.Fail("get_subscription", sdkerrors.NewAPIError("forbidden", 403, "", nil), map[string]string{"ephemeral_customer_id": "cust_B"}))
	open = tr.Snapshot().Bindings[change.String()].Incident.clone()
	if open.Verdict.Step != "assert_line_items" || open.Verdict.Attrs["ephemeral_customer_id"] != "cust_A" || open.Summary != "assert_line_items: line items: want 3, got 2" {
		t.Fatalf("a failure incident keeps the run that judged it, ids included, through an API error: %+v", open)
	}
}

func TestTracker_StampIgnoresAStaleRevision(t *testing.T) {
	tr, rec, clock := newTestTracker(t, FileStore(""))
	ctx := context.Background()
	preflight := Key{Scenario: "preflight"}
	for i := 0; i < 3; i++ {
		tr.Observe(ctx, preflight, e2eprobe.Mismatch("preflight", []string{"fixtures provisioned"}, nil))
		clock.Advance(10 * time.Minute)
	}
	stale := tr.Open()[0]
	tr.Observe(ctx, preflight, e2eprobe.SetupNeeded("preflight", []string{"setting x is false; enable it"}, nil))
	if open := tr.Open()[0]; !open.LastNotified.IsZero() || open.Revision == stale.Revision {
		t.Fatalf("a reclassified incident is a new revision: %+v", open)
	}
	// A reminder for the failure that was in flight during the reclassification lands now.
	tr.mu.Lock()
	tr.stamp(stale, clock.Now())
	tr.mu.Unlock()
	if !tr.Open()[0].LastNotified.IsZero() {
		t.Fatal("a delivery of the previous revision must not mark the new one as notified")
	}
	tr.Observe(ctx, preflight, e2eprobe.Mismatch("preflight", []string{"fixtures provisioned"}, nil))
	if len(rec.events) != 2 || rec.events[1] != "opened:preflight:failure" || tr.Open()[0].LastNotified.IsZero() {
		t.Fatalf("judged failing again, the incident is announced anew and that delivery is stamped: %v %+v", rec.events, tr.Open()[0])
	}
}

func TestTracker_RollupCoversAnUndeliveredBindingPage(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)}
	rec := &recorder{}
	eager := Policy{AfterFailures: 1, RenotifyEvery: 6 * time.Hour, SkipAfter: 24 * time.Hour}
	tr, err := NewTracker(func(Key) Policy { return eager }, DefaultRollup(), rec, FileStore(""), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	infra := e2eprobe.Fail("get", sdkerrors.NewAPIError("down", 503, "", nil), nil)
	rec.failNext = 1
	tr.Observe(ctx, Key{Scenario: "usage", Persona: "a"}, infra)
	tr.Tick(ctx)
	if len(rec.events) != 1 || rec.events[0] != "rejected:opened:usage · a:failure" {
		t.Fatalf("setup: %v", rec.events)
	}
	tr.Observe(ctx, Key{Scenario: "usage", Persona: "b"}, infra)
	tr.Observe(ctx, Key{Scenario: "wallet-debit", Persona: "wallet-a"}, infra)
	tr.Tick(ctx)
	if len(rec.events) != 2 || rec.events[1] != "opened:api:infra" {
		t.Fatalf("once the rollup covers the binding its own page is not retried: %v", rec.events)
	}
}
