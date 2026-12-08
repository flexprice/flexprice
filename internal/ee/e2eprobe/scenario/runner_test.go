package scenario

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/incident"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
)

type recordingNotifier struct {
	opened, resolved int32
	mu               sync.Mutex
	openedCtxErr     []error // ctx.Err() seen by each Opened
	digests          []incident.Digest
}

func (r *recordingNotifier) Opened(ctx context.Context, _ incident.Incident, _ incident.BindingState) error {
	atomic.AddInt32(&r.opened, 1)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.openedCtxErr = append(r.openedCtxErr, ctx.Err())
	return nil
}
func (r *recordingNotifier) Reminded(context.Context, incident.Reminder) error { return nil }
func (r *recordingNotifier) Resolved(context.Context, incident.Incident, incident.BindingState, time.Time) error {
	atomic.AddInt32(&r.resolved, 1)
	return nil
}
func (r *recordingNotifier) Digest(_ context.Context, d incident.Digest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.digests = append(r.digests, d)
	return nil
}

func (r *recordingNotifier) digestsSeen() []incident.Digest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]incident.Digest(nil), r.digests...)
}

func newTracker(t *testing.T, deps Deps) (*incident.Tracker, *recordingNotifier) {
	t.Helper()
	n := &recordingNotifier{}
	tr, err := incident.NewTracker(func(incident.Key) incident.Policy {
		return incident.Policy{AfterFailures: 1, AfterDuration: 0, SkipAfter: time.Hour}
	}, incident.DefaultRollup(), n, incident.FileStore(""), deps.Now)
	if err != nil {
		t.Fatal(err)
	}
	return tr, n
}

func TestRunOnce_SkipsUnprovisionedPersona(t *testing.T) {
	deps, _ := newDeps(t, false)
	cat := NewCatalog()
	called := false
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(context.Context, *Context) e2eprobe.Result {
		called = true
		return e2eprobe.Pass()
	})
	tracker, _ := newTracker(t, deps)
	b := suite.Binding{Scenario: "usage", Persona: "taxed", Every: time.Hour, Kind: e2eprobe.KindProbe}
	r, err := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	res := r.RunOnce(context.Background(), b)
	if res.Status != e2eprobe.StatusSkip || res.Step != "persona" || called {
		t.Fatalf("result = %+v called=%v", res, called)
	}
	ghost := suite.Binding{Scenario: "usage", Persona: "ghost"}
	if res := r.RunOnce(context.Background(), ghost); res.Status != e2eprobe.StatusSkip {
		t.Errorf("unknown binding must skip, got %+v", res)
	}
}

func TestRunOnce_RecoversPanic(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(context.Context, *Context) e2eprobe.Result {
		panic("nil deref")
	})
	tracker, _ := newTracker(t, deps)
	b := suite.Binding{Scenario: "usage", Persona: "taxed", Every: time.Hour}
	r, _ := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{})
	res := r.RunOnce(context.Background(), b)
	if res.Status != e2eprobe.StatusFail || res.Step != "panic" || res.Attrs["persona"] != "taxed" {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunOnce_ObservesIntoTrackerAndStatus(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(_ context.Context, sc *Context) e2eprobe.Result {
		return sc.Fail("get", errors.New("boom"))
	})
	tracker, n := newTracker(t, deps)
	b := suite.Binding{Scenario: "usage", Persona: "taxed", Every: time.Hour}
	r, _ := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{})
	r.RunOnce(context.Background(), b)
	st := tracker.Snapshot().Bindings["usage · taxed"]
	if st == nil || st.Runs != 1 || st.Consecutive != 1 || atomic.LoadInt32(&n.opened) != 1 {
		t.Fatalf("tracker state = %+v opened=%d", st, n.opened)
	}
	status := r.Status()
	if len(status.Bindings) != 1 || status.Bindings[0].Runs != 1 || status.Bindings[0].Last.Status != e2eprobe.StatusFail || len(status.Open) != 1 {
		t.Errorf("status = %+v", status)
	}
}

