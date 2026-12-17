package models

import "time"

// ===================== Credit Grant Processing =====================

// CreditGrantProcessingWorkflowInput is the input for CreditGrantProcessingWorkflow.
// No fields required — the activity fetches all pending applications across tenants.
type CreditGrantProcessingWorkflowInput struct{}

// CreditGrantProcessingWorkflowResult captures outcome metrics.
type CreditGrantProcessingWorkflowResult struct {
	Processed int `json:"processed"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// ===================== Subscription Auto-Cancellation =====================

// SubscriptionAutoCancellationWorkflowInput is the input for SubscriptionAutoCancellationWorkflow.
type SubscriptionAutoCancellationWorkflowInput struct{}

// SubscriptionAutoCancellationWorkflowResult is returned by the auto-cancellation activity.
// Add fields when you expose real counts from the service.
type SubscriptionAutoCancellationWorkflowResult struct{}

// ===================== Subscription Overdue Invoices =====================

// SubscriptionOverdueInvoicesWorkflowInput is the input for SubscriptionOverdueInvoicesWorkflow.
type SubscriptionOverdueInvoicesWorkflowInput struct{}

// ===================== Wallet Credit Expiry =====================

// WalletCreditExpiryWorkflowInput is the input for WalletCreditExpiryWorkflow.
type WalletCreditExpiryWorkflowInput struct{}

// WalletCreditExpiryWorkflowResult captures outcome metrics.
type WalletCreditExpiryWorkflowResult struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// SubscriptionBillingPeriodsWorkflowInput is the input for SubscriptionBillingPeriodsWorkflow.
type SubscriptionBillingPeriodsWorkflowInput struct{}

// SubscriptionBillingPeriodsWorkflowResult is a placeholder; HTTP cron returns the full DTO to callers.
type SubscriptionBillingPeriodsWorkflowResult struct{}

// SubscriptionRenewalDueAlertsWorkflowInput is the input for SubscriptionRenewalDueAlertsWorkflow.
type SubscriptionRenewalDueAlertsWorkflowInput struct{}

// SubscriptionRenewalDueAlertsWorkflowResult is a placeholder.
type SubscriptionRenewalDueAlertsWorkflowResult struct{}

// SubscriptionTrialEndDueWorkflowInput is the input for SubscriptionTrialEndDueWorkflow.
type SubscriptionTrialEndDueWorkflowInput struct{}

// SubscriptionTrialEndDueWorkflowResult mirrors key counts from ProcessTrialEndDue for schedule runs.
type SubscriptionTrialEndDueWorkflowResult struct {
	TotalSuccess int       `json:"total_success"`
	TotalFailed  int       `json:"total_failed"`
	StartAt      time.Time `json:"start_at"`
}

// ===================== Outbound webhook stale retry =====================

// OutboundWebhookStaleRetryWorkflowInput is the input for OutboundWebhookStaleRetryWorkflow.
type OutboundWebhookStaleRetryWorkflowInput struct{}

// OutboundWebhookStaleRetryWorkflowResult captures bulk retry metrics.
type OutboundWebhookStaleRetryWorkflowResult struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// ===================== Paddle Invoice Pull Sync =====================

// PaddleInvoicePullSyncCronInput is the input for PaddleInvoicePullSyncCronWorkflow.
// No fields required — the activity fetches all qualifying invoices itself.
type PaddleInvoicePullSyncCronInput struct{}

// PaddleInvoicePullSyncCronResult captures fan-out metrics.
type PaddleInvoicePullSyncCronResult struct {
	Total     int `json:"total"`
	Triggered int `json:"triggered"`
	Failed    int `json:"failed"`
}

// ===================== Moyasar AUTH payment refund =====================

// MoyasarReconcilePendingResult captures metrics for the pending-reconciliation pass.
type MoyasarReconcilePendingResult struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
	Errors    int `json:"errors"`
}

// MoyasarVoidOrRefundResult captures metrics for the void/refund pass.
type MoyasarVoidOrRefundResult struct {
	Total    int `json:"total"`
	Voided   int `json:"voided"`
	Refunded int `json:"refunded"`
	Skipped  int `json:"skipped"`
	Errors   int `json:"errors"`
}

// MoyasarAuthPaymentSettlementWorkflowResult is the combined workflow result.
type MoyasarAuthPaymentSettlementWorkflowResult struct {
	Reconcile  MoyasarReconcilePendingResult `json:"reconcile"`
	VoidRefund MoyasarVoidOrRefundResult     `json:"void_refund"`
}

// RazorpayPaymentStatusSyncResult captures metrics for the Razorpay in-flight payment sync.
type RazorpayPaymentStatusSyncResult struct {
	Total   int `json:"total"`
	Settled int `json:"settled"`
	Errors  int `json:"errors"`
}

// ===================== Auto invoice threshold billing =====================

// AutoInvoiceThresholdBillingWorkflowInput is the input for AutoInvoiceThresholdBillingWorkflow.
// No fields required — the activity fetches all qualifying subscriptions itself.
type AutoInvoiceThresholdBillingWorkflowInput struct{}

// AutoInvoiceThresholdBillingWorkflowResult mirrors key counts from ProcessAutoInvoiceThresholdBilling.
type AutoInvoiceThresholdBillingWorkflowResult struct {
	TotalChecked  int `json:"total_checked"`
	TotalInvoiced int `json:"total_invoiced"`
	TotalSkipped  int `json:"total_skipped"`
	TotalFailed   int `json:"total_failed"`
}

// ===================== Checkout Session Expiry =====================

// CheckoutSessionExpiryWorkflowInput is the input for CheckoutSessionExpiryWorkflow.
type CheckoutSessionExpiryWorkflowInput struct{}

// CheckoutSessionExpiryWorkflowResult captures outcome metrics.
type CheckoutSessionExpiryWorkflowResult struct {
	Total     int `json:"total"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// ===================== Self-Billing Hourly =====================

// SelfBillingHourlyWorkflowInput is the input for SelfBillingHourlyWorkflow.
type SelfBillingHourlyWorkflowInput struct{}

// ===================== Usage Checkpoint =====================

// UsageCheckpointWorkflowInput is the input for UsageCheckpointWorkflow.
// All fields are optional: an empty input runs the scheduled hourly job across all enabled environments.
type UsageCheckpointWorkflowInput struct {
	TenantID            string   `json:"tenant_id,omitempty"`
	EnvironmentID       string   `json:"environment_id,omitempty"`
	ExternalCustomerIDs []string `json:"external_customer_ids,omitempty"`
	UncheckpointedLimit int      `json:"uncheckpointed_limit,omitempty"`
}

// UsageCheckpointEnvironment names one tenant environment with usage rollup enabled.
type UsageCheckpointEnvironment struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
}

