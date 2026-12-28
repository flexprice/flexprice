package scenario

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/incident"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/world"
)

// Options tune the runner; zero values take the defaults below.
type Options struct {
	Concurrency int
	// Jitter spreads the first runs after boot.
	Jitter      time.Duration
	Heartbeat   time.Duration
	DigestEvery time.Duration
	TrackerTick time.Duration
	// RunTimeout bounds one run so a hung call cannot pin a slot and silence a binding.
	RunTimeout time.Duration
	// StartupReportAfter sends the startup report even if some binding has not
	// finished its first run by then.
	StartupReportAfter time.Duration
	// Identity names the probe in /status; nil leaves it blank.
	Identity func() incident.Identity
	// Facts adds the client's counters to the reports; nil adds none.
	Facts func() map[string]string
}

func (o Options) withDefaults() Options {
	if o.Concurrency <= 0 {
		o.Concurrency = 4
	}
	if o.TrackerTick <= 0 {
		o.TrackerTick = time.Minute
	}
	if o.RunTimeout <= 0 {
		o.RunTimeout = 30 * time.Minute
	}
	if o.StartupReportAfter <= 0 {
		o.StartupReportAfter = 15 * time.Minute
	}
	return o
}

type item struct {
	binding  suite.Binding
	scenario Scenario
	running  atomic.Bool
}

// Runner schedules every binding and records what each run reported.
type Runner struct {
	cat      *Catalog
	deps     Deps
	tracker  *incident.Tracker
	notifier incident.Notifier
	opts     Options
	items    map[string]*item
	order    []string
	sem      chan struct{}

	mu      sync.Mutex
	status  map[string]*BindingStatus
	started time.Time
}

func bindingKey(b suite.Binding) incident.Key {
	return incident.Key{Scenario: b.Scenario, Persona: b.Persona}
}

// NewRunner builds one scenario instance per binding so per-binding state
// (cursors, legs) never leaks across personas.
func NewRunner(cat *Catalog, d Deps, bindings []suite.Binding, tracker *incident.Tracker, notifier incident.Notifier, opts Options) (*Runner, error) {
	opts = opts.withDefaults()
	r := &Runner{cat: cat, deps: d, tracker: tracker, notifier: notifier, opts: opts, items: map[string]*item{}, sem: make(chan struct{}, opts.Concurrency), status: map[string]*BindingStatus{}}
	for _, b := range bindings {
		s, err := cat.Build(b.Scenario, d)
		if err != nil {
			return nil, err
		}
		key := bindingKey(b).String()
		r.items[key] = &item{binding: b, scenario: s}
		r.order = append(r.order, key)
		r.status[key] = &BindingStatus{Scenario: b.Scenario, Persona: b.Persona, Every: r.every(b)}
	}
	return r, nil
}

func (r *Runner) every(b suite.Binding) time.Duration {
	if b.Every > 0 {
		return b.Every
	}
	return r.deps.Tick
}

// Start runs every binding on its interval until ctx ends. Tracker state for
// bindings the suite no longer schedules is dropped first, closing their incidents.
func (r *Runner) Start(ctx context.Context) {
	r.mu.Lock()
	r.started = r.deps.now()
	r.mu.Unlock()
	keys := make([]incident.Key, 0, len(r.items))
	for _, key := range r.order {
		keys = append(keys, bindingKey(r.items[key].binding))
	}
	if dropped := r.tracker.Prune(ctx, keys); len(dropped) > 0 && r.deps.Logger != nil {
		r.deps.Logger.Info(ctx, "e2eprobe forgot bindings the suite no longer schedules", "bindings", strings.Join(dropped, ","))
	}
	var wg sync.WaitGroup
	for _, key := range r.order {
		it := r.items[key]
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.loop(ctx, it)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.housekeeping(ctx)
	}()
	wg.Wait()
}

// startDelay spreads first runs across the jitter window deterministically,
// so a binding starts at the same offset on every boot.
func startDelay(key string, jitter time.Duration) time.Duration {
	if jitter <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return time.Duration(h.Sum64() % uint64(jitter))
}

