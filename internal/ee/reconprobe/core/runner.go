package core

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/google/uuid"
)

// RunnerStore is the persistence contract required by Runner.
// Both store.PostgresStore and store.MemoryStore satisfy this interface.
type RunnerStore interface {
	AcquireLease(ctx context.Context, checkName, holderID string, ttl time.Duration, now time.Time) (bool, error)
	ReleaseLease(ctx context.Context, checkName, holderID string) error
	GetWatermark(ctx context.Context, checkName string) (time.Time, bool, error)
	ListOpenFindings(ctx context.Context, checkName string) ([]Finding, error)
	SaveRunAndResults(ctx context.Context, in SaveRunInput) (SaveRunResult, error)
	ListPendingRecoveries(ctx context.Context, checkName string, notBefore time.Time, limit int) ([]Finding, error)
	GetLatestRuns(ctx context.Context) (map[string]RunSummary, error)
	CountOpenFindingsByCheck(ctx context.Context) (map[string]int, error)
	GetDigestStats(ctx context.Context, since, until time.Time) (DigestStats, error)
	EnsureMonthlyPartitions(ctx context.Context, now time.Time, monthsAhead int) error
	DropOldPartitions(ctx context.Context, now time.Time, retentionMonths int) ([]string, error)
	PruneResolvedFindings(ctx context.Context, olderThan time.Time, batchSize int) (int64, error)
}

// IncidentHandler is the alerting contract invoked by Runner after check executions,
// check infrastructure errors, and daily digest ticks.
type IncidentHandler interface {
	ProcessRun(ctx context.Context, checkName string, policy AlertingPolicy, res SaveRunResult, now time.Time) error
	ReportInfraError(ctx context.Context, checkName string, consecutiveErrors int, err error, now time.Time) error
	SendDigest(ctx context.Context, stats DigestStats, now time.Time) error
}

// RunnerConfig tunes Runner scheduling, retention, and digest loops.
type RunnerConfig struct {
	HolderID                      string
	RetentionEvaluationsMonths    int
	RetentionResolvedFindingsDays int
	DailyDigestUTCHour            int           // 0..23; negative disables daily digest loop
	RecoveryMaxAge                time.Duration // pending recovery notices older than this are dropped (default 7d)
	RecoveryBatchLimit            int           // max pending recoveries re-offered per tick (default 500)
	MaintenanceInterval           time.Duration
	Now                           func() time.Time
	Logger                        *slog.Logger
}

type checkRuntimeState struct {
	lastRunAt         *time.Time
	lastStatus        RunStatus
	lastError         string
	consecutiveErrors int
	openFindings      int
}

// Runner schedules and executes registered reconciliation checks, manages leases
// and watermarks, persists results atomically, runs daily partition/retention
// maintenance, and drives daily Slack digests.
type Runner struct {
	registry  *Registry
	src       sources.Sources
	store     RunnerStore
	incidents IncidentHandler
	cfg       RunnerConfig
	log       *slog.Logger
	now       func() time.Time

	mu        sync.RWMutex
	startedAt time.Time
	states    map[string]*checkRuntimeState
}

// NewRunner constructs a Runner with sensible defaults for unspecified config fields.
func NewRunner(reg *Registry, src sources.Sources, st RunnerStore, inc IncidentHandler, cfg RunnerConfig) *Runner {
	if cfg.HolderID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "reconprobe"
		}
		cfg.HolderID = fmt.Sprintf("%s-%s", host, uuid.NewString()[:8])
	}
	if cfg.RetentionEvaluationsMonths <= 0 {
		cfg.RetentionEvaluationsMonths = 3
	}
	if cfg.RetentionResolvedFindingsDays <= 0 {
		cfg.RetentionResolvedFindingsDays = 180
	}
	if cfg.RecoveryMaxAge <= 0 {
		cfg.RecoveryMaxAge = 7 * 24 * time.Hour
	}
	if cfg.RecoveryBatchLimit <= 0 {
		cfg.RecoveryBatchLimit = 500
	}
	if cfg.MaintenanceInterval <= 0 {
		cfg.MaintenanceInterval = 24 * time.Hour
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	lg := cfg.Logger
	if lg == nil {
		lg = slog.Default()
	}

	return &Runner{
		registry:  reg,
		src:       src,
		store:     st,
		incidents: inc,
		cfg:       cfg,
		log:       lg,
		now:       nowFn,
		startedAt: nowFn(),
		states:    make(map[string]*checkRuntimeState),
	}
}