func TestStart_RespectsConcurrency(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	var running, maxSeen int32
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(context.Context, *Context) e2eprobe.Result {
		cur := atomic.AddInt32(&running, 1)
		for {
			prev := atomic.LoadInt32(&maxSeen)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxSeen, prev, cur) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		atomic.AddInt32(&running, -1)
		return e2eprobe.Pass()
	})
	var bindings []suite.Binding
	for _, p := range deps.Suite.Personas {
		if p.HasTrait(e2eprobe.TraitEvents) {
			bindings = append(bindings, suite.Binding{Scenario: "usage", Persona: p.Name, Every: time.Hour})
		}
	}
	tracker, _ := newTracker(t, deps)
	r, err := NewRunner(cat, deps, bindings, tracker, nil, Options{Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	r.Start(ctx)
	if got := atomic.LoadInt32(&maxSeen); got == 0 || got > 2 {
		t.Errorf("max concurrent runs = %d, want 1..2", got)
	}
	st := r.Status()
	if len(st.Bindings) != 8 {
		t.Fatalf("bindings = %d", len(st.Bindings))
	}
	for _, b := range st.Bindings {
		if b.Runs != 1 {
			t.Errorf("%s ran %d times, want 1", b.Persona, b.Runs)
		}
	}
}

func TestStart_UsesTickWhenEveryZero(t *testing.T) {
	deps, _ := newDeps(t, true)
	deps.Tick = 40 * time.Millisecond
	cat := NewCatalog()
	var runs int32
	registerStub(cat, "ingest", []e2eprobe.Trait{e2eprobe.TraitEvents}, 0, func(context.Context, *Context) e2eprobe.Result {
		atomic.AddInt32(&runs, 1)
		return e2eprobe.Pass()
	})
	tracker, _ := newTracker(t, deps)
	b := suite.Binding{Scenario: "ingest", Persona: "taxed", Every: 0}
	r, _ := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{Concurrency: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	r.Start(ctx)
	if got := atomic.LoadInt32(&runs); got < 3 {
		t.Errorf("a zero interval must fall back to the tick; got %d runs", got)
	}
}

func TestStart_SendsOneStartupReportOnceEveryBindingRan(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	registerStub(cat, "quick", nil, time.Hour, func(context.Context, *Context) e2eprobe.Result { return e2eprobe.Pass() })
	registerStub(cat, "slow", nil, time.Hour, func(ctx context.Context, _ *Context) e2eprobe.Result {
		select {
		case <-time.After(60 * time.Millisecond):
		case <-ctx.Done():
		}
		return e2eprobe.SetupNeeded("wiring", []string{"webhooks are not routed to this probe"}, nil)
	})
	tracker, n := newTracker(t, deps)
	bindings := []suite.Binding{{Scenario: "quick", Persona: "taxed", Every: time.Hour}, {Scenario: "slow", Persona: "taxed", Every: time.Hour}}
	facts := func() map[string]string { return map[string]string{"reads retried after a write": "2"} }
	r, err := NewRunner(cat, deps, bindings, tracker, n, Options{Concurrency: 2, TrackerTick: 10 * time.Millisecond, DigestEvery: time.Hour, Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r.Start(ctx)
	digests := n.digestsSeen()
	if len(digests) != 1 || !digests[0].Startup {
		t.Fatalf("one startup report once the first cycle is complete, got %d", len(digests))
	}
	d := digests[0]
	if len(d.Bindings) != 2 {
		t.Fatalf("the report waits for every binding's first run: %d bindings", len(d.Bindings))
	}
	if len(d.Open) != 1 || d.Open[0].Kind != incident.KindSetup {
		t.Fatalf("it names the setup needs the first cycle found: %+v", d.Open)
	}
	if d.Extra["reads retried after a write"] != "2" || d.Extra["webhooks received"] != "0" {
		t.Fatalf("the report carries the runner's facts and the client's: %v", d.Extra)
	}
}

func TestStart_DailyDigestCountsFromTheStartupReport(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	registerStub(cat, "quick", nil, time.Hour, func(context.Context, *Context) e2eprobe.Result { return e2eprobe.Pass() })
	tracker, n := newTracker(t, deps)
	b := suite.Binding{Scenario: "quick", Persona: "taxed", Every: time.Hour}
	r, err := NewRunner(cat, deps, []suite.Binding{b}, tracker, n, Options{Concurrency: 1, TrackerTick: 10 * time.Millisecond, DigestEvery: 80 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	r.Start(ctx)
	digests := n.digestsSeen()
	if len(digests) < 3 || !digests[0].Startup || digests[1].Startup || digests[2].Startup {
		t.Fatalf("the startup report comes first and the periodic digest follows from it: %d digests, startup flags %v", len(digests), startupFlags(digests))
	}
}

func startupFlags(ds []incident.Digest) []bool {
	out := make([]bool, len(ds))
	for i, d := range ds {
		out[i] = d.Startup
	}
	return out
}

func TestStart_StartupReportDoesNotWaitForeverOnAHungFirstRun(t *testing.T) {
	deps, _ := newDeps(t, true)
	deps.Now = time.Now
	cat := NewCatalog()
	registerStub(cat, "quick", nil, time.Hour, func(context.Context, *Context) e2eprobe.Result { return e2eprobe.Pass() })
	registerStub(cat, "hung", nil, time.Hour, func(ctx context.Context, _ *Context) e2eprobe.Result {
		<-ctx.Done()
		return e2eprobe.Skip("shutdown", "stopped")
	})
	tracker, n := newTracker(t, deps)
	bindings := []suite.Binding{{Scenario: "quick", Persona: "taxed", Every: time.Hour}, {Scenario: "hung", Persona: "taxed", Every: time.Hour}}
	r, err := NewRunner(cat, deps, bindings, tracker, n, Options{Concurrency: 2, TrackerTick: 10 * time.Millisecond, DigestEvery: time.Hour, StartupReportAfter: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r.Start(ctx)
	digests := n.digestsSeen()
	if len(digests) != 1 || !digests[0].Startup || len(digests[0].Bindings) != 1 {
		t.Fatalf("after the startup window the report goes out with what ran: %d digests", len(digests))
	}
}

func TestRunOnce_RunTimeoutBoundsAScenario(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(ctx context.Context, sc *Context) e2eprobe.Result {
		<-ctx.Done()
		return sc.Fail("hang", ctx.Err())
	})
	tracker, _ := newTracker(t, deps)
	b := suite.Binding{Scenario: "usage", Persona: "taxed", Every: time.Hour}
	r, _ := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{RunTimeout: 50 * time.Millisecond})
	done := make(chan e2eprobe.Result, 1)
	go func() { done <- r.RunOnce(context.Background(), b) }()
	select {
	case res := <-done:
		if res.Status != e2eprobe.StatusFail || !res.Infra {
			t.Fatalf("a timed-out run is an infrastructure failure, got %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run was not bounded by RunTimeout")
	}
	if st := tracker.Snapshot().Bindings["usage · taxed"]; st == nil || st.Runs != 1 {
		t.Error("a timed-out run must still be recorded")
	}
}

func TestStartDelay_IsDeterministicAndBounded(t *testing.T) {
	a, b := startDelay("usage · taxed", time.Minute), startDelay("usage · taxed", time.Minute)
	if a != b || a < 0 || a >= time.Minute {
		t.Fatalf("delays = %s, %s; want equal and inside the jitter", a, b)
	}
	if startDelay("usage · taxed", 0) != 0 {
		t.Error("no jitter means no delay")
	}
}

func TestRunOnce_SkipsWhileBindingInFlight(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	started, release := make(chan struct{}), make(chan struct{})
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(context.Context, *Context) e2eprobe.Result {
		close(started)
		<-release
		return e2eprobe.Pass()
	})
	tracker, _ := newTracker(t, deps)
	b := suite.Binding{Scenario: "usage", Persona: "taxed", Every: time.Hour}
	r, _ := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{Concurrency: 2})
	first := make(chan e2eprobe.Result, 1)
	go func() { first <- r.RunOnce(context.Background(), b) }()
	<-started
	if res := r.RunOnce(context.Background(), b); res.Status != e2eprobe.StatusSkip || res.Step != "in_flight" {
		t.Fatalf("an overlapping run of one binding must skip, got %+v", res)
	}
	close(release)
	if res := <-first; res.Status != e2eprobe.StatusPass {
		t.Fatalf("first run = %+v", res)
	}
	if st := tracker.Snapshot().Bindings["usage · taxed"]; st == nil || st.Runs != 1 {
		t.Errorf("the overlap must not count as a run: %+v", st)
	}
}

func TestRunOnce_TimedOutRunNotifiesWithLiveContext(t *testing.T) {
	deps, _ := newDeps(t, true)
	cat := NewCatalog()
	registerStub(cat, "usage", []e2eprobe.Trait{e2eprobe.TraitEvents}, time.Hour, func(ctx context.Context, sc *Context) e2eprobe.Result {
		<-ctx.Done()
		return sc.Fail("assert", errors.New("wrong answer, late"))
	})
	tracker, n := newTracker(t, deps)
	b := suite.Binding{Scenario: "usage", Persona: "taxed", Every: time.Hour}
	r, _ := NewRunner(cat, deps, []suite.Binding{b}, tracker, nil, Options{RunTimeout: 50 * time.Millisecond})
	if res := r.RunOnce(context.Background(), b); res.Status != e2eprobe.StatusFail {
		t.Fatalf("result = %+v", res)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.openedCtxErr) != 1 || n.openedCtxErr[0] != nil {
		t.Fatalf("the page for a timed-out run must go out on a live context, got %v", n.openedCtxErr)
	}
}
