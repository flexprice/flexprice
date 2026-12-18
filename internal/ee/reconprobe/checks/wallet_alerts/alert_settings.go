package wallet_alerts

import (
	"fmt"
	"math"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/sources"
	"github.com/shopspring/decimal"
)

const (
	alertTypeLowCreditBalance  = "low_credit_balance"
	alertTypeLowOngoingBalance = "low_ongoing_balance"

	eventCreditBalanceDropped    = "wallet.credit_balance.dropped"
	eventCreditBalanceRecovered  = "wallet.credit_balance.recovered"
	eventOngoingBalanceDropped   = "wallet.ongoing_balance.dropped"
	eventOngoingBalanceRecovered = "wallet.ongoing_balance.recovered"

	defaultScheduleDelay = 330 * time.Second // 5m30s matching UsageAlertWorkflow deployment default
)

// EvaluateAlertState matches Flexprice's internal/types/alert.go:(*AlertSettings).AlertState
// verbatim: determines condition from the first non-nil of Critical, Warning, Info, and
// applies inclusive comparisons (>= for above, <= for below) in order critical > warning > info > ok.
func EvaluateAlertState(settings *sources.AlertSettings, value decimal.Decimal) (sources.AlertState, *sources.AlertThreshold, bool) {
	if settings == nil {
		return "", nil, false
	}

	var condition sources.AlertCondition
	switch {
	case settings.Critical != nil:
		condition = settings.Critical.Condition
	case settings.Warning != nil:
		condition = settings.Warning.Condition
	case settings.Info != nil:
		condition = settings.Info.Condition
	default:
		return "", nil, false
	}

	switch condition {
	case sources.AlertConditionAbove:
		if settings.Critical != nil && value.GreaterThanOrEqual(settings.Critical.Threshold) {
			return sources.AlertStateInAlarm, settings.Critical, true
		}
		if settings.Warning != nil && value.GreaterThanOrEqual(settings.Warning.Threshold) {
			return sources.AlertStateWarning, settings.Warning, true
		}
		if settings.Info != nil && value.GreaterThanOrEqual(settings.Info.Threshold) {
			return sources.AlertStateInfo, settings.Info, true
		}
		return sources.AlertStateOK, nil, true

	case sources.AlertConditionBelow:
		if settings.Critical != nil && value.LessThanOrEqual(settings.Critical.Threshold) {
			return sources.AlertStateInAlarm, settings.Critical, true
		}
		if settings.Warning != nil && value.LessThanOrEqual(settings.Warning.Threshold) {
			return sources.AlertStateWarning, settings.Warning, true
		}
		if settings.Info != nil && value.LessThanOrEqual(settings.Info.Threshold) {
			return sources.AlertStateInfo, settings.Info, true
		}
		return sources.AlertStateOK, nil, true
	}

	return "", nil, false
}

// ResolveWalletAlertSettings returns wallet-level AlertSettings if non-nil,
// otherwise falling back to environment-level AlertSettings.
func ResolveWalletAlertSettings(wallet *sources.AlertSettings, env *sources.AlertSettings) *sources.AlertSettings {
	if wallet != nil {
		return wallet
	}
	return env
}

// IsAlertEnabled reports whether s explicitly enables alerting.
func IsAlertEnabled(s *sources.AlertSettings) bool {
	return s != nil && s.AlertEnabled != nil && *s.AlertEnabled
}

// AlertStateRank orders alert states from lowest to highest severity.
func AlertStateRank(s sources.AlertState) int {
	switch s {
	case sources.AlertStateInfo:
		return 1
	case sources.AlertStateWarning:
		return 2
	case sources.AlertStateInAlarm:
		return 3
	default:
		return 0
	}
}

// ExpectedWebhookEvent mirrors internal/ee/service/alertlogs.go:alertWebhookMapping.
func ExpectedWebhookEvent(alertType string, status sources.AlertState) string {
	switch alertType {
	case alertTypeLowOngoingBalance:
		if status == sources.AlertStateOK {
			return eventOngoingBalanceRecovered
		}
		return eventOngoingBalanceDropped
	case alertTypeLowCreditBalance:
		if status == sources.AlertStateOK {
			return eventCreditBalanceRecovered
		}
		return eventCreditBalanceDropped
	default:
		return ""
	}
}

