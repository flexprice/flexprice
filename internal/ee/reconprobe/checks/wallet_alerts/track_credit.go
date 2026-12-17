package wallet_alerts

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/core"
	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/shopspring/decimal"
)

const ancientAlertCutoff = 24 * time.Hour

type breachedWallet struct {
	wallet        sources.WalletRecord
	expectedState sources.AlertState
	threshold     *sources.AlertThreshold
	overshoot     decimal.Decimal
}

type recentAlertWallet struct {
	breached breachedWallet
	latest   sources.AlertLogRecord
}

func (c *Check) runTrackCredit(
	ctx context.Context,
	w core.Window,
	now time.Time,
	ws sources.WalletAlertSources,
	envConfigs []sources.EnvAlertConfig,
	open parsedOpenEntities,
) ([]core.Evaluation, error) {
	envMap := make(map[sources.TenantEnv]sources.EnvAlertConfig, len(envConfigs))
	envs := make([]sources.TenantEnv, 0, len(envConfigs)+len(open.openWallets))
	for _, ec := range envConfigs {
		te := ec.TenantEnv()
		envMap[te] = ec
		envs = append(envs, te)
	}
	for _, ow := range open.openWallets {
		if ws.Scope().AllowsTenant(ow.TenantID) {
			envs = append(envs, sources.TenantEnv{TenantID: ow.TenantID, EnvironmentID: ow.EnvironmentID})
		}
	}
	envs = dedupTenantEnvs(envs)
	if len(envs) == 0 {
		return nil, nil
	}

	wallets, err := ws.ListDebitedWallets(ctx, envs, w.Start, w.End, open.extraWalletIDs, c.cfg.MaxBatchSize)
	if err != nil {
		return nil, err
	}

	var (
		evals       []core.Evaluation
		breached    []breachedWallet
		breachedIDs []string
		seenWallets = make(map[string]struct{}, len(wallets))
	)

	for _, wallet := range wallets {
		seenWallets[wallet.ID] = struct{}{}
		_, wasOpen := open.openWallets[wallet.ID]
		fp := creditBreachFingerprint(wallet.TenantID, wallet.EnvironmentID, wallet.ID)
		ec := envMap[sources.TenantEnv{TenantID: wallet.TenantID, EnvironmentID: wallet.EnvironmentID}]

		effective := ResolveWalletAlertSettings(wallet.AlertSettings, ec.WalletAlert)
		if effective == nil || !IsAlertEnabled(effective) || effective.AlertThresholdType == sources.AlertThresholdTypePercentage {
			if wasOpen {
				evals = append(evals, core.Evaluation{
					CheckName:     CheckName,
					TenantID:      wallet.TenantID,
					EnvironmentID: wallet.EnvironmentID,
					CustomerID:    wallet.CustomerID,
					EntityType:    "wallet",
					EntityID:      wallet.ID,
					Fingerprint:   fp,
					Verdict:       core.VerdictOK,
					Severity:      core.SeverityInfo,
					Currency:      wallet.Currency,
					Hops: []core.Hop{
						{
							Name:       "credit_balance_breached",
							Status:     core.HopSkipped,
							ObservedAt: &now,
							Detail:     "wallet alert disabled or percentage-based; skipping Track A",
						},
					},
					RecordHistory: false,
				})
			}
			continue
		}

		expectedState, matchedThr, ok := EvaluateAlertState(effective, wallet.CreditBalance)
		if !ok {
			if wasOpen {
				evals = append(evals, core.Evaluation{
					CheckName:     CheckName,
					TenantID:      wallet.TenantID,
					EnvironmentID: wallet.EnvironmentID,
					CustomerID:    wallet.CustomerID,
					EntityType:    "wallet",
					EntityID:      wallet.ID,
					Fingerprint:   fp,
					Verdict:       core.VerdictOK,
					Severity:      core.SeverityInfo,
					Currency:      wallet.Currency,
					Hops: []core.Hop{
						{
							Name:       "credit_balance_breached",
							Status:     core.HopSkipped,
							ObservedAt: &now,
							Detail:     "no alert thresholds configured",
						},
					},
					RecordHistory: false,
				})
			}
			continue
		}

		if expectedState == sources.AlertStateOK {
			actual := wallet.CreditBalance
			evals = append(evals, core.Evaluation{
				CheckName:     CheckName,
				TenantID:      wallet.TenantID,
				EnvironmentID: wallet.EnvironmentID,
				CustomerID:    wallet.CustomerID,
				EntityType:    "wallet",
				EntityID:      wallet.ID,
				Fingerprint:   fp,
				Verdict:       core.VerdictOK,
				Severity:      core.SeverityInfo,
				ActualValue:   &actual,
				Currency:      wallet.Currency,
				Hops: []core.Hop{
					{
						Name:       "credit_balance_breached",
						Status:     core.HopOK,
						ObservedAt: &now,
						Detail:     fmt.Sprintf("credit_balance=%s is within threshold", wallet.CreditBalance.String()),
					},
				},
				RecordHistory: false,
			})
			continue
		}

		breached = append(breached, breachedWallet{
			wallet:        wallet,
			expectedState: expectedState,
			threshold:     matchedThr,
			overshoot:     ComputeOvershoot(wallet.CreditBalance, matchedThr),
		})
		breachedIDs = append(breachedIDs, wallet.ID)
	}

	// Auto-resolve any previously open Track A wallet that is no longer active/published.
	for id, ow := range open.openWallets {
		if _, ok := seenWallets[id]; ok {
			continue
		}
		if !ws.Scope().AllowsTenant(ow.TenantID) {
			continue
		}
		evals = append(evals, core.Evaluation{
			CheckName:     CheckName,
			TenantID:      ow.TenantID,
			EnvironmentID: ow.EnvironmentID,
			CustomerID:    ow.CustomerID,
			EntityType:    "wallet",
			EntityID:      ow.WalletID,
			Fingerprint:   ow.Fingerprint,
			Verdict:       core.VerdictOK,
			Severity:      core.SeverityInfo,
			Hops: []core.Hop{
				{
					Name:       "credit_balance_breached",
					Status:     core.HopSkipped,
					ObservedAt: &now,
					Detail:     "wallet is no longer active/published",
				},
			},
			RecordHistory: false,
		})
	}

	if len(breached) == 0 {
		return evals, nil
	}

	latestLogs, err := ws.GetLatestAlertLogs(ctx, envs, breachedIDs, alertTypeLowCreditBalance)
	if err != nil {
		return nil, err
	}

	var (
		recentAlerts []recentAlertWallet
		recentIDs    []string
		recentEnvs   []sources.TenantEnv
		minCreated   time.Time
		maxCreated   time.Time
		cutoff       = w.End.Add(-ancientAlertCutoff)
	)

	for _, bw := range breached {
		wallet := bw.wallet
		fp := creditBreachFingerprint(wallet.TenantID, wallet.EnvironmentID, wallet.ID)
		expected := bw.threshold.Threshold
		actual := wallet.CreditBalance
		overshoot := bw.overshoot

		breachHop := core.Hop{
			Name:       "credit_balance_breached",
			Status:     core.HopOK,
			ObservedAt: wallet.LastDebitAt,
			Detail:     fmt.Sprintf("credit_balance=%s expected_state=%s threshold=%s", wallet.CreditBalance.String(), bw.expectedState, expected.String()),
		}
		if breachHop.ObservedAt == nil {
			u := wallet.UpdatedAt
			breachHop.ObservedAt = &u
		}

		latest, hasLatest := latestLogs[wallet.ID]
		if !hasLatest || AlertStateRank(sources.AlertState(latest.AlertStatus)) < AlertStateRank(bw.expectedState) {
			sev := core.SeverityWarning
			if wallet.CreditBalance.LessThanOrEqual(decimal.Zero) {
				sev = core.SeverityCritical
			}
			alertHop := core.Hop{
				Name:   "alert_evaluated",
				Status: core.HopMissing,
				Detail: fmt.Sprintf("no %s alert_logs row found for expected state %s", alertTypeLowCreditBalance, bw.expectedState),
			}
			if hasLatest {
				t := latest.CreatedAt
				alertHop.Status = core.HopFailed
				alertHop.ObservedAt = &t
				alertHop.RefID = latest.ID
				alertHop.Detail = fmt.Sprintf("latest alert_status=%s is below expected=%s", latest.AlertStatus, bw.expectedState)
			}

			evals = append(evals, core.Evaluation{
				CheckName:     CheckName,
				TenantID:      wallet.TenantID,
				EnvironmentID: wallet.EnvironmentID,
				CustomerID:    wallet.CustomerID,
				EntityType:    "wallet",
				EntityID:      wallet.ID,
				Fingerprint:   fp,
				Verdict:       core.VerdictMissed,
				Severity:      sev,
				FailedHop:     "alert_evaluated",
				ExpectedValue: &expected,
				ActualValue:   &actual,
				DriftValue:    &overshoot,
				Currency:      wallet.Currency,
				Hops:          []core.Hop{breachHop, alertHop},
				RecordHistory: false,
			})
			continue
		}

		ow, hasOpen := open.openWallets[wallet.ID]
		hasOpenDeliveryFailure := hasOpen && (ow.FailedHop == "webhook_delivered" || ow.FailedHop == "event_persisted")
		if latest.CreatedAt.Before(cutoff) && !hasOpenDeliveryFailure {
			t := latest.CreatedAt
			evals = append(evals, core.Evaluation{
				CheckName:     CheckName,
				TenantID:      wallet.TenantID,
				EnvironmentID: wallet.EnvironmentID,
				CustomerID:    wallet.CustomerID,
				EntityType:    "wallet",
				EntityID:      wallet.ID,
				Fingerprint:   fp,
				Verdict:       core.VerdictOK,
				Severity:      core.SeverityInfo,
				ExpectedValue: &expected,
				ActualValue:   &actual,
				DriftValue:    &overshoot,
				Currency:      wallet.Currency,
				Hops: []core.Hop{
					breachHop,
					{
						Name:       "alert_evaluated",
						Status:     core.HopOK,
						ObservedAt: &t,
						RefID:      latest.ID,
						Detail:     fmt.Sprintf("already in state=%s (created before 24h webhook audit cutoff)", latest.AlertStatus),
					},
				},
				RecordHistory: false,
			})
			continue
		}

		recentAlerts = append(recentAlerts, recentAlertWallet{breached: bw, latest: latest})
		recentIDs = append(recentIDs, wallet.ID)
		recentEnvs = append(recentEnvs, sources.TenantEnv{TenantID: wallet.TenantID, EnvironmentID: wallet.EnvironmentID})
		if minCreated.IsZero() || latest.CreatedAt.Before(minCreated) {
			minCreated = latest.CreatedAt
		}
		if maxCreated.IsZero() || latest.CreatedAt.After(maxCreated) {
			maxCreated = latest.CreatedAt
		}
	}

	if len(recentAlerts) == 0 {
		return evals, nil
	}

	sysEvents, err := ws.ListSystemEventsForEntities(
		ctx,
		dedupTenantEnvs(recentEnvs),
		recentIDs,
		[]string{eventCreditBalanceDropped, eventCreditBalanceRecovered},
		minCreated.Add(-2*time.Second),
		maxCreated.Add(2*time.Minute),
	)
	if err != nil {
		return nil, err
	}
	seIndex := indexSystemEvents(sysEvents)

	for _, ra := range recentAlerts {
		bw := ra.breached
		wallet := bw.wallet
		latest := ra.latest
		fp := creditBreachFingerprint(wallet.TenantID, wallet.EnvironmentID, wallet.ID)
		expected := bw.threshold.Threshold
		actual := wallet.CreditBalance
		overshoot := bw.overshoot
		latestAt := latest.CreatedAt

		breachHop := core.Hop{
			Name:       "credit_balance_breached",
			Status:     core.HopOK,
			ObservedAt: wallet.LastDebitAt,
			Detail:     fmt.Sprintf("credit_balance=%s expected_state=%s threshold=%s", wallet.CreditBalance.String(), bw.expectedState, expected.String()),
		}
		if breachHop.ObservedAt == nil {
			u := wallet.UpdatedAt
			breachHop.ObservedAt = &u
		}
		alertHop := core.Hop{
			Name:       "alert_evaluated",
			Status:     core.HopOK,
			ObservedAt: &latestAt,
			RefID:      latest.ID,
			Detail:     fmt.Sprintf("alert_status=%s value_at_time=%s", latest.AlertStatus, latest.ValueAtTime.String()),
		}

		expectedEvent := ExpectedWebhookEvent(alertTypeLowCreditBalance, sources.AlertState(latest.AlertStatus))
		matchedSE := matchClosestSystemEvent(seIndex, nil, wallet.TenantID, wallet.EnvironmentID, wallet.ID, expectedEvent, latest.CreatedAt)

		deliveryRes := c.evaluateDelivery(matchedSE, expectedEvent, now, false)
		hops := append([]core.Hop{breachHop, alertHop}, deliveryRes.hops...)

		evals = append(evals, core.Evaluation{
			CheckName:     CheckName,
			TenantID:      wallet.TenantID,
			EnvironmentID: wallet.EnvironmentID,
			CustomerID:    wallet.CustomerID,
			EntityType:    "wallet",
			EntityID:      wallet.ID,
			Fingerprint:   fp,
			Verdict:       deliveryRes.verdict,
			Severity:      deliveryRes.severity,
			FailedHop:     deliveryRes.failedHop,
			ExpectedAt:    &latestAt,
			ActualAt:      deliveryRes.actualAt,
			LagMs:         deliveryRes.lagMs,
			ExpectedValue: &expected,
			ActualValue:   &actual,
			DriftValue:    &overshoot,
			Currency:      wallet.Currency,
			Hops:          hops,
			RecordHistory: false,
		})
	}

	return evals, nil
}
