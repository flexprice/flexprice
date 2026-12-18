package wallet_alerts

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
)

func (c *Check) runTrackWorkflow(
	ctx context.Context,
	w core.Window,
	now time.Time,
	ws sources.WalletAlertSources,
	envConfigs []sources.EnvAlertConfig,
	openCustomers []openCustomerRef,
) ([]core.Evaluation, error) {
	enabledMap := make(map[sources.TenantEnv]sources.EnvAlertConfig)
	enabledEnvs := make([]sources.TenantEnv, 0, len(envConfigs))
	maxDelay := defaultScheduleDelay

	for _, ec := range envConfigs {
		if !IsAlertEnabled(ec.WalletAlert) {
			continue
		}
		te := ec.TenantEnv()
		enabledMap[te] = ec
		enabledEnvs = append(enabledEnvs, te)
		if d := envScheduleDelay(&ec); d > maxDelay {
			maxDelay = d
		}
	}

	if len(enabledEnvs) == 0 && len(openCustomers) == 0 {
		return nil, nil
	}

	var (
		activities []sources.UsageActivity
		custMap    map[string]string
		err        error
	)

	// Re-read usage until its lag SLA passes.
	usageFrom := w.Start.Add(-maxDelay - c.cfg.SLA.WorkflowDelayBuffer - c.cfg.SLA.MaxWorkflowLag)

	if len(enabledEnvs) > 0 {
		activities, err = ws.ListActiveUsageCustomers(ctx, enabledEnvs, usageFrom, w.End, c.cfg.MaxBatchSize)
		if err != nil {
			return nil, err
		}
		if len(activities) > 0 {
			extIDs := make([]string, 0, len(activities))
			for _, act := range activities {
				extIDs = append(extIDs, act.ExternalCustomerID)
			}
			custMap, err = ws.MapExternalCustomersWithPrepaidWallets(ctx, enabledEnvs, extIDs)
			if err != nil {
				return nil, err
			}
		}
	}

	type mappedActivity struct {
		act        sources.UsageActivity
		customerID string
	}
	var mapped []mappedActivity
	for _, act := range activities {
		custID, ok := custMap[sources.ExternalCustomerKey(act.TenantID, act.EnvironmentID, act.ExternalCustomerID)]
		if !ok || custID == "" {
			continue
		}
		mapped = append(mapped, mappedActivity{act: act, customerID: custID})
	}

	var scopedOpen []openCustomerRef
	for _, oc := range openCustomers {
		if ws.Scope().AllowsTenant(oc.TenantID) {
			scopedOpen = append(scopedOpen, oc)
		}
	}

	if len(mapped) == 0 && len(scopedOpen) == 0 {
		return nil, nil
	}

	startAfter := usageFrom.Add(-maxDelay - c.cfg.SLA.WorkflowDelayBuffer)
	openByFP := make(map[string]struct{}, len(scopedOpen))
	for _, oc := range scopedOpen {
		openByFP[oc.Fingerprint] = struct{}{}
		if _, stillEnabled := enabledMap[sources.TenantEnv{TenantID: oc.TenantID, EnvironmentID: oc.EnvironmentID}]; !stillEnabled {
			continue
		}
		anchor := oc.MaxIngestedAt
		if anchor.IsZero() {
			anchor = oc.FirstSeenAt
		}
		if !anchor.IsZero() {
			candidate := anchor.Add(-maxDelay - c.cfg.SLA.WorkflowDelayBuffer)
			if candidate.Before(startAfter) {
				startAfter = candidate
			}
		}
	}

	workflows, err := ws.ListUsageAlertWorkflows(ctx, startAfter)
	if err != nil {
		return nil, err
	}

	var (
		evals         []core.Evaluation
		seenCustomers = make(map[string]struct{}, len(mapped))
	)

	for _, ma := range mapped {
		act := ma.act
		customerID := ma.customerID
		fp := usageWorkflowFingerprint(act.TenantID, act.EnvironmentID, customerID)
		seenCustomers[fp] = struct{}{}

		ec := enabledMap[sources.TenantEnv{TenantID: act.TenantID, EnvironmentID: act.EnvironmentID}]
		delay := envScheduleDelay(&ec)
		deadline := act.MaxIngestedAt.Add(delay).Add(c.cfg.SLA.WorkflowDelayBuffer)
		// Anchor the lag SLA on the NEWEST event in the window: a customer with
		// continuous usage has a MinIngestedAt hours old, and UsageAlertWorkflow
		// debounces/continues-as-new, so the only thing that must complete within
		// max_workflow_lag is the workflow picking up the latest usage.
		lagSLA := act.MaxIngestedAt.Add(delay).Add(c.cfg.SLA.MaxWorkflowLag)
		expectedAt := act.MaxIngestedAt.Add(delay)
		wfID := WorkflowID(act.TenantID, act.EnvironmentID, customerID)
		minIngested := act.MinIngestedAt

		usageHop := core.Hop{
			Name:       "usage_ingested",
			Status:     core.HopOK,
			ObservedAt: &minIngested,
			Detail:     fmt.Sprintf("events=%d min=%s max=%s", act.EventCount, act.MinIngestedAt.UTC().Format(time.RFC3339), act.MaxIngestedAt.UTC().Format(time.RFC3339)),
			Metadata: map[string]any{
				"max_ingested_at": act.MaxIngestedAt.UTC().Format(time.RFC3339Nano),
			},
		}

		exec := selectResponsibleExecution(workflows[wfID], act.MaxIngestedAt)
		eval := evaluateWorkflowHop(act.TenantID, act.EnvironmentID, customerID, fp, wfID, usageHop, exec, expectedAt, deadline, lagSLA, now)
		_, isOpen := openByFP[fp]
		if isOpen && eval.Verdict == core.VerdictOK && isPendingWorkflow(exec) {
			delete(seenCustomers, fp)
			continue
		}
		if !isOpen && eval.Verdict == core.VerdictOK && judgedByEarlierTick(act.MaxIngestedAt, exec, w.Start) {
			continue
		}
		evals = append(evals, eval)
	}

	// Re-verify Set C open Track B findings that did not have new usage in this window.
	for _, oc := range scopedOpen {
		if _, ok := seenCustomers[oc.Fingerprint]; ok {
			continue
		}
		ec, stillEnabled := enabledMap[sources.TenantEnv{TenantID: oc.TenantID, EnvironmentID: oc.EnvironmentID}]
		if !stillEnabled {
			evals = append(evals, core.Evaluation{
				CheckName:     CheckName,
				TenantID:      oc.TenantID,
				EnvironmentID: oc.EnvironmentID,
				CustomerID:    oc.CustomerID,
				EntityType:    "customer",
				EntityID:      oc.CustomerID,
				Fingerprint:   oc.Fingerprint,
				Verdict:       core.VerdictOK,
				Severity:      core.SeverityInfo,
				Hops: []core.Hop{
					{
						Name:       "workflow_executed",
						Status:     core.HopSkipped,
						ObservedAt: &now,
						Detail:     "wallet alerts disabled for environment",
					},
				},
				RecordHistory: false,
			})
			continue
		}

		delay := envScheduleDelay(&ec)
		wfID := WorkflowID(oc.TenantID, oc.EnvironmentID, oc.CustomerID)
		usageAt := oc.MaxIngestedAt
		if usageAt.IsZero() {
			usageAt = oc.FirstSeenAt
		}
		if usageAt.IsZero() {
			usageAt = w.Start
		}
		usageHop := core.Hop{
			Name:       "usage_ingested",
			Status:     core.HopOK,
			ObservedAt: &usageAt,
			Detail:     "re-verifying open finding from prior window",
		}
		if !oc.MaxIngestedAt.IsZero() {
			usageHop.Metadata = map[string]any{
				"max_ingested_at": oc.MaxIngestedAt.UTC().Format(time.RFC3339Nano),
			}
		}
		exec := selectResponsibleExecution(workflows[wfID], usageAt)
		if exec != nil && exec.Status == sources.WorkflowStatusCompleted {
			sameLateRun := oc.Verdict == core.VerdictLate && oc.LastRunID != "" && exec.RunID == oc.LastRunID
			if sameLateRun {
				if later := selectSubsequentCompleted(workflows[wfID], oc.LastRunID, oc.LastObservedAt); later != nil {
					exec = later
					sameLateRun = false
				}
			}
			if !sameLateRun {
				obs := exec.StartTime
				if exec.CloseTime != nil {
					obs = *exec.CloseTime
				}
				evals = append(evals, core.Evaluation{
					CheckName:     CheckName,
					TenantID:      oc.TenantID,
					EnvironmentID: oc.EnvironmentID,
					CustomerID:    oc.CustomerID,
					EntityType:    "customer",
					EntityID:      oc.CustomerID,
					Fingerprint:   oc.Fingerprint,
					Verdict:       core.VerdictOK,
					Severity:      core.SeverityInfo,
					ActualAt:      &obs,
					Hops: []core.Hop{
						usageHop,
						{
							Name:       "workflow_executed",
							Status:     core.HopOK,
							ObservedAt: &obs,
							RefID:      exec.RunID,
							Detail:     fmt.Sprintf("subsequent %s completed", wfID),
						},
					},
					RecordHistory: true,
				})
				continue
			}
		}

		deadline := usageAt.Add(delay).Add(c.cfg.SLA.WorkflowDelayBuffer)
		lagSLA := usageAt.Add(delay).Add(c.cfg.SLA.MaxWorkflowLag)
		eval := evaluateWorkflowHop(oc.TenantID, oc.EnvironmentID, oc.CustomerID, oc.Fingerprint, wfID, usageHop, exec, usageAt.Add(delay), deadline, lagSLA, now)
		if eval.Verdict == core.VerdictOK && isPendingWorkflow(exec) {
			continue
		}
		evals = append(evals, eval)
	}

	return evals, nil
}