// Start runs per-check scheduling loops, daily partition/retention maintenance,
// and the daily Slack digest loop until ctx is cancelled.
func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	r.startedAt = r.now()
	r.mu.Unlock()

	var wg sync.WaitGroup

	// 1. Daily partition & retention maintenance loop (runs immediately on start).
	if r.store != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.maintenanceLoop(ctx)
		}()
	}

	// 2. Daily Slack digest loop.
	if r.store != nil && r.incidents != nil && r.cfg.DailyDigestUTCHour >= 0 && r.cfg.DailyDigestUTCHour <= 23 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.digestLoop(ctx)
		}()
	}

	// 3. Per-check scheduler loops.
	for _, rc := range r.registry.List() {
		if !rc.Policy.Enabled {
			r.log.Info("check disabled; skipping scheduler", "check", rc.Check.Name())
			continue
		}
		interval := rc.Policy.Interval
		if interval <= 0 {
			interval = 5 * time.Minute
		}
		checkName := rc.Check.Name()
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.checkLoop(ctx, checkName, interval)
		}()
	}

	<-ctx.Done()
	wg.Wait()
	return nil
}

func (r *Runner) checkLoop(ctx context.Context, checkName string, interval time.Duration) {
	r.log.Info("starting check scheduler", "check", checkName, "interval", interval.String())
	r.runScheduledTick(ctx, checkName)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.runScheduledTick(ctx, checkName)
		}
	}
}

func (r *Runner) runScheduledTick(ctx context.Context, checkName string) {
	if ctx.Err() != nil {
		return
	}
	summary, _, err := r.RunOnce(ctx, checkName, RunOnceOptions{})
	if err != nil {
		r.log.Error("check tick failed", "check", checkName, "error", err)
		return
	}
	if summary.RunID != "" {
		r.log.Info("check tick completed",
			"check", checkName,
			"run_id", summary.RunID,
			"evaluated", summary.EvaluatedCount,
			"ok", summary.OKCount,
			"late", summary.LateCount,
			"missed", summary.MissedCount,
			"drift", summary.DriftCount,
			"duration_ms", summary.DurationMs,
		)
	}
}

func (r *Runner) maintenanceLoop(ctx context.Context) {
	if err := r.RunMaintenance(ctx); err != nil {
		r.log.Error("initial partition/retention maintenance failed", "error", err)
	}
	ticker := time.NewTicker(r.cfg.MaintenanceInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.RunMaintenance(ctx); err != nil {
				r.log.Error("scheduled partition/retention maintenance failed", "error", err)
			}
		}
	}
}

// RunMaintenance ensures upcoming monthly partitions exist, drops expired evaluation
// partitions, and prunes old resolved findings in bounded batches.
func (r *Runner) RunMaintenance(ctx context.Context) error {
	if r.store == nil {
		return nil
	}
	now := r.now()
	if err := r.store.EnsureMonthlyPartitions(ctx, now, 1); err != nil {
		return fmt.Errorf("ensure monthly partitions: %w", err)
	}
	dropped, err := r.store.DropOldPartitions(ctx, now, r.cfg.RetentionEvaluationsMonths)
	if err != nil {
		return fmt.Errorf("drop old partitions: %w", err)
	}
	if len(dropped) > 0 {
		r.log.Info("dropped expired evaluation partitions", "partitions", dropped)
	}
	cutoff := now.AddDate(0, 0, -r.cfg.RetentionResolvedFindingsDays)
	pruned, err := r.store.PruneResolvedFindings(ctx, cutoff, 1000)
	if err != nil {
		return fmt.Errorf("prune resolved findings: %w", err)
	}
	if pruned > 0 {
		r.log.Info("pruned old resolved findings", "count", pruned, "older_than", cutoff.Format(time.RFC3339))
	}
	return nil
}