// secondRunIn is the gap between a binding's first and second run. Every first
// run lands within the boot jitter, so without a phase of its own each hourly
// binding would run in the same minute and leave the rest of the hour unwatched.
// A binding on the tick keeps the tick.
func (r *Runner) secondRunIn(b suite.Binding, every time.Duration) time.Duration {
	if b.Every <= 0 {
		return every
	}
	return every/2 + startDelay(bindingKey(b).String(), every)
}

func (r *Runner) loop(ctx context.Context, it *item) {
	if !waitFor(ctx, startDelay(bindingKey(it.binding).String(), r.opts.Jitter)) {
		return
	}
	every := r.every(it.binding)
	if every <= 0 {
		every = time.Minute
	}
	due := time.Now().Add(r.secondRunIn(it.binding, every))
	r.scheduleNext(it, time.Until(due))
	r.execute(ctx, it)
	for {
		wait := time.Until(due)
		confirm := r.confirmIn(it.binding)
		confirming := confirm > 0 && confirm < wait
		if confirming {
			wait = confirm
			r.scheduleNext(it, wait)
		}
		if !waitFor(ctx, wait) {
			return
		}
		if !confirming {
			due = nextDue(due, every, time.Now())
		}
		r.scheduleNext(it, time.Until(due))
		r.execute(ctx, it)
	}
}

// confirmIn is how soon to re-run a failing binding. One on the tick sends that
// tick's batch once; running it again would skip and read as no longer failing.
func (r *Runner) confirmIn(b suite.Binding) time.Duration {
	if b.Every <= 0 {
		return 0
	}
	return r.tracker.ConfirmIn(bindingKey(b))
}

// nextDue is the first slot after now. The run about to start stands for every
// slot a long run overlapped, and the binding keeps its phase.
func nextDue(due time.Time, every time.Duration, now time.Time) time.Time {
	due = due.Add(every)
	if late := now.Sub(due); late >= 0 {
		due = due.Add(late.Truncate(every) + every)
	}
	return due
}

// waitFor sleeps for d and reports whether ctx is still live.
func waitFor(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// scheduleNext records when the binding runs next.
func (r *Runner) scheduleNext(it *item, in time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status[bindingKey(it.binding).String()].NextRun = r.deps.now().Add(in)
}

// housekeeping drives the tracker clock, the heartbeat log, the startup
// report once the first cycle is complete and the digest from then on.
func (r *Runner) housekeeping(ctx context.Context) {
	tick := time.NewTicker(r.opts.TrackerTick)
	defer tick.Stop()
	var heartbeat, digest <-chan time.Time
	if r.opts.Heartbeat > 0 {
		h := time.NewTicker(r.opts.Heartbeat)
		defer h.Stop()
		heartbeat = h.C
	}
	var daily *time.Ticker
	defer func() {
		if daily != nil {
			daily.Stop()
		}
	}()
	reportDue := r.notifier != nil
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r.tracker.Tick(ctx)
			if reportDue && r.firstCycleDone() {
				reportDue = false
				r.sendDigest(ctx, true)
				if r.opts.DigestEvery > 0 {
					daily = time.NewTicker(r.opts.DigestEvery)
					digest = daily.C
				}
			}
		case <-heartbeat:
			r.logHeartbeat(ctx)
		case <-digest:
			r.sendDigest(ctx, false)
		}
	}
}

// firstCycleDone reports every binding having run once, or the startup window
// having passed with some still running, so a hung first run cannot silence
// the report.
func (r *Runner) firstCycleDone() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deps.now().Sub(r.started) >= r.opts.StartupReportAfter {
		return true
	}
	for _, st := range r.status {
		if st.Runs == 0 {
			return false
		}
	}
	return true
}

func (r *Runner) sendDigest(ctx context.Context, startup bool) {
	d := r.tracker.Digest(r.digestExtra())
	d.Startup = startup
	if err := r.notifier.Digest(ctx, d); err != nil && r.deps.Logger != nil {
		r.deps.Logger.Error(ctx, "e2eprobe digest delivery failed", "error", err, "startup", startup)
	}
}

// RunOnce executes a binding immediately; unknown bindings skip.
func (r *Runner) RunOnce(ctx context.Context, b suite.Binding) e2eprobe.Result {
	it, ok := r.items[bindingKey(b).String()]
	if !ok {
		return e2eprobe.Skip("binding", "unknown binding")
	}
	return r.execute(ctx, it)
}