// ThresholdForState returns the configured threshold matching a recorded AlertState.
func ThresholdForState(settings *sources.AlertSettings, status sources.AlertState) *sources.AlertThreshold {
	if settings == nil {
		return nil
	}
	switch status {
	case sources.AlertStateInAlarm:
		return settings.Critical
	case sources.AlertStateWarning:
		return settings.Warning
	case sources.AlertStateInfo:
		return settings.Info
	default:
		return nil
	}
}

// Breaches reports whether value trips thr.
func Breaches(value decimal.Decimal, thr *sources.AlertThreshold) bool {
	if thr == nil {
		return false
	}
	switch thr.Condition {
	case sources.AlertConditionBelow:
		return value.LessThanOrEqual(thr.Threshold)
	case sources.AlertConditionAbove:
		return value.GreaterThanOrEqual(thr.Threshold)
	default:
		return false
	}
}

// ComputeOvershoot returns how far value breached thr (clamped to >= 0).
func ComputeOvershoot(value decimal.Decimal, thr *sources.AlertThreshold) decimal.Decimal {
	if thr == nil {
		return decimal.Zero
	}
	var diff decimal.Decimal
	switch thr.Condition {
	case sources.AlertConditionBelow:
		diff = thr.Threshold.Sub(value)
	case sources.AlertConditionAbove:
		diff = value.Sub(thr.Threshold)
	default:
		return decimal.Zero
	}
	if diff.IsNegative() {
		return decimal.Zero
	}
	return diff
}

// ExceedsOvershootSLA reports whether overshoot breaches either the absolute
// currency threshold or the percentage threshold relative to |thr.Threshold|.
func ExceedsOvershootSLA(overshoot decimal.Decimal, thr *sources.AlertThreshold, maxCurr, maxPct float64) bool {
	if thr == nil || overshoot.LessThanOrEqual(decimal.Zero) {
		return false
	}
	if maxCurr > 0 && !math.IsNaN(maxCurr) && !math.IsInf(maxCurr, 0) && overshoot.GreaterThan(decimal.NewFromFloat(maxCurr)) {
		return true
	}
	if maxPct > 0 && !math.IsNaN(maxPct) && !math.IsInf(maxPct, 0) && !thr.Threshold.IsZero() {
		pct := overshoot.Div(thr.Threshold.Abs()).Mul(decimal.NewFromInt(100))
		if pct.GreaterThan(decimal.NewFromFloat(maxPct)) {
			return true
		}
	}
	return false
}

// WorkflowID returns the deterministic Temporal WorkflowId for UsageAlertWorkflow.
func WorkflowID(tenantID, envID, customerID string) string {
	return fmt.Sprintf("wf_UsageAlertWorkflow_%s_%s_%s", tenantID, envID, customerID)
}

func envScheduleDelay(cfg *sources.EnvAlertConfig) time.Duration {
	if cfg != nil && cfg.UsageAlert != nil && cfg.UsageAlert.ScheduleDelaySeconds > 0 {
		return time.Duration(cfg.UsageAlert.ScheduleDelaySeconds) * time.Second
	}
	return defaultScheduleDelay
}

func creditBreachFingerprint(tenantID, envID, walletID string) string {
	return fmt.Sprintf("%s:credit_breach:%s:%s:%s", CheckName, tenantID, envID, walletID)
}

func usageWorkflowFingerprint(tenantID, envID, customerID string) string {
	return fmt.Sprintf("%s:usage_wf:%s:%s:%s", CheckName, tenantID, envID, customerID)
}

func deliveryFingerprint(tenantID, envID, alertLogID string) string {
	return fmt.Sprintf("%s:delivery:%s:%s:%s", CheckName, tenantID, envID, alertLogID)
}