func (r *Runner) digestLoop(ctx context.Context) {
	for {
		now := r.now().UTC()
		next := nextUTCHour(now, r.cfg.DailyDigestUTCHour)
		wait := next.Sub(now)
		if wait <= 0 {
			wait = time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := r.RunDigest(ctx); err != nil {
				r.log.Error("daily digest failed", "error", err)
			}
		}
	}
}

// RunDigest queries the last 24h of recon stats and dispatches the daily digest notification.
func (r *Runner) RunDigest(ctx context.Context) error {
	if r.store == nil || r.incidents == nil {
		return nil
	}
	until := r.now().UTC()
	since := until.Add(-24 * time.Hour)
	stats, err := r.store.GetDigestStats(ctx, since, until)
	if err != nil {
		return fmt.Errorf("get digest stats: %w", err)
	}
	return r.incidents.SendDigest(ctx, stats, until)
}

func nextUTCHour(now time.Time, hour int) time.Time {
	now = now.UTC()
	candidate := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.UTC)
	if !candidate.After(now) {
		candidate = candidate.Add(24 * time.Hour)
	}
	return candidate
}

// RunOnce executes a single check run. Supports both scheduled ticks and ad-hoc /
// backfill executions (opts.From, opts.To, opts.DryRun).
func (r *Runner) RunOnce(ctx context.Context, checkName string, opts RunOnceOptions) (RunSummary, []Evaluation, error) {
	chk, policy, ok := r.registry.Get(checkName)
	if !ok {
		return RunSummary{}, nil, fmt.Errorf("core: unknown check %q", checkName)
	}

	startedAt := r.now().UTC()
	explicitWindow := opts.From != nil || opts.To != nil

	timeout := policy.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	// The tick deadline starts here, at lease acquisition, so setup latency
	// (window computation, finding discovery) shrinks the check budget instead
	// of pushing execution past the fenced lease expiry.
	tickDeadline := time.Now().Add(timeout)

	// Acquire per-check lease unless running in dry-run mode.
	if !opts.DryRun && r.store != nil {
		leaseTTL := timeout + 30*time.Second
		acquired, err := r.store.AcquireLease(ctx, checkName, r.cfg.HolderID, leaseTTL, startedAt)
		if err != nil {
			r.recordInfraFailure(ctx, checkName, fmt.Errorf("acquire lease: %w", err), startedAt)
			return RunSummary{}, nil, fmt.Errorf("core: acquire lease for %q: %w", checkName, err)
		}
		if !acquired {
			r.log.Info("check lease held by another runner; skipping tick", "check", checkName, "holder", r.cfg.HolderID)
			return RunSummary{CheckName: checkName, Status: RunStatusOK, StartedAt: startedAt, FinishedAt: r.now().UTC()}, nil, nil
		}
		defer func() {
			relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.store.ReleaseLease(relCtx, checkName, r.cfg.HolderID); err != nil {
				r.log.Warn("failed to release check lease", "check", checkName, "holder", r.cfg.HolderID, "error", err)
			}
		}()
	}

	// Compute evaluation window.
	win, skip, err := r.computeWindow(ctx, checkName, policy, opts, startedAt)
	if err != nil {
		if !opts.DryRun {
			r.recordInfraFailure(ctx, checkName, fmt.Errorf("compute window: %w", err), startedAt)
		}
		return RunSummary{}, nil, fmt.Errorf("core: compute window for %q: %w", checkName, err)
	}
	if skip {
		// Nothing new beyond watermark yet; count as healthy heartbeat.
		if !opts.DryRun {
			r.recordHeartbeatOK(checkName, startedAt)
		}
		return RunSummary{CheckName: checkName, WindowStart: win.Start, WindowEnd: win.End, Status: RunStatusOK, StartedAt: startedAt, FinishedAt: r.now().UTC()}, nil, nil
	}

	// Load currently open findings so delayed actions can auto-resolve.
	if r.store != nil {
		openFindings, err := r.store.ListOpenFindings(ctx, checkName)
		if err != nil {
			if !opts.DryRun {
				r.recordInfraFailure(ctx, checkName, fmt.Errorf("list open findings: %w", err), startedAt)
			}
			return RunSummary{}, nil, fmt.Errorf("core: list open findings for %q: %w", checkName, err)
		}
		win.OpenEntities = make([]OpenEntityRef, len(openFindings))
		for i, f := range openFindings {
			win.OpenEntities[i] = OpenEntityRef{
				FindingID:     f.ID,
				Fingerprint:   f.Fingerprint,
				TenantID:      f.TenantID,
				EnvironmentID: f.EnvironmentID,
				CustomerID:    f.CustomerID,
				EntityType:    f.EntityType,
				EntityID:      f.EntityID,
				Verdict:       f.Verdict,
				FailedHop:     f.FailedHop,
				FirstSeenAt:   f.FirstSeenAt,
			}
		}
	}

	// Execute check with timeout and panic recovery.
	checkCtx, cancel := context.WithDeadline(ctx, tickDeadline)
	evals, runErr := r.executeSafe(checkCtx, chk, win)
	cancel()

	finishedAt := r.now().UTC()
	durationMs := finishedAt.Sub(startedAt).Milliseconds()
	if durationMs < 0 {
		durationMs = 0
	}

	summary := RunSummary{
		RunID:       "run_" + uuid.NewString(),
		CheckName:   checkName,
		WindowStart: win.Start,
		WindowEnd:   win.End,
		DurationMs:  durationMs,
		StartedAt:   startedAt,
		FinishedAt:  finishedAt,
	}

	if runErr != nil {
		summary.Status = RunStatusError
		summary.Error = runErr.Error()
		if !opts.DryRun && r.store != nil {
			if _, saveErr := r.store.SaveRunAndResults(ctx, SaveRunInput{
				Run:              summary,
				AdvanceWatermark: false,
				Now:              finishedAt,
			}); saveErr != nil {
				r.log.Error("failed to record error run summary", "check", checkName, "error", saveErr)
			}
		}
		if !opts.DryRun {
			r.recordInfraFailure(ctx, checkName, runErr, finishedAt)
		}
		return summary, nil, runErr
	}

	// Tally verdicts and normalize CheckName on evaluations.
	summary.Status = RunStatusOK
	summary.EvaluatedCount = len(evals)
	for i := range evals {
		if evals[i].CheckName == "" {
			evals[i].CheckName = checkName
		}
		switch evals[i].Verdict {
		case VerdictOK:
			summary.OKCount++
		case VerdictLate:
			summary.LateCount++
		case VerdictMissed:
			summary.MissedCount++
		case VerdictDrift:
			summary.DriftCount++
		}
	}

	if opts.DryRun || r.store == nil {
		return summary, evals, nil
	}

	saveRes, err := r.store.SaveRunAndResults(ctx, SaveRunInput{
		Run:              summary,
		Evaluations:      evals,
		OpenEntities:     win.OpenEntities,
		AdvanceWatermark: policy.UseWatermark && !explicitWindow,
		NewWatermark:     win.End,
		Now:              finishedAt,
		LeaseHolderID:    r.cfg.HolderID,
	})
	if err != nil {
		r.recordInfraFailure(ctx, checkName, fmt.Errorf("save run results: %w", err), finishedAt)
		return summary, evals, fmt.Errorf("core: save run results for %q: %w", checkName, err)
	}

	r.recordRunSuccess(checkName, finishedAt, len(saveRes.OpenFindings))

	if r.incidents != nil {
		saveRes.ResolvedFindings = r.withPendingRecoveries(ctx, checkName, saveRes.ResolvedFindings, finishedAt)
		if err := r.incidents.ProcessRun(ctx, checkName, policy.Alerting, saveRes, finishedAt); err != nil {
			r.log.Error("incident processing failed", "check", checkName, "run_id", summary.RunID, "error", err)
		}
	}

	return summary, evals, nil
}