func isFailedWorkflow(exec *sources.WorkflowExecution) bool {
	return exec.Status != sources.WorkflowStatusCompleted && !isPendingWorkflow(exec)
}

func isPendingWorkflow(exec *sources.WorkflowExecution) bool {
	return exec == nil || exec.Status == sources.WorkflowStatusRunning || exec.Status == sources.WorkflowStatusContinuedAsNew
}

// judgedByEarlierTick: re-read usage, run closed before window.
func judgedByEarlierTick(usageAt time.Time, exec *sources.WorkflowExecution, windowStart time.Time) bool {
	if !usageAt.Before(windowStart) || exec == nil || exec.CloseTime == nil {
		return false
	}
	return exec.CloseTime.Before(windowStart)
}

func selectSubsequentCompleted(execs []sources.WorkflowExecution, prevRunID string, prevObservedAt time.Time) *sources.WorkflowExecution {
	var best *sources.WorkflowExecution
	for i := range execs {
		e := &execs[i]
		if e.Status != sources.WorkflowStatusCompleted {
			continue
		}
		if prevRunID != "" && e.RunID == prevRunID {
			continue
		}
		obs := e.StartTime
		if e.CloseTime != nil {
			obs = *e.CloseTime
		}
		if !prevObservedAt.IsZero() && !obs.After(prevObservedAt) {
			continue
		}
		if best == nil || e.StartTime.Before(best.StartTime) {
			best = e
		}
	}
	return best
}

