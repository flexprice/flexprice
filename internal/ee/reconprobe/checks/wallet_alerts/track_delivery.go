package wallet_alerts

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/shopspring/decimal"
)

type systemEventKey struct {
	tenantID  string
	envID     string
	entityID  string
	eventName string
}

func indexSystemEvents(events []sources.SystemEventRecord) map[systemEventKey][]sources.SystemEventRecord {
	idx := make(map[systemEventKey][]sources.SystemEventRecord, len(events))
	for _, se := range events {
		k := systemEventKey{
			tenantID:  se.TenantID,
			envID:     se.EnvironmentID,
			entityID:  se.EntityID,
			eventName: se.EventName,
		}
		idx[k] = append(idx[k], se)
	}
	return idx
}

func matchClosestSystemEvent(
	idx map[systemEventKey][]sources.SystemEventRecord,
	tenantID, envID, entityID, eventName string,
	alertCreatedAt time.Time,
) *sources.SystemEventRecord {
	candidates := idx[systemEventKey{
		tenantID:  tenantID,
		envID:     envID,
		entityID:  entityID,
		eventName: eventName,
	}]
	if len(candidates) == 0 {
		return nil
	}
	windowStart := alertCreatedAt.Add(-1 * time.Second)
	windowEnd := alertCreatedAt.Add(2 * time.Minute)

	var (
		best     *sources.SystemEventRecord
		bestDiff time.Duration
	)
	for i := range candidates {
		se := &candidates[i]
		if se.CreatedAt.Before(windowStart) || se.CreatedAt.After(windowEnd) {
			continue
		}
		diff := se.CreatedAt.Sub(alertCreatedAt)
		if diff < 0 {
			diff = -diff
		}
		if best == nil || diff < bestDiff {
			best = se
			bestDiff = diff
		}
	}
	return best
}

type deliveryOutcome struct {
	verdict   core.Verdict
	severity  core.Severity
	failedHop string
	actualAt  *time.Time
	lagMs     *int64
	hops      []core.Hop
}

