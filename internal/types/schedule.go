package types

import (
	"fmt"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// ExportWorkflowTimeout bounds one export run, queue wait included.
const ExportWorkflowTimeout = 2 * time.Hour

// ScheduleID is the Temporal server schedule ID for a recurring workflow.
type ScheduleID string

const (
	ScheduleIDCreditGrantProcessing                   ScheduleID = "credit-grants-processing"
	ScheduleIDSubscriptionAutoCancellation            ScheduleID = "subscription-auto-cancellation"
	ScheduleIDSubscriptionOverdueInvoices             ScheduleID = "subscription-overdue-invoices"
	ScheduleIDInvoiceOverdueDetector                  ScheduleID = "invoice-overdue-detector"
	ScheduleIDWalletCreditExpiry                      ScheduleID = "wallet-credit-expiry"
	ScheduleIDSubscriptionBilling                     ScheduleID = "subscription-billing"
	ScheduleIDSubscriptionRenewalAlerts               ScheduleID = "subscription-renewal-due-alerts"
	ScheduleIDSubscriptionTrialEndDue                 ScheduleID = "subscription-trial-end-due"
	ScheduleIDSubscriptionAutoInvoiceThresholdBilling ScheduleID = "subscription-auto-invoice-threshold-billing"
	ScheduleIDOutboundWebhookStaleRetry               ScheduleID = "webhook-stale-retry"
	ScheduleIDPaddleInvoicePullSync                   ScheduleID = "paddle-invoice-pull-sync"
	ScheduleIDMoyasarAuthPaymentSettlement            ScheduleID = "moyasar-auth-payment-settlement"
	ScheduleIDRazorpayPaymentStatusSync               ScheduleID = "razorpay-payment-status-sync"
	ScheduleIDCheckoutSessionExpiry                   ScheduleID = "checkout-session-expiry"
	ScheduleIDMarketplaceUsageSnapshot                ScheduleID = "marketplace-usage-snapshot"
	ScheduleIDMarketplaceUsageReport                  ScheduleID = "marketplace-usage-report"
	ScheduleIDDailyDraftAndCompute                    ScheduleID = "daily-draft-and-compute"
	ScheduleIDDraftInvoiceFinalization                ScheduleID = "draft-invoice-finalization"
	// ScheduleIDRevenueRollup drives RevenueRollupWorkflow; gated off by default
	// via analytics.revenue_rollup.enabled (see EnsureSchedules).
	ScheduleIDRevenueRollup ScheduleID = "revenue-rollup"
	// ScheduleIDRevenueRecognition drives RevenueRecognitionWorkflow; a no-op unless an environment enables revenue recognition.
	ScheduleIDRevenueRecognition ScheduleID = "revenue-recognition"
	// ScheduleIDSelfBillingHourly drives SelfBillingHourlyWorkflow; a no-op unless self-billing is enabled.
	ScheduleIDSelfBillingHourly ScheduleID = "self-billing-hourly"
	// ScheduleIDUsageCheckpoint drives UsageCheckpointWorkflow; a no-op unless usage_rollup is enabled.
	ScheduleIDUsageCheckpoint ScheduleID = "usage-checkpoint"
	// ScheduleIDBillingInstalmentsDue drives BillingInstalmentsDueWorkflow, billing due separate-invoice instalments.
	ScheduleIDBillingInstalmentsDue ScheduleID = "billing-instalments-due"
	// ScheduleIDEmailDispatch drives EmailDispatchWorkflow, sending queued customer emails.
	ScheduleIDEmailDispatch ScheduleID = "email-dispatch"
	// ScheduleIDEventDeletion runs due deletions.
	ScheduleIDEventDeletion ScheduleID = "event-deletion"
	// ScheduleIDMeterUsageOptimize drives MeterUsageOptimizeWorkflow; a no-op unless clickhouse.meter_usage_optimize.enabled.
	ScheduleIDMeterUsageOptimize ScheduleID = "meter-usage-optimize"
	// ScheduleIDStaleExportSweep drives StaleExportSweepWorkflow.
	ScheduleIDStaleExportSweep ScheduleID = "stale-export-sweep"
	// ScheduleIDARRReplay drives ARRReplayCron; a no-op unless an environment has ARR enabled and a completed backfill.
	ScheduleIDARRReplay ScheduleID = "arr-replay-daily"
)

// String returns the raw schedule id.
func (id ScheduleID) String() string { return string(id) }

// AllTemporalServerScheduleIDs returns every active managed Temporal server schedule id
// (keep aligned with AllTemporalScheduleConfigs in internal/temporal/service/schedules.go).
func AllTemporalServerScheduleIDs() []ScheduleID {
	return []ScheduleID{
		ScheduleIDCreditGrantProcessing,
		ScheduleIDSubscriptionAutoCancellation,
		ScheduleIDSubscriptionOverdueInvoices,
		ScheduleIDInvoiceOverdueDetector,
		ScheduleIDWalletCreditExpiry,
		ScheduleIDSubscriptionBilling,
		ScheduleIDSubscriptionRenewalAlerts,
		ScheduleIDSubscriptionTrialEndDue,
		ScheduleIDSubscriptionAutoInvoiceThresholdBilling,
		ScheduleIDOutboundWebhookStaleRetry,
		ScheduleIDPaddleInvoicePullSync,
		ScheduleIDMoyasarAuthPaymentSettlement,
		ScheduleIDRazorpayPaymentStatusSync,
		ScheduleIDCheckoutSessionExpiry,
		ScheduleIDMarketplaceUsageSnapshot,
		ScheduleIDMarketplaceUsageReport,
		ScheduleIDDailyDraftAndCompute,
		ScheduleIDDraftInvoiceFinalization,
		ScheduleIDRevenueRollup,
		ScheduleIDRevenueRecognition,
		ScheduleIDSelfBillingHourly,
		ScheduleIDUsageCheckpoint,
		ScheduleIDBillingInstalmentsDue,
		ScheduleIDEmailDispatch,
		ScheduleIDMeterUsageOptimize,
		ScheduleIDEventDeletion,
		ScheduleIDStaleExportSweep,
		ScheduleIDARRReplay,
	}
}

// Validate returns nil if this id is a known managed Temporal server schedule.
func (id ScheduleID) Validate() error {
	if id == "" {
		return ierr.NewError("schedule_id is required").
			WithHint("Must be a known server schedule id").
			Mark(ierr.ErrValidation)
	}
	allowed := AllTemporalServerScheduleIDs()
	if lo.Contains(allowed, id) {
		return nil
	}
	return ierr.NewError("invalid schedule_id").
		WithHint(fmt.Sprintf("Must be one of: %s", strings.Join(lo.Map(allowed, func(s ScheduleID, _ int) string { return string(s) }), ", "))).
		Mark(ierr.ErrValidation)
}

// ScheduleConfig is everything needed to create or update one Temporal server schedule.
type ScheduleConfig struct {
	ID       ScheduleID
	Interval time.Duration
	// Offset is applied within each interval.
	Offset    time.Duration
	Workflow  interface{}
	Input     interface{}
	TaskQueue TemporalTaskQueue
}
