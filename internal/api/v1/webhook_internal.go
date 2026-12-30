package v1

import (
	apidto "github.com/flexprice/flexprice/internal/api/dto"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// Doc-only webhook event stubs for OpenAPI / SDK generation. These handlers are not registered on the router.
// Payload types live in internal/webhook/dto (package webhookDto).
//
// Anchor webhookDto types so swag can resolve @Success references in this file.
var _ = []any{
	(*apidto.RetryOutboundWebhookRequest)(nil),
	(*apidto.RetryOutboundWebhookResponse)(nil),
	(*webhookDto.InvoiceWebhookPayload)(nil),
	(*webhookDto.CommunicationWebhookPayload)(nil),
	(*webhookDto.InvoiceSyncWebhookPayload)(nil),
	(*webhookDto.SubscriptionWebhookPayload)(nil),
	(*webhookDto.SubscriptionPhaseWebhookPayload)(nil),
	(*webhookDto.CustomerWebhookPayload)(nil),
	(*webhookDto.PaymentWebhookPayload)(nil),
	(*webhookDto.FeatureWebhookPayload)(nil),
	(*webhookDto.AlertWebhookPayload)(nil),
	(*webhookDto.SpendAlertEvent)(nil),
	(*webhookDto.EntitlementWebhookPayload)(nil),
	(*webhookDto.CommitmentWebhookPayload)(nil),
	(*webhookDto.WorkflowRunWebhookPayload)(nil),
	(*webhookDto.WalletWebhookPayload)(nil),
	(*webhookDto.TransactionWebhookPayload)(nil),
	(*webhookDto.TransactionUpdatedWebhookPayload)(nil),
	(*webhookDto.CreditNoteWebhookPayload)(nil),
	(*webhookDto.RefundWebhookPayload)(nil),
	(*webhookDto.CheckoutSessionWebhookPayload)(nil),
	(*webhookDto.RejectedEventWebhookPayload)(nil),
}

// WebhookEventInvoiceCreateDrafted godoc
// @Summary invoice.create.drafted
// @Description Fired when a new invoice is created in draft state. `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.create.drafted [post]
func WebhookEventInvoiceCreateDrafted() {}

// WebhookEventInvoiceUpdateFinalized godoc
// @Summary invoice.update.finalized
// @Description Fired when an invoice is finalized and locked for payment. `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.update.finalized [post]
func WebhookEventInvoiceUpdateFinalized() {}

// WebhookEventInvoiceUpdateVoided godoc
// @Summary invoice.update.voided
// @Description Fired when an invoice is voided (e.g. order cancelled or duplicate). `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.update.voided [post]
func WebhookEventInvoiceUpdateVoided() {}

// WebhookEventInvoiceUpdatePayment godoc
// @Summary invoice.update.payment
// @Description Fired when an invoice payment status changes. `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.update.payment [post]
func WebhookEventInvoiceUpdatePayment() {}

// WebhookEventInvoiceUpdate godoc
// @Summary invoice.update
// @Description Fired when an invoice is updated. `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.update [post]
func WebhookEventInvoiceUpdate() {}

// WebhookEventInvoicePaymentOverdue godoc
// @Summary invoice.payment.overdue
// @Description Fired when an invoice payment is overdue past the due date. `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.payment.overdue [post]
func WebhookEventInvoicePaymentOverdue() {}

// WebhookEventInvoiceOverdue godoc
// @Summary invoice.overdue
// @Description Fired once per invoice, within about 15 minutes of it going past its due date while finalized and unpaid. Unlike `invoice.payment.overdue`, it is not repeated when the invoice is read. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.overdue [post]
func WebhookEventInvoiceOverdue() {}

// WebhookEventInvoicePaymentFailed godoc
// @Summary invoice.payment.failed
// @Description Fired when a payment of an invoice does not succeed. `reason` is `payment_method_unavailable`, `provider_error` or `declined`; `is_auto_charge_attempt` is true when Flexprice charged the saved payment method. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoicePaymentFailedWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.payment.failed [post]
func WebhookEventInvoicePaymentFailed() {}

// WebhookEventInvoiceSyncSuccess godoc
// @Summary invoice.sync.success
// @Description Fired once per provider when an invoice is synced to that provider.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceSyncWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.sync.success [post]
func WebhookEventInvoiceSyncSuccess() {}

// WebhookEventInvoiceSyncFailed godoc
// @Summary invoice.sync.failed
// @Description Fired once per provider when an invoice sync fails after its last retry.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.InvoiceSyncWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.sync.failed [post]
func WebhookEventInvoiceSyncFailed() {}

// WebhookEventInvoiceCommunicationTriggered godoc
// @Summary invoice.communication.triggered
// @Description Fired when an invoice communication (e.g. email notification) is triggered. `invoice.line_items` omits line items with neither an amount nor a quantity (period fan-out emits one per window whether or not usage landed in it). `invoice.subscription` leaves out its line items and its plan's prices; fetch them with GET /subscriptions/{id} and GET /prices/{id}. Doc-only for parsing.
// @Tags Invoice
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CommunicationWebhookPayload "Webhook payload"
// @Router /webhook-events/invoice.communication.triggered [post]
func WebhookEventInvoiceCommunicationTriggered() {}

// WebhookEventSubscriptionCreated godoc
// @Summary subscription.created
// @Description Fired when a new subscription is created. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.created [post]
func WebhookEventSubscriptionCreated() {}

// WebhookEventSubscriptionDraftCreated godoc
// @Summary subscription.draft.created
// @Description Fired when a new draft subscription is created (not yet activated). Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.draft.created [post]
func WebhookEventSubscriptionDraftCreated() {}

// WebhookEventSubscriptionActivated godoc
// @Summary subscription.activated
// @Description Fired when a draft subscription is activated. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.activated [post]
func WebhookEventSubscriptionActivated() {}

// WebhookEventSubscriptionUpdated godoc
// @Summary subscription.updated
// @Description Fired when a subscription is updated (e.g. quantity, billing anchor, or metadata changes). Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.updated [post]
func WebhookEventSubscriptionUpdated() {}

// WebhookEventSubscriptionPaused godoc
// @Summary subscription.paused
// @Description Fired when a subscription is paused. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.paused [post]
func WebhookEventSubscriptionPaused() {}

// WebhookEventSubscriptionCancelled godoc
// @Summary subscription.cancelled
// @Description Fired when a subscription is cancelled (immediately or end-of-period). Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.cancelled [post]
func WebhookEventSubscriptionCancelled() {}

// WebhookEventSubscriptionPlanChanged godoc
// @Summary subscription.plan_changed
// @Description Fired when a subscription plan changes in place (id/anchor preserved; not cancelled+created). Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.plan_changed [post]
func WebhookEventSubscriptionPlanChanged() {}

// WebhookEventSubscriptionResumed godoc
// @Summary subscription.resumed
// @Description Fired when a paused subscription is resumed. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.resumed [post]
func WebhookEventSubscriptionResumed() {}

// WebhookEventSubscriptionRenewalDue godoc
// @Summary subscription.renewal.due
// @Description Fired when a subscription renewal is upcoming (cron-driven). Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.renewal.due [post]
func WebhookEventSubscriptionRenewalDue() {}

// WebhookEventSubscriptionSpendThresholdReached godoc
// @Summary subscription.spend.threshold_reached
// @Description Fired when a subscription's total metered spend crosses an alert threshold (critical, warning, or info) for the current billing period. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SpendAlertEvent "Webhook payload"
// @Router /webhook-events/subscription.spend.threshold_reached [post]
func WebhookEventSubscriptionSpendThresholdReached() {}

// WebhookEventSubscriptionSpendThresholdRecovered godoc
// @Summary subscription.spend.threshold_recovered
// @Description Fired when a subscription's total metered spend falls back below all configured alert thresholds for the current billing period. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SpendAlertEvent "Webhook payload"
// @Router /webhook-events/subscription.spend.threshold_recovered [post]
func WebhookEventSubscriptionSpendThresholdRecovered() {}

// WebhookEventSubscriptionLineItemSpendThresholdReached godoc
// @Summary subscription.line_item_spend.threshold_reached
// @Description Fired when a subscription line item's metered spend crosses an alert threshold (critical, warning, or info) for the current billing period. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SpendAlertEvent "Webhook payload"
// @Router /webhook-events/subscription.line_item_spend.threshold_reached [post]
func WebhookEventSubscriptionLineItemSpendThresholdReached() {}

// WebhookEventSubscriptionLineItemSpendThresholdRecovered godoc
// @Summary subscription.line_item_spend.threshold_recovered
// @Description Fired when a subscription line item's metered spend falls back below all configured alert thresholds for the current billing period. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SpendAlertEvent "Webhook payload"
// @Router /webhook-events/subscription.line_item_spend.threshold_recovered [post]
func WebhookEventSubscriptionLineItemSpendThresholdRecovered() {}

// WebhookEventSubscriptionGroupSpendThresholdReached godoc
// @Summary subscription.group_spend.threshold_reached
// @Description Fired when a feature group's total metered spend on a subscription crosses an alert threshold (critical, warning, or info) for the current billing period. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SpendAlertEvent "Webhook payload"
// @Router /webhook-events/subscription.group_spend.threshold_reached [post]
func WebhookEventSubscriptionGroupSpendThresholdReached() {}

// WebhookEventSubscriptionGroupSpendThresholdRecovered godoc
// @Summary subscription.group_spend.threshold_recovered
// @Description Fired when a feature group's total metered spend on a subscription falls back below all configured alert thresholds for the current billing period. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SpendAlertEvent "Webhook payload"
// @Router /webhook-events/subscription.group_spend.threshold_recovered [post]
func WebhookEventSubscriptionGroupSpendThresholdRecovered() {}

// WebhookEventSubscriptionPhaseCreated godoc
// @Summary subscription.phase.created
// @Description Fired when a new subscription phase is created. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionPhaseWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.phase.created [post]
func WebhookEventSubscriptionPhaseCreated() {}

// WebhookEventSubscriptionPhaseUpdated godoc
// @Summary subscription.phase.updated
// @Description Fired when a subscription phase is updated. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionPhaseWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.phase.updated [post]
func WebhookEventSubscriptionPhaseUpdated() {}

// WebhookEventSubscriptionPhaseDeleted godoc
// @Summary subscription.phase.deleted
// @Description Fired when a subscription phase is deleted. Doc-only for parsing.
// @Tags Subscription
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.SubscriptionPhaseWebhookPayload "Webhook payload"
// @Router /webhook-events/subscription.phase.deleted [post]
func WebhookEventSubscriptionPhaseDeleted() {}

// WebhookEventCustomerCreated godoc
// @Summary customer.created
// @Description Fired when a new customer is created. Doc-only for parsing.
// @Tags Customer
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CustomerWebhookPayload "Webhook payload"
// @Router /webhook-events/customer.created [post]
func WebhookEventCustomerCreated() {}

// WebhookEventCustomerUpdated godoc
// @Summary customer.updated
// @Description Fired when a customer is updated. Doc-only for parsing.
// @Tags Customer
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CustomerWebhookPayload "Webhook payload"
// @Router /webhook-events/customer.updated [post]
func WebhookEventCustomerUpdated() {}

// WebhookEventCustomerDeleted godoc
// @Summary customer.deleted
// @Description Fired when a customer is deleted. Doc-only for parsing.
// @Tags Customer
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CustomerWebhookPayload "Webhook payload"
// @Router /webhook-events/customer.deleted [post]
func WebhookEventCustomerDeleted() {}

// WebhookEventPaymentCreated godoc
// @Summary payment.created
// @Description Fired when a new payment is created. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.created [post]
func WebhookEventPaymentCreated() {}

// WebhookEventPaymentUpdated godoc
// @Summary payment.updated
// @Description Fired when a payment is updated. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.updated [post]
func WebhookEventPaymentUpdated() {}

// WebhookEventPaymentSuccess godoc
// @Summary payment.success
// @Description Fired when a payment succeeds. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.success [post]
func WebhookEventPaymentSuccess() {}

// WebhookEventPaymentFailed godoc
// @Summary payment.failed
// @Description Fired when a payment fails. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.failed [post]
func WebhookEventPaymentFailed() {}

// WebhookEventPaymentAttemptFailed godoc
// @Summary payment.attempt.failed
// @Description Fired when one charge attempt is declined and the payment stays open for retry. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentAttemptWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.attempt.failed [post]
func WebhookEventPaymentAttemptFailed() {}

// WebhookEventPaymentAttemptSucceeded godoc
// @Summary payment.attempt.succeeded
// @Description Fired when one charge attempt succeeds. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentAttemptWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.attempt.succeeded [post]
func WebhookEventPaymentAttemptSucceeded() {}

// WebhookEventPaymentPending godoc
// @Summary payment.pending
// @Description Fired when a payment is pending processing. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.PaymentWebhookPayload "Webhook payload"
// @Router /webhook-events/payment.pending [post]
func WebhookEventPaymentPending() {}

// WebhookEventFeatureCreated godoc
// @Summary feature.created
// @Description Fired when a new feature is created. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.FeatureWebhookPayload "Webhook payload"
// @Router /webhook-events/feature.created [post]
func WebhookEventFeatureCreated() {}

// WebhookEventFeatureUpdated godoc
// @Summary feature.updated
// @Description Fired when a feature is updated. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.FeatureWebhookPayload "Webhook payload"
// @Router /webhook-events/feature.updated [post]
func WebhookEventFeatureUpdated() {}

// WebhookEventFeatureDeleted godoc
// @Summary feature.deleted
// @Description Fired when a feature is deleted. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.FeatureWebhookPayload "Webhook payload"
// @Router /webhook-events/feature.deleted [post]
func WebhookEventFeatureDeleted() {}

// WebhookEventFeatureWalletBalanceAlert godoc
// @Summary feature.wallet_balance.alert
// @Description Fired when a feature's associated wallet balance crosses an alert threshold. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.AlertWebhookPayload "Webhook payload"
// @Router /webhook-events/feature.wallet_balance.alert [post]
func WebhookEventFeatureWalletBalanceAlert() {}

// WebhookEventWorkflowRunCompleted godoc
// @Summary workflow_run.completed
// @Description Fired when a workflow run completes; every step succeeded. Step results come from GET /workflows/runs/{id}. Doc-only for parsing.
// @Tags Workflow Runs
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WorkflowRunWebhookPayload "Webhook payload"
// @Router /webhook-events/workflow_run.completed [post]
func WebhookEventWorkflowRunCompleted() {}

// WebhookEventWorkflowRunFailed godoc
// @Summary workflow_run.failed
// @Description Fired when a workflow run fails. `workflow_run.error` names the failed step and its message. Doc-only for parsing.
// @Tags Workflow Runs
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WorkflowRunWebhookPayload "Webhook payload"
// @Router /webhook-events/workflow_run.failed [post]
func WebhookEventWorkflowRunFailed() {}

// WebhookEventEntitlementCreated godoc
// @Summary entitlement.created
// @Description Fired when a new entitlement is created. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.EntitlementWebhookPayload "Webhook payload"
// @Router /webhook-events/entitlement.created [post]
func WebhookEventEntitlementCreated() {}

// WebhookEventEntitlementUpdated godoc
// @Summary entitlement.updated
// @Description Fired when an entitlement is updated. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.EntitlementWebhookPayload "Webhook payload"
// @Router /webhook-events/entitlement.updated [post]
func WebhookEventEntitlementUpdated() {}

// WebhookEventEntitlementDeleted godoc
// @Summary entitlement.deleted
// @Description Fired when an entitlement is deleted. Doc-only for parsing.
// @Tags Feature and entitlement
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.EntitlementWebhookPayload "Webhook payload"
// @Router /webhook-events/entitlement.deleted [post]
func WebhookEventEntitlementDeleted() {}

// WebhookEventCommitmentCreated godoc
// @Summary commitment.created
// @Description Fired when a commitment is created on a subscription. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CommitmentWebhookPayload "Webhook payload"
// @Router /webhook-events/commitment.created [post]
func WebhookEventCommitmentCreated() {}

// WebhookEventCommitmentUpdated godoc
// @Summary commitment.updated
// @Description Fired when a commitment's descriptive fields are updated. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CommitmentWebhookPayload "Webhook payload"
// @Router /webhook-events/commitment.updated [post]
func WebhookEventCommitmentUpdated() {}

// WebhookEventCommitmentTerminated godoc
// @Summary commitment.terminated
// @Description Fired when a commitment is terminated. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CommitmentWebhookPayload "Webhook payload"
// @Router /webhook-events/commitment.terminated [post]
func WebhookEventCommitmentTerminated() {}

// WebhookEventBillingTermsCreated godoc
// @Summary billing_terms.created
// @Description Fired when billing terms are saved against an entity (like a commitment). Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.BillingTermsWebhookPayload "Webhook payload"
// @Router /webhook-events/billing_terms.created [post]
func WebhookEventBillingTermsCreated() {}

// WebhookEventBillingTermsUpdated godoc
// @Summary billing_terms.updated
// @Description Fired when an entity's (like a commitment's) billing terms are replaced. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.BillingTermsWebhookPayload "Webhook payload"
// @Router /webhook-events/billing_terms.updated [post]
func WebhookEventBillingTermsUpdated() {}

// WebhookEventBillingInstalmentCreated godoc
// @Summary billing_instalment.created
// @Description Fired when a billing instalment is scheduled for an entity (like a commitment). Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.BillingInstalmentWebhookPayload "Webhook payload"
// @Router /webhook-events/billing_instalment.created [post]
func WebhookEventBillingInstalmentCreated() {}

// WebhookEventBillingInstalmentUpdated godoc
// @Summary billing_instalment.updated
// @Description Fired when a trigger moves a billing instalment's bill date, or a voided invoice puts it back on schedule. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.BillingInstalmentWebhookPayload "Webhook payload"
// @Router /webhook-events/billing_instalment.updated [post]
func WebhookEventBillingInstalmentUpdated() {}

// WebhookEventBillingInstalmentCancelled godoc
// @Summary billing_instalment.cancelled
// @Description Fired when a billing instalment is cancelled. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.BillingInstalmentWebhookPayload "Webhook payload"
// @Router /webhook-events/billing_instalment.cancelled [post]
func WebhookEventBillingInstalmentCancelled() {}

// WebhookEventBillingInstalmentInvoiced godoc
// @Summary billing_instalment.invoiced
// @Description Fired when the invoice carrying a billing instalment is finalized. Doc-only for parsing.
// @Tags Commitment and billing terms
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.BillingInstalmentWebhookPayload "Webhook payload"
// @Router /webhook-events/billing_instalment.invoiced [post]
func WebhookEventBillingInstalmentInvoiced() {}

// WebhookEventWalletCreated godoc
// @Summary wallet.created
// @Description Fired when a new wallet is created. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.created [post]
func WebhookEventWalletCreated() {}

// WebhookEventWalletUpdated godoc
// @Summary wallet.updated
// @Description Fired when a wallet is updated. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.updated [post]
func WebhookEventWalletUpdated() {}

// WebhookEventWalletTerminated godoc
// @Summary wallet.terminated
// @Description Fired when a wallet is terminated. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.terminated [post]
func WebhookEventWalletTerminated() {}

// WebhookEventWalletTransactionCreated godoc
// @Summary wallet.transaction.created
// @Description Fired when a new wallet transaction is created (top-up, deduction, etc.). Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.TransactionWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.transaction.created [post]
func WebhookEventWalletTransactionCreated() {}

// WebhookEventWalletTransactionUpdated godoc
// @Summary wallet.transaction.updated
// @Description Fired when an existing wallet transaction is updated (e.g. pending to completed). Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.TransactionUpdatedWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.transaction.updated [post]
func WebhookEventWalletTransactionUpdated() {}

// WebhookEventWalletCreditBalanceDropped godoc
// @Summary wallet.credit_balance.dropped
// @Description Fired when a wallet's credit balance drops below an alert threshold. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.credit_balance.dropped [post]
func WebhookEventWalletCreditBalanceDropped() {}

// WebhookEventWalletCreditBalanceRecovered godoc
// @Summary wallet.credit_balance.recovered
// @Description Fired when a wallet's credit balance recovers above an alert threshold. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.credit_balance.recovered [post]
func WebhookEventWalletCreditBalanceRecovered() {}

// WebhookEventWalletOngoingBalanceDropped godoc
// @Summary wallet.ongoing_balance.dropped
// @Description Fired when a wallet's ongoing balance drops below an alert threshold. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.ongoing_balance.dropped [post]
func WebhookEventWalletOngoingBalanceDropped() {}

// WebhookEventWalletOngoingBalanceRecovered godoc
// @Summary wallet.ongoing_balance.recovered
// @Description Fired when a wallet's ongoing balance recovers above an alert threshold. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.ongoing_balance.recovered [post]
func WebhookEventWalletOngoingBalanceRecovered() {}

// WebhookEventWalletOngoingBalanceUpdated godoc
// @Summary wallet.ongoing_balance.updated
// @Description Fired when a wallet's ongoing (real-time) balance changes. Doc-only for parsing.
// @Tags Wallet
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.WalletWebhookPayload "Webhook payload"
// @Router /webhook-events/wallet.ongoing_balance.updated [post]
func WebhookEventWalletOngoingBalanceUpdated() {}

// WebhookEventCreditNoteCreated godoc
// @Summary credit_note.created
// @Description Fired when a new credit note is created. Doc-only for parsing.
// @Tags Credit note
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CreditNoteWebhookPayload "Webhook payload"
// @Router /webhook-events/credit_note.created [post]
func WebhookEventCreditNoteCreated() {}

// WebhookEventCreditNoteUpdated godoc
// @Summary credit_note.updated
// @Description Fired when a credit note is updated. Doc-only for parsing.
// @Tags Credit note
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CreditNoteWebhookPayload "Webhook payload"
// @Router /webhook-events/credit_note.updated [post]
func WebhookEventCreditNoteUpdated() {}

// WebhookEventRefundCreated godoc
// @Summary refund.created
// @Description Fired when a refund is planned against an invoice, before the money moves. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.RefundWebhookPayload "Webhook payload"
// @Router /webhook-events/refund.created [post]
func WebhookEventRefundCreated() {}

// WebhookEventRefundSucceeded godoc
// @Summary refund.succeeded
// @Description Fired when a refund settles, to the original payment gateway or to a wallet. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.RefundWebhookPayload "Webhook payload"
// @Router /webhook-events/refund.succeeded [post]
func WebhookEventRefundSucceeded() {}

// WebhookEventRefundFailed godoc
// @Summary refund.failed
// @Description Fired when a refund fails. A gateway refund that fails is retried into the customer's wallet. Doc-only for parsing.
// @Tags Payment and refund
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.RefundWebhookPayload "Webhook payload"
// @Router /webhook-events/refund.failed [post]
func WebhookEventRefundFailed() {}

// WebhookEventCheckoutSessionInitiated godoc
// @Summary checkout.session.initiated
// @Description Fired when a Checkout Session is created and a payment URL is returned to the customer. Doc-only for parsing.
// @Tags Checkout
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CheckoutSessionWebhookPayload "Webhook payload"
// @Router /webhook-events/checkout.session.initiated [post]
func WebhookEventCheckoutSessionInitiated() {}

// WebhookEventCheckoutSessionCompleted godoc
// @Summary checkout.session.completed
// @Description Fired when payment is confirmed; the subscription is now active and the invoice is finalized. Doc-only for parsing.
// @Tags Checkout
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CheckoutSessionWebhookPayload "Webhook payload"
// @Router /webhook-events/checkout.session.completed [post]
func WebhookEventCheckoutSessionCompleted() {}

// WebhookEventCheckoutSessionFailed godoc
// @Summary checkout.session.failed
// @Description Fired when payment fails or the provider cancels the payment link. Doc-only for parsing.
// @Tags Checkout
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CheckoutSessionWebhookPayload "Webhook payload"
// @Router /webhook-events/checkout.session.failed [post]
func WebhookEventCheckoutSessionFailed() {}

// WebhookEventCheckoutSessionExpired godoc
// @Summary checkout.session.expired
// @Description Fired when a Checkout Session times out without payment; draft records are cleaned up. Doc-only for parsing.
// @Tags Checkout
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CheckoutSessionWebhookPayload "Webhook payload"
// @Router /webhook-events/checkout.session.expired [post]
func WebhookEventCheckoutSessionExpired() {}

// WebhookEventCheckoutSessionCancelled godoc
// @Summary checkout.session.cancelled
// @Description Fired when a Checkout Session is cancelled through the API, alongside checkout.session.expired. Doc-only for parsing.
// @Tags Checkout
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.CheckoutSessionWebhookPayload "Webhook payload"
// @Router /webhook-events/checkout.session.cancelled [post]
func WebhookEventCheckoutSessionCancelled() {}

// WebhookEventEventRejected godoc
// @Summary event.rejected
// @Description Fired when an ingested usage event produces no meter usage — either no meter is registered for its event name, or meters exist for the name but the event matched none of their filters. Throttled to at most once per configured window per event name. Doc-only for parsing.
// @Tags Usage ingestion
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.RejectedEventWebhookPayload "Webhook payload"
// @Router /webhook-events/event.rejected [post]
func WebhookEventEventRejected() {}

// WebhookEventMandateConfirmed godoc
// @Summary mandate.confirmed
// @Description Fired when the bank confirms a saved mandate (Razorpay eNACH). Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MandateWebhookPayload "Webhook payload"
// @Router /webhook-events/mandate.confirmed [post]
func WebhookEventMandateConfirmed() {}

// WebhookEventMandateRejected godoc
// @Summary mandate.rejected
// @Description Fired when the bank rejects a mandate; failure_reason carries the bank's reason. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MandateWebhookPayload "Webhook payload"
// @Router /webhook-events/mandate.rejected [post]
func WebhookEventMandateRejected() {}

// WebhookEventMandateCancelled godoc
// @Summary mandate.cancelled
// @Description Fired when a saved mandate is cancelled. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MandateWebhookPayload "Webhook payload"
// @Router /webhook-events/mandate.cancelled [post]
func WebhookEventMandateCancelled() {}

// WebhookEventMandateSetupAttemptFailed godoc
// @Summary mandate.setup_attempt_failed
// @Description Fired when a customer's mandate authorisation fails; failure_reason carries the reason. The customer can retry the same link until it expires. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MandateWebhookPayload "Webhook payload"
// @Router /webhook-events/mandate.setup_attempt_failed [post]
func WebhookEventMandateSetupAttemptFailed() {}

// WebhookEventMandateSetupExpired godoc
// @Summary mandate.setup_expired
// @Description Fired when a mandate setup link expires before the customer authorises it. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MandateWebhookPayload "Webhook payload"
// @Router /webhook-events/mandate.setup_expired [post]
func WebhookEventMandateSetupExpired() {}

// WebhookEventMarketplaceConnectionAuthFailed godoc
// @Summary marketplace.connection.auth_failed
// @Description Fired when a marketplace rejects a connection's credentials. Repeated failures for the same connection reuse the event ID within each three-hour UTC window. Carries connection_id and error. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MarketplaceWebhookPayload "Webhook payload"
// @Router /webhook-events/marketplace.connection.auth_failed [post]
func WebhookEventMarketplaceConnectionAuthFailed() {}

// WebhookEventMarketplaceUsageReportFailed godoc
// @Summary marketplace.usage_report.failed
// @Description Fired when the reporting cron fails to report a usage record to AWS, GCP or Azure Marketplace. Retries for the same record, destination, and reason reuse the event ID. Carries connection_id, subscription_id, agreement_id, usage_record, and error. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MarketplaceWebhookPayload "Webhook payload"
// @Router /webhook-events/marketplace.usage_report.failed [post]
func WebhookEventMarketplaceUsageReportFailed() {}

// WebhookEventMarketplaceUsageReportSucceeded godoc
// @Summary marketplace.usage_report.succeeded
// @Description Fired after AWS, GCP or Azure Marketplace accepts a usage record and Flexprice saves the marketplace's reporting receipt in usage_record.syncs. Skipped records, such as zero-quantity Azure records, produce no success event. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MarketplaceWebhookPayload "Webhook payload"
// @Router /webhook-events/marketplace.usage_report.succeeded [post]
func WebhookEventMarketplaceUsageReportSucceeded() {}

// WebhookEventMarketplaceUsageFlushCompleted godoc
// @Summary marketplace.usage_flush.completed
// @Description Fired once a cancelled subscription's final usage flush completes without a reporting failure. A flush can complete without sending a final record when no final window is needed or when the record is skipped, such as for non-USD, negative, or zero-quantity Azure usage. Delink the mapping or end the marketplace agreement only after this event. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MarketplaceWebhookPayload "Webhook payload"
// @Router /webhook-events/marketplace.usage_flush.completed [post]
func WebhookEventMarketplaceUsageFlushCompleted() {}

// WebhookEventMarketplaceUsageFlushFailed godoc
// @Summary marketplace.usage_flush.failed
// @Description Fired once the final usage flush for a cancelled subscription fails after its last retry. When available from the final attempt, failed_usage_records lists the billable usage records that remained unreported; an omitted list does not mean no usage remains unreported. error carries the failure reason, occurrence time, and provider_error_code when available. Doc-only for parsing.
// @Tags Webhook Events
// @Accept json
// @Produce json
// @Success 200 {object} webhookDto.MarketplaceWebhookPayload "Webhook payload"
// @Router /webhook-events/marketplace.usage_flush.failed [post]
func WebhookEventMarketplaceUsageFlushFailed() {}