func (c *Check) evaluateDelivery(
	se *sources.SystemEventRecord,
	expectedEvent string,
	now time.Time,
	overshootExceeded bool,
) deliveryOutcome {
	if se == nil {
		return deliveryOutcome{
			verdict:   core.VerdictMissed,
			severity:  core.SeverityCritical,
			failedHop: "event_persisted",
			hops: []core.Hop{
				{
					Name:   "event_persisted",
					Status: core.HopMissing,
					Detail: fmt.Sprintf("no system_events row found for %s within [-1s, +2m]", expectedEvent),
				},
			},
		}
	}

	seCreated := se.CreatedAt
	persistedHop := core.Hop{
		Name:       "event_persisted",
		Status:     core.HopOK,
		ObservedAt: &seCreated,
		RefID:      se.ID,
		Detail:     fmt.Sprintf("event_name=%s", se.EventName),
	}

	if se.PublishedAt != nil {
		pubAt := *se.PublishedAt
		lag := pubAt.Sub(se.CreatedAt)
		lagMs := lag.Milliseconds()
		if lagMs < 0 {
			lagMs = 0
		}

		detail := "delivered"
		if se.WebhookMessageID == nil {
			detail = "native_or_unsubscribed"
		} else {
			detail = fmt.Sprintf("svix_message_id=%s", *se.WebhookMessageID)
		}

		if lag > c.cfg.SLA.MaxDeliveryLag {
			return deliveryOutcome{
				verdict:   core.VerdictLate,
				severity:  core.SeverityWarning,
				failedHop: "webhook_delivered",
				actualAt:  &pubAt,
				lagMs:     &lagMs,
				hops: []core.Hop{
					persistedHop,
					{
						Name:       "webhook_delivered",
						Status:     core.HopLate,
						ObservedAt: &pubAt,
						LagMs:      &lagMs,
						RefID:      se.ID,
						Detail:     fmt.Sprintf("%s; delivery lag %s exceeded SLA %s", detail, lag.Round(time.Second), c.cfg.SLA.MaxDeliveryLag),
					},
				},
			}
		}

		if overshootExceeded {
			return deliveryOutcome{
				verdict:   core.VerdictDrift,
				severity:  core.SeverityWarning,
				failedHop: "alert_evaluated",
				actualAt:  &pubAt,
				lagMs:     &lagMs,
				hops: []core.Hop{
					persistedHop,
					{
						Name:       "webhook_delivered",
						Status:     core.HopOK,
						ObservedAt: &pubAt,
						LagMs:      &lagMs,
						RefID:      se.ID,
						Detail:     detail,
					},
				},
			}
		}

		return deliveryOutcome{
			verdict:  core.VerdictOK,
			severity: core.SeverityInfo,
			actualAt: &pubAt,
			lagMs:    &lagMs,
			hops: []core.Hop{
				persistedHop,
				{
					Name:       "webhook_delivered",
					Status:     core.HopOK,
					ObservedAt: &pubAt,
					LagMs:      &lagMs,
					RefID:      se.ID,
					Detail:     detail,
				},
			},
		}
	}

	// published_at IS NULL
	age := now.Sub(se.CreatedAt)
	if se.FailureCount >= c.cfg.SLA.MaxDeliveryFailures || age > c.cfg.SLA.MaxDeliveryLag {
		reason := ""
		if se.FailureReason != nil {
			reason = *se.FailureReason
		}
		lagMs := age.Milliseconds()
		if lagMs < 0 {
			lagMs = 0
		}
		status := core.HopMissing
		if se.FailureCount > 0 {
			status = core.HopFailed
		}
		return deliveryOutcome{
			verdict:   core.VerdictMissed,
			severity:  core.SeverityCritical,
			failedHop: "webhook_delivered",
			lagMs:     int64Ptr(lagMs),
			hops: []core.Hop{
				persistedHop,
				{
					Name:   "webhook_delivered",
					Status: status,
					LagMs:  int64Ptr(lagMs),
					RefID:  se.ID,
					Detail: fmt.Sprintf("published_at=NULL failure_count=%d failure_reason=%q", se.FailureCount, reason),
				},
			},
		}
	}

	return deliveryOutcome{
		verdict:  core.VerdictOK,
		severity: core.SeverityInfo,
		hops: []core.Hop{
			persistedHop,
			{
				Name:   "webhook_delivered",
				Status: core.HopOK,
				RefID:  se.ID,
				Detail: fmt.Sprintf("published_at=NULL within retry grace (failure_count=%d)", se.FailureCount),
			},
		},
	}
}

