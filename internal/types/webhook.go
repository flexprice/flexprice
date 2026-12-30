package types

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
)

// WebhookEventName represents a webhook event name string.
// @name WebhookEventName
type WebhookEventName = string

// WebhookEvent represents a webhook event to be delivered
type WebhookEvent struct {
	ID            string           `json:"id"`
	EventName     WebhookEventName `json:"event_name"`
	TenantID      string           `json:"tenant_id"`
	EnvironmentID string           `json:"environment_id"`
	UserID        string           `json:"user_id"`
	Timestamp     time.Time        `json:"timestamp"`
	Payload       json.RawMessage  `json:"payload"`
	EntityType    SystemEntityType `json:"entity_type,omitempty"`
	EntityID      string           `json:"entity_id,omitempty"`
	// CascadeDepth is a runtime backstop against derivation loops: it counts how many
	// times this event was produced by deriving from another event. 0 for events emitted
	// directly by services. The webhook consumer refuses to derive past a small max depth.
	CascadeDepth int `json:"cascade_depth,omitempty"`
}

// WebhookEventBuilder centralises the WebhookEvent envelope boilerplate (ID, timestamp,
// tenant/environment/user identity, payload marshalling) that would otherwise be duplicated
// across every service's publishSystemEvent. It is entity-agnostic: callers supply the event
// name, entity reference, and a payload struct to be JSON-marshalled.
type WebhookEventBuilder struct {
	event   *WebhookEvent
	payload any
}

// NewWebhookEvent starts a builder for the given event name with a fresh system-event ID and
// current timestamp.
func NewWebhookEvent(eventName WebhookEventName) *WebhookEventBuilder {
	return &WebhookEventBuilder{
		event: &WebhookEvent{
			ID:        GenerateUUIDWithPrefix(UUID_PREFIX_SYSTEM_EVENT),
			EventName: eventName,
			Timestamp: clock.Now(),
		},
	}
}

// WithID sets a caller-supplied event ID instead of the generated UUID, for idempotent retries.
func (b *WebhookEventBuilder) WithID(id string) *WebhookEventBuilder {
	if id != "" {
		b.event.ID = id
	}
	return b
}

// WithIdentityFromContext copies tenant/environment/user identity from the request context.
func (b *WebhookEventBuilder) WithIdentityFromContext(ctx context.Context) *WebhookEventBuilder {
	b.event.TenantID = GetTenantID(ctx)
	b.event.EnvironmentID = GetEnvironmentID(ctx)
	b.event.UserID = GetUserID(ctx)
	return b
}

// WithIdentityFrom copies tenant/environment/user identity from a source event. Used when one
// event is derived from another.
func (b *WebhookEventBuilder) WithIdentityFrom(source *WebhookEvent) *WebhookEventBuilder {
	if source != nil {
		b.event.TenantID = source.TenantID
		b.event.EnvironmentID = source.EnvironmentID
		b.event.UserID = source.UserID
	}
	return b
}

// WithEntity sets the entity type/id the event refers to.
func (b *WebhookEventBuilder) WithEntity(entityType SystemEntityType, entityID string) *WebhookEventBuilder {
	b.event.EntityType = entityType
	b.event.EntityID = entityID
	return b
}

// WithPayload stores a payload struct to be JSON-marshalled at Build time.
func (b *WebhookEventBuilder) WithPayload(payload any) *WebhookEventBuilder {
	b.payload = payload
	return b
}

// Build marshals the payload (if any) and returns the assembled event.
func (b *WebhookEventBuilder) Build() (*WebhookEvent, error) {
	if b.payload != nil {
		raw, err := json.Marshal(b.payload)
		if err != nil {
			return nil, err
		}
		b.event.Payload = raw
	}
	return b.event, nil
}

