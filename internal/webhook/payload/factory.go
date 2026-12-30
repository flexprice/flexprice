package payload

import (
	"fmt"

	"github.com/flexprice/flexprice/internal/types"
)

// PayloadBuilderFactory interface for getting event-specific payload builders
type PayloadBuilderFactory interface {
	GetBuilder(eventType types.WebhookEventName) (PayloadBuilder, error)
}

type payloadBuilderFactory struct {
	builders map[types.WebhookEventName]PayloadBuilder
}

// NewPayloadBuilderFactory creates a new factory with registered builders
func NewPayloadBuilderFactory(services *Services) PayloadBuilderFactory {
	f := &payloadBuilderFactory{
		builders: make(map[types.WebhookEventName]PayloadBuilder),
	}
	register := func(b PayloadBuilder, events ...types.WebhookEventName) {
		for _, event := range events {
			f.builders[event] = b
		}
	}

	register(NewInvoicePayloadBuilder(services),
		types.WebhookEventInvoiceUpdateFinalized,
		types.WebhookEventInvoiceUpdateVoided,
		types.WebhookEventInvoiceUpdatePayment,
		types.WebhookEventInvoiceUpdate,
		types.WebhookEventInvoicePaymentOverdue,
		types.WebhookEventInvoiceOverdue,
	)
	register(NewInvoiceSyncPayloadBuilder(services),
		types.WebhookEventInvoiceSyncSuccess,
		types.WebhookEventInvoiceSyncFailed,
	)
	register(NewInvoicePaymentFailedPayloadBuilder(services),
		types.WebhookEventInvoicePaymentFailed,
	)
	register(NewRefundPayloadBuilder(services),
		types.WebhookEventRefundCreated,
		types.WebhookEventRefundSucceeded,
		types.WebhookEventRefundFailed,
	)
	register(NewCommunicationPayloadBuilder(services),
		types.WebhookEventInvoiceCommunicationTriggered,
	)
	register(NewSubscriptionPayloadBuilder(services),
		types.WebhookEventSubscriptionCreated,
		types.WebhookEventSubscriptionDraftCreated,
		types.WebhookEventSubscriptionActivated,
		types.WebhookEventSubscriptionPaused,
		types.WebhookEventSubscriptionCancelled,
		types.WebhookEventSubscriptionResumed,
		types.WebhookEventSubscriptionUpdated,
		types.WebhookEventSubscriptionRenewalDue,
		types.WebhookEventSubscriptionPlanChanged,
	)
	register(NewSubscriptionPhasePayloadBuilder(services),
		types.WebhookEventSubscriptionPhaseCreated,
		types.WebhookEventSubscriptionPhaseUpdated,
		types.WebhookEventSubscriptionPhaseDeleted,
	)
	register(NewFeaturePayloadBuilder(services),
		types.WebhookEventFeatureCreated,
		types.WebhookEventFeatureUpdated,
		types.WebhookEventFeatureDeleted,
	)
	register(NewEntitlementPayloadBuilder(services),
		types.WebhookEventEntitlementCreated,
		types.WebhookEventEntitlementUpdated,
		types.WebhookEventEntitlementDeleted,
	)
	register(NewCommitmentPayloadBuilder(services),
		types.WebhookEventCommitmentCreated,
		types.WebhookEventCommitmentUpdated,
		types.WebhookEventCommitmentTerminated,
	)
	register(NewWorkflowRunPayloadBuilder(services),
		types.WebhookEventWorkflowRunCompleted,
		types.WebhookEventWorkflowRunFailed,
	)
	register(NewBillingTermsPayloadBuilder(services),
		types.WebhookEventBillingTermsCreated,
		types.WebhookEventBillingTermsUpdated,
	)
	register(NewBillingInstalmentPayloadBuilder(services),
		types.WebhookEventBillingInstalmentCreated,
		types.WebhookEventBillingInstalmentUpdated,
		types.WebhookEventBillingInstalmentCancelled,
		types.WebhookEventBillingInstalmentInvoiced,
	)
	register(NewWalletPayloadBuilder(services),
		types.WebhookEventWalletCreated,
		types.WebhookEventWalletUpdated,
		types.WebhookEventWalletTerminated,
		types.WebhookEventWalletCreditBalanceDropped,
		types.WebhookEventWalletCreditBalanceRecovered,
		types.WebhookEventWalletOngoingBalanceDropped,
		types.WebhookEventWalletOngoingBalanceRecovered,
		types.WebhookEventWalletOngoingBalanceUpdated,
	)
	register(NewTransactionPayloadBuilder(services),
		types.WebhookEventWalletTransactionCreated,
		types.WebhookEventWalletTransactionUpdated,
	)
	register(NewCustomerPayloadBuilder(services),
		types.WebhookEventCustomerCreated,
		types.WebhookEventCustomerUpdated,
		types.WebhookEventCustomerDeleted,
	)
	register(NewPaymentPayloadBuilder(services),
		types.WebhookEventPaymentCreated,
		types.WebhookEventPaymentUpdated,
		types.WebhookEventPaymentFailed,
		types.WebhookEventPaymentSuccess,
		types.WebhookEventPaymentPending,
	)
	register(NewPaymentAttemptPayloadBuilder(services),
		types.WebhookEventPaymentAttemptFailed,
		types.WebhookEventPaymentAttemptSucceeded,
	)
	register(NewCreditNotePayloadBuilder(services),
		types.WebhookEventCreditNoteCreated,
		types.WebhookEventCreditNoteUpdated,
	)
	register(NewMandatePayloadBuilder(services),
		types.WebhookEventMandateConfirmed,
		types.WebhookEventMandateRejected,
		types.WebhookEventMandateCancelled,
		types.WebhookEventMandateSetupAttemptFailed,
		types.WebhookEventMandateSetupExpired,
	)
	register(NewRejectedEventPayloadBuilder(services),
		types.WebhookEventEventRejected,
	)
	register(NewMarketplacePayloadBuilder(services),
		types.WebhookEventMarketplaceUsageReportFailed,
		types.WebhookEventMarketplaceUsageReportSucceeded,
		types.WebhookEventMarketplaceConnectionAuthFailed,
		types.WebhookEventMarketplaceUsageFlushCompleted,
		types.WebhookEventMarketplaceUsageFlushFailed,
	)
	register(NewAlertPayloadBuilder(services),
		types.WebhookEventFeatureWalletBalanceAlert,
		types.WebhookEventSubscriptionSpendThresholdReached,
		types.WebhookEventSubscriptionSpendThresholdRecovered,
		types.WebhookEventSubscriptionLineItemSpendThresholdReached,
		types.WebhookEventSubscriptionLineItemSpendThresholdRecovered,
		types.WebhookEventSubscriptionGroupSpendThresholdReached,
		types.WebhookEventSubscriptionGroupSpendThresholdRecovered,
		types.WebhookEventEntitlementGrantExhausted,
	)
	register(NewCheckoutSessionPayloadBuilder(services),
		types.WebhookEventCheckoutSessionInitiated,
		types.WebhookEventCheckoutSessionCompleted,
		types.WebhookEventCheckoutSessionFailed,
		types.WebhookEventCheckoutSessionExpired,
		types.WebhookEventCheckoutSessionCancelled,
	)

	return f
}

// GetBuilder returns a payload builder for the given event type
func (f *payloadBuilderFactory) GetBuilder(eventType types.WebhookEventName) (PayloadBuilder, error) {
	builder, ok := f.builders[eventType]
	if !ok {
		return nil, fmt.Errorf("no builder registered for event type: %s", eventType)
	}

	return builder, nil
}