func (c *Check) runTrackDelivery(
	ctx context.Context,
	w core.Window,
	now time.Time,
	ws sources.WalletAlertSources,
	extraAlertLogIDs []string,
) ([]core.Evaluation, error) {
	logs, err := ws.ListAlertLogs(ctx, ws.Scope(), w.Start, w.End, extraAlertLogIDs, c.cfg.MaxBatchSize)
	if err != nil {
		return nil, err
	}
	if len(logs) == 0 {
		return nil, nil
	}

	var (
		envs       = make([]sources.TenantEnv, 0, len(logs))
		entityIDs  = make([]string, 0, len(logs))
		eventNames = make([]string, 0, 4)
		eventSet   = make(map[string]struct{}, 4)
		minCreated time.Time
		maxCreated time.Time
	)

	for _, al := range logs {
		envs = append(envs, sources.TenantEnv{TenantID: al.TenantID, EnvironmentID: al.EnvironmentID})
		entityIDs = append(entityIDs, al.EntityID)
		if ev := ExpectedWebhookEvent(al.AlertType, sources.AlertState(al.AlertStatus)); ev != "" {
			if _, ok := eventSet[ev]; !ok {
				eventSet[ev] = struct{}{}
				eventNames = append(eventNames, ev)
			}
		}
		if minCreated.IsZero() || al.CreatedAt.Before(minCreated) {
			minCreated = al.CreatedAt
		}
		if maxCreated.IsZero() || al.CreatedAt.After(maxCreated) {
			maxCreated = al.CreatedAt
		}
	}

	var seIndex map[systemEventKey][]sources.SystemEventRecord
	if len(eventNames) > 0 {
		sysEvents, err := ws.ListSystemEventsForEntities(
			ctx,
			dedupTenantEnvs(envs),
			entityIDs,
			eventNames,
			minCreated.Add(-2*time.Second),
			maxCreated.Add(2*time.Minute),
		)
		if err != nil {
			return nil, err
		}
		seIndex = indexSystemEvents(sysEvents)
	} else {
		seIndex = make(map[systemEventKey][]sources.SystemEventRecord)
	}

	evals := make([]core.Evaluation, 0, len(logs))
	for _, al := range logs {
		fp := deliveryFingerprint(al.TenantID, al.EnvironmentID, al.ID)
		status := sources.AlertState(al.AlertStatus)
		createdAt := al.CreatedAt
		actual := al.ValueAtTime

		var (
			expectedVal       *decimal.Decimal
			driftVal          *decimal.Decimal
			overshootExceeded bool
			alertDetail       = fmt.Sprintf("alert_type=%s alert_status=%s value_at_time=%s", al.AlertType, al.AlertStatus, al.ValueAtTime.String())
		)

		if status != sources.AlertStateOK && al.AlertSettings != nil {
			thr := ThresholdForState(al.AlertSettings, status)
			if thr == nil {
				_, evaluatedThr, ok := EvaluateAlertState(al.AlertSettings, al.ValueAtTime)
				if ok {
					thr = evaluatedThr
				}
			}
			if thr != nil {
				tVal := thr.Threshold
				expectedVal = &tVal
				overshoot := ComputeOvershoot(al.ValueAtTime, thr)
				driftVal = &overshoot
				overshootExceeded = ExceedsOvershootSLA(overshoot, thr, c.cfg.SLA.MaxOvershootCurrency, c.cfg.SLA.MaxOvershootPercent)
				alertDetail = fmt.Sprintf("%s threshold=%s overshoot=%s", alertDetail, tVal.String(), overshoot.String())
			}
		}

		alertHopStatus := core.HopOK
		if overshootExceeded {
			alertHopStatus = core.HopLate
		}
		alertHop := core.Hop{
			Name:       "alert_evaluated",
			Status:     alertHopStatus,
			ObservedAt: &createdAt,
			RefID:      al.ID,
			Detail:     alertDetail,
		}

		expectedEvent := ExpectedWebhookEvent(al.AlertType, status)
		matchedSE := matchClosestSystemEvent(seIndex, al.TenantID, al.EnvironmentID, al.EntityID, expectedEvent, al.CreatedAt)
		outcome := c.evaluateDelivery(matchedSE, expectedEvent, now, overshootExceeded)

		evals = append(evals, core.Evaluation{
			CheckName:     CheckName,
			TenantID:      al.TenantID,
			EnvironmentID: al.EnvironmentID,
			CustomerID:    al.CustomerID,
			EntityType:    "wallet",
			EntityID:      al.EntityID,
			Fingerprint:   fp,
			Verdict:       outcome.verdict,
			Severity:      outcome.severity,
			FailedHop:     outcome.failedHop,
			ExpectedAt:    &createdAt,
			ActualAt:      outcome.actualAt,
			LagMs:         outcome.lagMs,
			ExpectedValue: expectedVal,
			ActualValue:   &actual,
			DriftValue:    driftVal,
			Hops:          append([]core.Hop{alertHop}, outcome.hops...),
			RecordHistory: true,
		})
	}

	return evals, nil
}