// UsageCheckpointEnvironmentInput asks to bring one environment's daily totals up to Cutoff.
type UsageCheckpointEnvironmentInput struct {
	TenantID            string    `json:"tenant_id"`
	EnvironmentID       string    `json:"environment_id"`
	ScheduledTime       time.Time `json:"scheduled_time"`
	ExternalCustomerIDs []string  `json:"external_customer_ids,omitempty"`
	UncheckpointedLimit int       `json:"uncheckpointed_limit,omitempty"`
}

// ===================== Billing Instalments Due =====================

// BillingInstalmentsDueWorkflowInput is the input for BillingInstalmentsDueWorkflow.
type BillingInstalmentsDueWorkflowInput struct{}

// ===================== Email Dispatch =====================

// EmailDispatchWorkflowInput is the input for EmailDispatchWorkflow.
type EmailDispatchWorkflowInput struct{}

// EmailDispatchWorkflowResult counts what one dispatch run did.
type EmailDispatchWorkflowResult struct {
	Sent     int `json:"sent"`
	Failed   int `json:"failed"`
	Skipped  int `json:"skipped"`
	Deferred int `json:"deferred"`
}

// ===================== Stale Export Sweep =====================

// StaleExportSweepWorkflowInput is the input for StaleExportSweepWorkflow.
type StaleExportSweepWorkflowInput struct{}