// withPendingRecoveries merges findings whose recovery notice has not been delivered yet
// (for example because Slack failed on an earlier tick or the process restarted) into the
// freshly resolved ones, de-duplicated by finding ID. Recovery notices are therefore driven
// by durable store state rather than only by the run that resolved a finding. A listing
// failure is logged and the run's own resolved findings are still processed.
func (r *Runner) withPendingRecoveries(ctx context.Context, checkName string, resolved []Finding, now time.Time) []Finding {
	pending, err := r.store.ListPendingRecoveries(ctx, checkName, now.Add(-r.cfg.RecoveryMaxAge), r.cfg.RecoveryBatchLimit)
	if err != nil {
		r.log.Error("failed to list pending recoveries", "check", checkName, "error", err)
		return resolved
	}
	if len(pending) == 0 {
		return resolved
	}
	seen := make(map[string]struct{}, len(resolved)+len(pending))
	merged := make([]Finding, 0, len(resolved)+len(pending))
	for _, f := range resolved {
		seen[f.ID] = struct{}{}
		merged = append(merged, f)
	}
	for _, f := range pending {
		if _, dup := seen[f.ID]; dup {
			continue
		}
		seen[f.ID] = struct{}{}
		merged = append(merged, f)
	}
	return merged
}

func (r *Runner) computeWindow(ctx context.Context, checkName string, policy Policy, opts RunOnceOptions, now time.Time) (Window, bool, error) {
	if opts.From != nil || opts.To != nil {
		end := now
		if opts.To != nil {
			end = opts.To.UTC()
		}
		var start time.Time
		if opts.From != nil {
			start = opts.From.UTC()
		} else if policy.UseWatermark {
			lookback := policy.InitialLookback
			if lookback <= 0 {
				lookback = policy.Interval
			}
			if lookback <= 0 {
				lookback = 15 * time.Minute
			}
			start = end.Add(-lookback)
		}
		if !start.IsZero() && end.Before(start) {
			return Window{}, false, fmt.Errorf("window end (%s) precedes start (%s)", end.Format(time.RFC3339), start.Format(time.RFC3339))
		}
		return Window{Start: start, End: end}, false, nil
	}

	if !policy.UseWatermark {
		return Window{Start: time.Time{}, End: now}, false, nil
	}

	graceEnd := now.Add(-policy.Grace)
	var cursor time.Time
	var found bool
	if r.store != nil {
		var err error
		cursor, found, err = r.store.GetWatermark(ctx, checkName)
		if err != nil {
			return Window{}, false, err
		}
	}
	if !found {
		lookback := policy.InitialLookback
		if lookback <= 0 {
			lookback = policy.Interval
		}
		if lookback <= 0 {
			lookback = 15 * time.Minute
		}
		cursor = graceEnd.Add(-lookback)
	}

	windowEnd := graceEnd
	if policy.MaxCatchupSpan > 0 {
		maxEnd := cursor.Add(policy.MaxCatchupSpan)
		if windowEnd.After(maxEnd) {
			windowEnd = maxEnd
		}
	}
	if !windowEnd.After(cursor) {
		return Window{Start: cursor.Add(-policy.Overlap), End: windowEnd}, true, nil
	}
	windowStart := cursor.Add(-policy.Overlap)
	return Window{Start: windowStart, End: windowEnd}, false, nil
}