// selectResponsibleExecution picks the execution that had the chance to process the newest usage
// event in the window: the earliest execution still running, or closed at/after that event.
// Later executions belong to later usage (possibly past the window end) and must not be judged
// against this event, and executions that closed before the event cannot have seen it. Returns
// nil when no execution has covered the event yet, which the caller treats as "within grace" or
// "missed" depending on the deadline.
func selectResponsibleExecution(execs []sources.WorkflowExecution, newestEvent time.Time) *sources.WorkflowExecution {
	var best *sources.WorkflowExecution
	for i := range execs {
		e := &execs[i]
		if e.CloseTime != nil && e.CloseTime.Before(newestEvent) {
			continue
		}
		if best == nil || e.StartTime.Before(best.StartTime) {
			best = e
		}
	}
	// Follow CONTINUED_AS_NEW chains to the earliest successor starting at or after CloseTime
	// so a stale run that continued as new is judged by its successor's outcome.
	visited := make(map[*sources.WorkflowExecution]struct{})
	for best != nil && best.Status == sources.WorkflowStatusContinuedAsNew && best.CloseTime != nil {
		if _, seen := visited[best]; seen {
			break
		}
		visited[best] = struct{}{}
		var next *sources.WorkflowExecution
		for i := range execs {
			e := &execs[i]
			if e == best || (best.RunID != "" && e.RunID == best.RunID) {
				continue
			}
			if e.WorkflowID != best.WorkflowID || e.StartTime.Before(*best.CloseTime) {
				continue
			}
			if next == nil || e.StartTime.Before(next.StartTime) {
				next = e
			}
		}
		if next == nil {
			break
		}
		best = next
	}
	if best != nil && isFailedWorkflow(best) {
		var retry *sources.WorkflowExecution
		for i := range execs {
			e := &execs[i]
			if e.Status != sources.WorkflowStatusCompleted || !e.StartTime.After(best.StartTime) {
				continue
			}
			if retry == nil || e.StartTime.Before(retry.StartTime) {
				retry = e
			}
		}
		if retry != nil {
			best = retry
		}
	}
	return best
}

