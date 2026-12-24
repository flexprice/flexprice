package models

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// ===================== MarketplaceUsageSnapshot (Cron A, every 6h) =====================

// MarketplaceUsageSnapshotWorkflowInput is the input for the snapshot cron. It is empty: the
// reporting window is derived inside the workflow from the run's scheduled time.
type MarketplaceUsageSnapshotWorkflowInput struct{}

// MarketplaceUsageSnapshotActivityInput carries the reporting window computed by the workflow.
type MarketplaceUsageSnapshotActivityInput struct {
	ScheduledTime time.Time `json:"scheduled_time,omitempty"`
	PeriodStart   time.Time `json:"period_start"`
	PeriodEnd     time.Time `json:"period_end"`
}

// MarketplaceUsageSnapshotWorkflowResult captures outcome metrics. Total counts distinct
// subscriptions walked; Succeeded counts those that now have a usage record for the window (whether
// this run wrote it or found one already there); Failed counts those that could not be snapshotted.
// The window is echoed back so a run's output is self-describing in the Temporal UI without having
// to cross-reference the schedule's fire time.
//
// Counts only, no id lists: a run walks every marketplace subscription in the deployment, so naming
// them would write an unbounded list into Temporal's workflow history. The per-subscription detail
// lives in the logs, keyed by subscription_id.
type MarketplaceUsageSnapshotWorkflowResult struct {
	Total       int       `json:"total"`
	Succeeded   int       `json:"succeeded"`
	Failed      int       `json:"failed"`
	PeriodStart time.Time `json:"period_start"`
	PeriodEnd   time.Time `json:"period_end"`
}

// MarketplaceUsageReportWorkflowInput is the input for MarketplaceUsageReportWorkflow. It is
// empty; the activity reads all unsynced usage records itself.
type MarketplaceUsageReportWorkflowInput struct{}

// MarketplaceUsageReportWorkflowResult captures outcome metrics. Total counts records that reached
// at least one relevant connection this run; Succeeded counts those now fully synced to every
// relevant marketplace; Failed counts those still awaiting at least one. Skipped counts sync entries
// resolved without anything being posted (today only Azure's zero-quantity case), which would
// otherwise be indistinguishable from a real acceptance in Succeeded.
//
// Counts only, never ids: a run covers every record across every tenant, so any id list here would be
// unbounded in Temporal's workflow history. Every id is already on the per-record log lines, which is
// where debugging starts.
type MarketplaceUsageReportWorkflowResult struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

// ===================== MarketplaceSubscriptionFinalUsageFlush (triggered by CancelSubscription) =====================

// MarketplaceSubscriptionFinalUsageFlushWorkflowInput is the input for the cancellation flush.
//
// CancelAt must be the marketplace's own cancellation instant, which the tenant supplies on the
// cancellation request. It is not the time Flexprice processed that request: that is always later,
// and reporting against it would put the final usage after the cancellation the provider recorded.
//
// TenantID and EnvironmentID are stamped on from the triggering context when the workflow starts.
// They are required, not informational: the activity scopes every query by them, and workflow
// tracking reads them from this struct.
type MarketplaceSubscriptionFinalUsageFlushWorkflowInput struct {
	SubscriptionID string    `json:"subscription_id"`
	CancelAt       time.Time `json:"cancel_at"`
	TenantID       string    `json:"tenant_id"`
	EnvironmentID  string    `json:"environment_id"`
}

// MarketplaceSubscriptionFinalUsageFlushActivityInput mirrors the workflow input; kept as a separate type so
// the activity signature doesn't change if the workflow input grows fields the activity doesn't need.
type MarketplaceSubscriptionFinalUsageFlushActivityInput struct {
	AllowDelay     bool      `json:"allow_delay,omitempty"`
	SubscriptionID string    `json:"subscription_id"`
	CancelAt       time.Time `json:"cancel_at"`
	TenantID       string    `json:"tenant_id"`
	EnvironmentID  string    `json:"environment_id"`
}

// MarketplaceSubscriptionFinalUsageFlushWorkflowResult captures what one flush did.
type MarketplaceSubscriptionFinalUsageFlushWorkflowResult struct {
	// Only returned by the initial activity before any usage has been read or sent.
	DeferUntil     *time.Time `json:"defer_until,omitempty"`
	SubscriptionID string     `json:"subscription_id"`

	// The final usage record covering the span up to cancellation, whether this run created it or
	// found one an earlier attempt had already written. PeriodEnd is the true cancellation instant;
	// the reporting margin is applied only to the value sent to the providers. All three are empty
	// when no such record was needed, which is what a backdated cancellation looks like.
	PeriodStart   time.Time `json:"period_start,omitempty"`
	PeriodEnd     time.Time `json:"period_end,omitempty"`
	FinalRecordID string    `json:"final_record_id,omitempty"`

	// Every record this run reported, the backlog and the final one alike, counted by outcome. A
	// record is succeeded once every marketplace mapped to it has accepted or skipped it and at least
	// one accepted; skipped when they all skipped; failed while any is still outstanding. Counted
	// rather than named: a cancellation can carry a full day of backlog behind it.
	RecordsSucceeded int `json:"records_succeeded"`
	RecordsFailed    int `json:"records_failed"`
	RecordsSkipped   int `json:"records_skipped"`

	// What the outcome webhook reports: the subscription's agreement on each marketplace and every
	// billable record still unreported when the run ended. Each attempt lists only rows still
	// unsynced, so after the last attempt FailedUsageRecords is what the flush could not report.
	Agreements         []MarketplaceFlushAgreement          `json:"agreements,omitempty"`
	FailedUsageRecords []*webhookDto.MarketplaceUsageRecord `json:"failed_usage_records,omitempty"`
}

// MarketplaceFlushAgreement identifies the subscription's agreement on one marketplace connection.
// ConnectionID is empty when the mapping exists but its connection could not be loaded.
type MarketplaceFlushAgreement struct {
	Marketplace  types.SecretProvider `json:"marketplace,omitempty"`
	ConnectionID string               `json:"connection_id,omitempty"`
	AgreementID  string               `json:"agreement_id,omitempty"`
}

// MarketplaceFlushWebhookInput is the flush's final outcome, after every retry. Result is the last
// attempt's. FailureReason and ProviderErrorCode describe a failed attempt.
type MarketplaceFlushWebhookInput struct {
	TenantID          string                                               `json:"tenant_id"`
	EnvironmentID     string                                               `json:"environment_id"`
	SubscriptionID    string                                               `json:"subscription_id"`
	CancelAt          time.Time                                            `json:"cancel_at"`
	WorkflowRunID     string                                               `json:"workflow_run_id,omitempty"`
	Result            MarketplaceSubscriptionFinalUsageFlushWorkflowResult `json:"result"`
	FailureReason     types.MarketplaceFailureReason                       `json:"failure_reason,omitempty"`
	ProviderErrorCode string                                               `json:"provider_error_code,omitempty"`
}