func (r *Runner) executeSafe(ctx context.Context, chk Check, w Window) (evals []Evaluation, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			r.log.Error("panic recovered inside check execution",
				"check", chk.Name(),
				"panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()),
			)
			err = fmt.Errorf("panic in check %q: %v", chk.Name(), rec)
		}
	}()
	return chk.Run(ctx, w, r.src)
}

func (r *Runner) stateForLocked(checkName string) *checkRuntimeState {
	st, ok := r.states[checkName]
	if !ok {
		st = &checkRuntimeState{}
		r.states[checkName] = st
	}
	return st
}

func (r *Runner) recordHeartbeatOK(checkName string, at time.Time) {
	r.mu.Lock()
	st := r.stateForLocked(checkName)
	t := at
	st.lastRunAt = &t
	st.lastStatus = RunStatusOK
	st.lastError = ""
	st.consecutiveErrors = 0
	r.mu.Unlock()
}

func (r *Runner) recordRunSuccess(checkName string, at time.Time, openCount int) {
	r.mu.Lock()
	st := r.stateForLocked(checkName)
	t := at
	st.lastRunAt = &t
	st.lastStatus = RunStatusOK
	st.lastError = ""
	st.consecutiveErrors = 0
	st.openFindings = openCount
	r.mu.Unlock()
}