func evaluateWorkflowHop(
	tenantID, envID, customerID, fp, wfID string,
	usageHop core.Hop,
	exec *sources.WorkflowExecution,
	expectedAt, deadline, lagSLA, now time.Time,
) core.Evaluation {
	base := core.Evaluation{
		CheckName:     CheckName,
		TenantID:      tenantID,
		EnvironmentID: envID,
		CustomerID:    customerID,
		EntityType:    "customer",
		EntityID:      customerID,
		Fingerprint:   fp,
		ExpectedAt:    &expectedAt,
	}

	if exec == nil {
		if !now.After(deadline) {
			base.Verdict = core.VerdictOK
			base.Severity = core.SeverityInfo
			base.Hops = []core.Hop{
				usageHop,
				{
					Name:   "workflow_executed",
					Status: core.HopOK,
					Detail: fmt.Sprintf("%s not yet started; within delay grace until %s", wfID, deadline.UTC().Format(time.RFC3339)),
				},
			}
			return base
		}
		base.Verdict = core.VerdictMissed
		base.Severity = core.SeverityCritical
		base.FailedHop = "workflow_executed"
		base.Hops = []core.Hop{
			usageHop,
			{
				Name:   "workflow_executed",
				Status: core.HopMissing,
				Detail: fmt.Sprintf("no %s execution found past deadline %s", wfID, deadline.UTC().Format(time.RFC3339)),
			},
		}
		return base
	}

	switch exec.Status {
	case sources.WorkflowStatusCompleted:
		obs := exec.StartTime
		if exec.CloseTime != nil {
			obs = *exec.CloseTime
		}
		lagMs := obs.Sub(expectedAt).Milliseconds()
		if lagMs < 0 {
			lagMs = 0
		}
		base.ActualAt = &obs
		base.LagMs = &lagMs
		base.RecordHistory = true
		if exec.CloseTime != nil && exec.CloseTime.After(lagSLA) {
			base.Verdict = core.VerdictLate
			base.Severity = core.SeverityWarning
			base.FailedHop = "workflow_executed"
			base.Hops = []core.Hop{
				usageHop,
				{
					Name:       "workflow_executed",
					Status:     core.HopLate,
					ObservedAt: &obs,
					LagMs:      &lagMs,
					RefID:      exec.RunID,
					Detail:     fmt.Sprintf("%s completed after max_workflow_lag (%s > %s)", wfID, obs.UTC().Format(time.RFC3339), lagSLA.UTC().Format(time.RFC3339)),
				},
			}
			return base
		}
		base.Verdict = core.VerdictOK
		base.Severity = core.SeverityInfo
		base.Hops = []core.Hop{
			usageHop,
			{
				Name:       "workflow_executed",
				Status:     core.HopOK,
				ObservedAt: &obs,
				LagMs:      &lagMs,
				RefID:      exec.RunID,
				Detail:     fmt.Sprintf("%s completed within SLA", wfID),
			},
		}
		return base

	case sources.WorkflowStatusRunning, sources.WorkflowStatusContinuedAsNew:
		start := exec.StartTime
		runDeadline := deadline
		if !start.After(deadline) {
			runDeadline = lagSLA
		}
		if !now.After(runDeadline) {
			base.Verdict = core.VerdictOK
			base.Severity = core.SeverityInfo
			base.ActualAt = &start
			base.Hops = []core.Hop{
				usageHop,
				{
					Name:       "workflow_executed",
					Status:     core.HopOK,
					ObservedAt: &start,
					RefID:      exec.RunID,
					Detail:     fmt.Sprintf("%s status=%s within schedule delay until %s", wfID, exec.Status, deadline.UTC().Format(time.RFC3339)),
				},
			}
			return base
		}
		lagMs := now.Sub(expectedAt).Milliseconds()
		if lagMs < 0 {
			lagMs = 0
		}
		base.Verdict = core.VerdictLate
		base.Severity = core.SeverityWarning
		base.FailedHop = "workflow_executed"
		base.LagMs = &lagMs
		base.Hops = []core.Hop{
			usageHop,
			{
				Name:       "workflow_executed",
				Status:     core.HopLate,
				ObservedAt: &start,
				LagMs:      &lagMs,
				RefID:      exec.RunID,
				Detail:     fmt.Sprintf("%s still %s past deadline %s", wfID, exec.Status, runDeadline.UTC().Format(time.RFC3339)),
			},
		}
		return base

	default:
		obs := exec.StartTime
		if exec.CloseTime != nil {
			obs = *exec.CloseTime
		}
		base.Verdict = core.VerdictMissed
		base.Severity = core.SeverityCritical
		base.FailedHop = "workflow_executed"
		base.ActualAt = &obs
		base.Hops = []core.Hop{
			usageHop,
			{
				Name:       "workflow_executed",
				Status:     core.HopFailed,
				ObservedAt: &obs,
				RefID:      exec.RunID,
				Detail:     fmt.Sprintf("%s ended with status=%s", wfID, exec.Status),
			},
		}
		return base
	}
}