// subscription event names
const (
	WebhookEventSubscriptionCreated      WebhookEventName = "subscription.created"
	WebhookEventSubscriptionDraftCreated WebhookEventName = "subscription.draft.created"
	WebhookEventSubscriptionActivated    WebhookEventName = "subscription.activated"
	WebhookEventSubscriptionUpdated      WebhookEventName = "subscription.updated"
	WebhookEventSubscriptionPaused       WebhookEventName = "subscription.paused"
	WebhookEventSubscriptionCancelled    WebhookEventName = "subscription.cancelled"
	WebhookEventSubscriptionResumed      WebhookEventName = "subscription.resumed"

	// Plan change in place — never emit cancelled+created for this; the subscription row survives.
	WebhookEventSubscriptionPlanChanged WebhookEventName = "subscription.plan_changed"
)

// subscription phase event names
const (
	WebhookEventSubscriptionPhaseCreated WebhookEventName = "subscription.phase.created"
	WebhookEventSubscriptionPhaseUpdated WebhookEventName = "subscription.phase.updated"
	WebhookEventSubscriptionPhaseDeleted WebhookEventName = "subscription.phase.deleted"
)

// feature event names
const (
	WebhookEventFeatureCreated            WebhookEventName = "feature.created"
	WebhookEventFeatureUpdated            WebhookEventName = "feature.updated"
	WebhookEventFeatureDeleted            WebhookEventName = "feature.deleted"
	WebhookEventFeatureWalletBalanceAlert WebhookEventName = "feature.wallet_balance.alert"
)

// entitlement event names
const (
	WebhookEventEntitlementCreated WebhookEventName = "entitlement.created"
	WebhookEventEntitlementUpdated WebhookEventName = "entitlement.updated"
	WebhookEventEntitlementDeleted WebhookEventName = "entitlement.deleted"
)

// commitment event names
const (
	WebhookEventCommitmentCreated    WebhookEventName = "commitment.created"
	WebhookEventCommitmentUpdated    WebhookEventName = "commitment.updated"
	WebhookEventCommitmentTerminated WebhookEventName = "commitment.terminated"
)

// workflow run event names
const (
	WebhookEventWorkflowRunCompleted WebhookEventName = "workflow_run.completed"
	WebhookEventWorkflowRunFailed    WebhookEventName = "workflow_run.failed"
)

// billing term and instalment event names
const (
	WebhookEventBillingTermsCreated        WebhookEventName = "billing_terms.created"
	WebhookEventBillingTermsUpdated        WebhookEventName = "billing_terms.updated"
	WebhookEventBillingInstalmentCreated   WebhookEventName = "billing_instalment.created"
	WebhookEventBillingInstalmentUpdated   WebhookEventName = "billing_instalment.updated"
	WebhookEventBillingInstalmentCancelled WebhookEventName = "billing_instalment.cancelled"
	WebhookEventBillingInstalmentInvoiced  WebhookEventName = "billing_instalment.invoiced"
)

// wallet event names
const (
	WebhookEventWalletCreated            WebhookEventName = "wallet.created"
	WebhookEventWalletUpdated            WebhookEventName = "wallet.updated"
	WebhookEventWalletTerminated         WebhookEventName = "wallet.terminated"
	WebhookEventWalletTransactionCreated WebhookEventName = "wallet.transaction.created"
	WebhookEventWalletTransactionUpdated WebhookEventName = "wallet.transaction.updated"
)

// payment event names
const (
	WebhookEventPaymentCreated          WebhookEventName = "payment.created"
	WebhookEventPaymentUpdated          WebhookEventName = "payment.updated"
	WebhookEventPaymentFailed           WebhookEventName = "payment.failed"
	WebhookEventPaymentAttemptFailed    WebhookEventName = "payment.attempt.failed"
	WebhookEventPaymentAttemptSucceeded WebhookEventName = "payment.attempt.succeeded"
	WebhookEventPaymentSuccess          WebhookEventName = "payment.success"
	WebhookEventPaymentPending          WebhookEventName = "payment.pending"
)

// refund event names
const (
	WebhookEventRefundCreated   WebhookEventName = "refund.created"
	WebhookEventRefundSucceeded WebhookEventName = "refund.succeeded"
	WebhookEventRefundFailed    WebhookEventName = "refund.failed"
)

// customer event names
const (
	WebhookEventCustomerCreated WebhookEventName = "customer.created"
	WebhookEventCustomerUpdated WebhookEventName = "customer.updated"
	WebhookEventCustomerDeleted WebhookEventName = "customer.deleted"
)