func (r *Runner) execute(ctx context.Context, it *item) e2eprobe.Result {
	// One run per binding at a time: the scenario instance is shared and a slow
	// run must not be lapped by its own schedule.
	if !it.running.CompareAndSwap(false, true) {
		return e2eprobe.Skip("in_flight", "previous run of this binding is still in progress")
	}
	defer it.running.Store(false)
	b := it.binding
	if b.Kind != e2eprobe.KindPulse {
		select {
		case r.sem <- struct{}{}:
		case <-ctx.Done():
			return e2eprobe.Skip("shutdown", "runner stopping")
		}
		defer func() { <-r.sem }()
	}

	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, r.opts.RunTimeout)
	defer cancel()
	ctx, slow := e2eprobe.WithSlowCalls(ctx, r.deps.Suite.AlertPolicy(b.Scenario).SlowCall.Duration)
	start := time.Now()
	res := slow.Judge(r.run(ctx, it))
	res.Duration = time.Since(start)
	if parent.Err() != nil && res.Status != e2eprobe.StatusPass {
		// A run cut short by shutdown is not evidence either way.
		return res
	}
	// The run context may already be past its deadline; pages go out on the
	// parent. The tracker sees the run before the status does, so a report sent
	// once every status shows a run describes every binding.
	r.tracker.Observe(parent, bindingKey(b), res)
	r.record(it, res)
	if res.Status != e2eprobe.StatusPass && r.deps.Logger != nil {
		r.deps.Logger.Info(parent, "e2eprobe scenario did not pass",
			"scenario", b.Scenario, "persona", b.Persona, "status", string(res.Status), "step", res.Step, "reason", res.Reason, "infra", strconv.FormatBool(res.Infra))
	}
	return res
}

// run resolves the persona and executes with panic recovery.
func (r *Runner) run(ctx context.Context, it *item) (res e2eprobe.Result) {
	b := it.binding
	var persona = (*world.Persona)(nil)
	if b.Persona != "" {
		p, ok := r.deps.World.Persona(b.Persona)
		if !ok || !p.Ready() {
			sc := NewContext(r.deps, p, b.Scenario)
			if p == nil {
				sc = NewContext(r.deps, nil, b.Scenario)
				sc.Attr("persona", b.Persona)
			}
			return sc.Skip("persona", "persona not provisioned")
		}
		persona = p
	}
	sc := NewContext(r.deps, persona, b.Scenario)
	defer func() {
		if rec := recover(); rec != nil {
			res = sc.Fail("panic", fmt.Errorf("panic: %v", rec))
		}
	}()
	return it.scenario.Run(ctx, sc)
}

func (r *Runner) record(it *item, res e2eprobe.Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.status[bindingKey(it.binding).String()]
	now := r.deps.now()
	st.Runs++
	if res.Status == e2eprobe.StatusPass {
		st.Passes++
	}
	st.LastRun = now
	st.Last = res
}

func (r *Runner) logHeartbeat(ctx context.Context) {
	if r.deps.Logger == nil {
		return
	}
	st := r.Status()
	runs, passes := 0, 0
	for _, b := range st.Bindings {
		runs += b.Runs
		passes += b.Passes
	}
	r.deps.Logger.Info(ctx, "e2eprobe heartbeat",
		"event", "e2eprobe.heartbeat", "run_id", r.deps.RunID, "uptime", r.deps.now().Sub(st.StartedAt).Round(time.Second).String(),
		"bindings", len(st.Bindings), "runs", runs, "passes", passes, "open_incidents", len(st.Open),
		"webhooks_received", st.Inbox.Total)
}

func (r *Runner) digestExtra() map[string]string {
	st := r.Status()
	extra := map[string]string{
		"webhooks received": strconv.Itoa(st.Inbox.Total),
		"events/day":        strconv.Itoa(r.deps.Suite.EventsPerDay(r.cat)),
	}
	if !st.Inbox.LastReceivedAt.IsZero() {
		extra["last webhook"] = st.Inbox.LastReceivedAt.UTC().Format(time.RFC3339)
	}
	batches := 0
	for _, ps := range st.Ledger.Personas {
		batches += ps.Batches
	}
	extra["event batches sent"] = strconv.Itoa(batches)
	if r.opts.Facts != nil {
		maps.Copy(extra, r.opts.Facts())
	}
	return extra
}