func (r *Runner) recordInfraFailure(ctx context.Context, checkName string, err error, at time.Time) {
	r.mu.Lock()
	st := r.stateForLocked(checkName)
	t := at
	st.lastRunAt = &t
	st.lastStatus = RunStatusError
	st.lastError = err.Error()
	st.consecutiveErrors++
	consec := st.consecutiveErrors
	r.mu.Unlock()

	if r.incidents != nil {
		if notifyErr := r.incidents.ReportInfraError(ctx, checkName, consec, err, at); notifyErr != nil {
			r.log.Error("failed to report infra error", "check", checkName, "error", notifyErr)
		}
	}
}

// Health evaluates heartbeat freshness for every registered check.
// An enabled check is unhealthy if it has not completed a run within 3 * interval
// (after startup grace of 3 * interval).
func (r *Runner) Health(ctx context.Context) ([]CheckHealth, bool) {
	now := r.now().UTC()

	var openByCheck map[string]int
	if r.store != nil {
		if counts, err := r.store.CountOpenFindingsByCheck(ctx); err == nil {
			openByCheck = counts
		}
	}

	r.mu.RLock()
	startedAt := r.startedAt
	registered := r.registry.List()
	results := make([]CheckHealth, 0, len(registered))
	allHealthy := true

	for _, rc := range registered {
		name := rc.Check.Name()
		interval := rc.Policy.Interval
		if interval <= 0 {
			interval = 5 * time.Minute
		}
		st := r.states[name]

		ch := CheckHealth{
			CheckName: name,
			Enabled:   rc.Policy.Enabled,
			Interval:  interval,
			Healthy:   true,
		}
		if st != nil {
			if st.lastRunAt != nil {
				t := *st.lastRunAt
				ch.LastRunAt = &t
			}
			ch.LastRunStatus = st.lastStatus
			ch.LastError = st.lastError
			ch.ConsecutiveErrors = st.consecutiveErrors
			ch.OpenFindings = st.openFindings
		}
		if openByCheck != nil {
			ch.OpenFindings = openByCheck[name]
		}

		if !rc.Policy.Enabled {
			ch.Reason = "disabled"
			results = append(results, ch)
			continue
		}

		staleThreshold := 3 * interval
		if ch.LastRunAt == nil {
			if now.Sub(startedAt) > staleThreshold {
				ch.Healthy = false
				ch.Reason = fmt.Sprintf("no completed run within %s startup window", staleThreshold)
				allHealthy = false
			}
		} else if age := now.Sub(*ch.LastRunAt); age > staleThreshold {
			ch.Healthy = false
			ch.Reason = fmt.Sprintf("heartbeat stale (%s > %s)", age.Round(time.Second), staleThreshold)
			allHealthy = false
		}
		results = append(results, ch)
	}
	r.mu.RUnlock()

	return results, allHealthy
}

// StartedAt returns the runner start timestamp.
func (r *Runner) StartedAt() time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.startedAt
}

// Uptime returns the elapsed duration since the runner started.
func (r *Runner) Uptime() time.Duration {
	r.mu.RLock()
	started := r.startedAt
	r.mu.RUnlock()
	d := r.now().UTC().Sub(started)
	if d < 0 {
		return 0
	}
	return d
}