// TODO: Below events should be cron triggered webhook event names
const (
	WebhookEventInvoiceUpdateFinalized WebhookEventName = "invoice.update.finalized"
	WebhookEventInvoiceUpdatePayment   WebhookEventName = "invoice.update.payment"
	WebhookEventInvoiceUpdateVoided    WebhookEventName = "invoice.update.voided"
	WebhookEventInvoiceUpdate          WebhookEventName = "invoice.update"
	WebhookEventInvoicePaymentOverdue  WebhookEventName = "invoice.payment.overdue"
	WebhookEventInvoicePaymentFailed   WebhookEventName = "invoice.payment.failed"
	// WebhookEventInvoiceOverdue is published once per invoice by the overdue detector, when it first goes past due unpaid.
	WebhookEventInvoiceOverdue WebhookEventName = "invoice.overdue"
)

// invoice sync event names
const (
	WebhookEventInvoiceSyncSuccess WebhookEventName = "invoice.sync.success"
	WebhookEventInvoiceSyncFailed  WebhookEventName = "invoice.sync.failed"
)

// alert event names
const (
	WebhookEventWalletCreditBalanceDropped   WebhookEventName = "wallet.credit_balance.dropped"
	WebhookEventWalletCreditBalanceRecovered WebhookEventName = "wallet.credit_balance.recovered"

	WebhookEventWalletOngoingBalanceDropped   WebhookEventName = "wallet.ongoing_balance.dropped"
	WebhookEventWalletOngoingBalanceRecovered WebhookEventName = "wallet.ongoing_balance.recovered"
	WebhookEventWalletOngoingBalanceUpdated   WebhookEventName = "wallet.ongoing_balance.updated"

	// subscription/line-item/group spend alert events (alert_settings table, Parts A/B/C).
	WebhookEventSubscriptionSpendThresholdReached           WebhookEventName = "subscription.spend.threshold_reached"
	WebhookEventSubscriptionSpendThresholdRecovered         WebhookEventName = "subscription.spend.threshold_recovered"
	WebhookEventSubscriptionLineItemSpendThresholdReached   WebhookEventName = "subscription.line_item_spend.threshold_reached"
	WebhookEventSubscriptionLineItemSpendThresholdRecovered WebhookEventName = "subscription.line_item_spend.threshold_recovered"
	WebhookEventSubscriptionGroupSpendThresholdReached      WebhookEventName = "subscription.group_spend.threshold_reached"
	WebhookEventSubscriptionGroupSpendThresholdRecovered    WebhookEventName = "subscription.group_spend.threshold_recovered"

	WebhookEventEntitlementGrantExhausted WebhookEventName = "entitlement.grant.exhausted"

	// cron driven webhook event names
	WebhookEventSubscriptionRenewalDue WebhookEventName = "subscription.renewal.due"
)

// communication event names
const (
	WebhookEventInvoiceCommunicationTriggered WebhookEventName = "invoice.communication.triggered"
)

// credit note event names
const (
	WebhookEventCreditNoteCreated WebhookEventName = "credit_note.created"
	WebhookEventCreditNoteUpdated WebhookEventName = "credit_note.updated"
)

// checkout session event names
const (
	WebhookEventCheckoutSessionInitiated WebhookEventName = "checkout.session.initiated"
	WebhookEventCheckoutSessionCompleted WebhookEventName = "checkout.session.completed"
	WebhookEventCheckoutSessionFailed    WebhookEventName = "checkout.session.failed"
	WebhookEventCheckoutSessionExpired   WebhookEventName = "checkout.session.expired"
	WebhookEventCheckoutSessionCancelled WebhookEventName = "checkout.session.cancelled"
)

// mandate webhook event names, fired when a gateway confirms, rejects or cancels a saved mandate,
// or when a mandate setup attempt fails or its link expires
const (
	WebhookEventMandateConfirmed          WebhookEventName = "mandate.confirmed"
	WebhookEventMandateRejected           WebhookEventName = "mandate.rejected"
	WebhookEventMandateCancelled          WebhookEventName = "mandate.cancelled"
	WebhookEventMandateSetupAttemptFailed WebhookEventName = "mandate.setup_attempt_failed"
	WebhookEventMandateSetupExpired       WebhookEventName = "mandate.setup_expired"
)

// event (usage ingestion) webhook event names
const (
	// WebhookEventEventRejected fires when an ingested event produces no meter usage.
	WebhookEventEventRejected WebhookEventName = "event.rejected"
)

// marketplace usage reporting webhook event names
const (
	// WebhookEventMarketplaceUsageReportFailed fires when the reporting cron fails to report a
	// usage record to a marketplace.
	WebhookEventMarketplaceUsageReportFailed WebhookEventName = "marketplace.usage_report.failed"
	// WebhookEventMarketplaceUsageReportSucceeded fires when a marketplace accepts a usage record
	// from the reporting cron.
	WebhookEventMarketplaceUsageReportSucceeded WebhookEventName = "marketplace.usage_report.succeeded"
	// WebhookEventMarketplaceConnectionAuthFailed fires when a marketplace connection fails to
	// authenticate during a reporting run.
	WebhookEventMarketplaceConnectionAuthFailed WebhookEventName = "marketplace.connection.auth_failed"
	// WebhookEventMarketplaceUsageFlushCompleted fires once the cancellation flush has reported the
	// subscription's final usage.
	WebhookEventMarketplaceUsageFlushCompleted WebhookEventName = "marketplace.usage_flush.completed"
	// WebhookEventMarketplaceUsageFlushFailed fires once the cancellation flush's last attempt fails.
	WebhookEventMarketplaceUsageFlushFailed WebhookEventName = "marketplace.usage_flush.failed"
)

// internal-only event names (consumed by internal workers, skipped by customer webhook delivery)
const (
	WebhookEventPriceSyncCompleted  WebhookEventName = "price_sync.completed"
	WebhookEventPriceProductChanged WebhookEventName = "price.product_changed"
)

// InternalWebhookEvents lists events consumed only by internal workers and skipped by customer webhook delivery.
var InternalWebhookEvents = []WebhookEventName{
	WebhookEventPriceSyncCompleted,
	WebhookEventPriceProductChanged,
}

// ARRTriggerWebhookEvents lists the events that trigger ARR recomputation in both the live consumer and replay.
var ARRTriggerWebhookEvents = []WebhookEventName{
	WebhookEventSubscriptionCreated,
	WebhookEventSubscriptionActivated,
	WebhookEventSubscriptionUpdated,
	WebhookEventSubscriptionPaused,
	WebhookEventSubscriptionCancelled,
	WebhookEventSubscriptionResumed,
	WebhookEventSubscriptionPlanChanged,
	WebhookEventSubscriptionPhaseCreated,
	WebhookEventSubscriptionPhaseUpdated,
	WebhookEventSubscriptionPhaseDeleted,
	WebhookEventCommitmentCreated,
	WebhookEventCommitmentUpdated,
	WebhookEventCommitmentTerminated,
	WebhookEventPriceSyncCompleted,
	WebhookEventPriceProductChanged,
}

// AccountingTriggerWebhookEvents lists the events that post journal entries or bring a contract up to date.
var AccountingTriggerWebhookEvents = []WebhookEventName{
	WebhookEventInvoiceUpdateFinalized,
	WebhookEventInvoiceUpdateVoided,
	WebhookEventCreditNoteUpdated,
	WebhookEventPaymentSuccess,
	WebhookEventPaymentUpdated,
	WebhookEventRefundSucceeded,
	WebhookEventSubscriptionActivated,
	WebhookEventSubscriptionUpdated,
	WebhookEventSubscriptionCancelled,
}

// RejectedEventReason explains why an event matched no meter.
type RejectedEventReason = string

const (
	// no meter registered for the event name
	RejectedEventReasonNoMeterForName RejectedEventReason = "no_meter_for_event_name"
	// meters exist for the name but none matched (filters/quantity)
	RejectedEventReasonNoMatchingMeter RejectedEventReason = "no_matching_meter"
)
