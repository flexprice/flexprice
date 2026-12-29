package planpricesync

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/planversion"
)

// PlanLineItemTerminationDelta is a plan-sync delta row for setting a line item's end_date.
type PlanLineItemTerminationDelta struct {
	LineItemID     string
	SubscriptionID string
	PriceID        string
	TargetEndDate  time.Time // NOT NULL in this delta query
}

// PlanLineItemCreationDelta is a plan-sync delta row for creating a new line item.
type PlanLineItemCreationDelta struct {
	SubscriptionID string
	PriceID        string // plan price ID to use for the new line item
	CustomerID     string // subscription's customer_id, for reprocessing without listing subscriptions
}

type ListPlanLineItemsToTerminateParams struct {
	PlanID string
	Limit  int
}

type ListPlanLineItemsToCreateParams struct {
	PlanID     string
	Limit      int
	AfterSubID string // Optional cursor: subscription_id from last row
}

type TerminateExpiredPlanPricesLineItemsParams struct {
	PlanID string
	Limit  int
}

// Repository defines the interface for plan price sync delta queries.
//
// This repo is intentionally scoped to two canonical DB-driven queries:
// 1) plan-derived line items whose end_date must be set to price.end_date
// 2) missing (subscription_id, price_id) pairs where a plan-derived line item must be created
type Repository interface {
	// TerminateExpiredPlanPricesLineItems terminates plan-derived line items whose end_date must be set to price.end_date.
	//
	// Batch:
	// - If limit <= 0, an implementation-defined default is used.
	TerminateExpiredPlanPricesLineItems(
		ctx context.Context,
		p TerminateExpiredPlanPricesLineItemsParams,
	) (numTerminated int, err error)

	// ListPlanLineItemsToTerminate returns plan-derived line items whose end_date must be set to price.end_date.
	//
	// Batch:
	// - If limit <= 0, an implementation-defined default is used.
	ListPlanLineItemsToTerminate(
		ctx context.Context,
		p ListPlanLineItemsToTerminateParams,
	) (items []PlanLineItemTerminationDelta, err error)

	// ListPlanLineItemsToCreate returns missing (subscription_id, price_id) pairs for a plan.
	// price_id is the plan price ID (prices.entity_type=PLAN), not parent_price_id.
	//
	// Batch:
	// - If limit <= 0, an implementation-defined default is used.
	ListPlanLineItemsToCreate(
		ctx context.Context,
		p ListPlanLineItemsToCreateParams,
	) (items []PlanLineItemCreationDelta, err error)

	// GetLastSubscriptionIDInBatch returns the last subscription ID from the batch.
	// This is used to advance the cursor even when there are no missing pairs in the batch.
	//
	// Returns:
	// - nil when cursor can't advance: lastSubID == "" (no more subscriptions) OR lastSubID == afterSubID (cursor didn't advance)
	// - pointer to subscription ID when can advance: lastSubID != "" && lastSubID != afterSubID
	GetLastSubscriptionIDInBatch(
		ctx context.Context,
		p ListPlanLineItemsToCreateParams,
	) (lastSubID *string, err error)

	// CurrentPlanSequence returns max(prices.sequence) for the plan's
	// published, non-fixed prices. Used as the target sequence subscriptions
	// are stamped to after a successful sync pass. Returns 0 if the plan
	// has no qualifying prices.
	CurrentPlanSequence(ctx context.Context, planID string) (int64, error)

	// ListPlanLineItemsToCreateV2 returns missing (subscription_id, price_id)
	// pairs for a plan, narrowed to prices that changed since each
	// subscription's synced_price_sequence. Also returns the full set of
	// stale sub IDs in this page (so stamp can be scoped exactly to the
	// discovery window even when no pairs were produced). The page
	// advances implicitly via stamping — stamped subs fall out of the
	// `synced_price_sequence < TargetSeq` filter on the next call.
	ListPlanLineItemsToCreateV2(
		ctx context.Context,
		p ListPlanLineItemsToCreateV2Params,
	) (items []PlanLineItemCreationDelta, staleSubIDs []string, err error)

	// TerminatePlanPricesLineItemsV2 ends live line items for prices ended after each sub's synced_price_sequence.
	// Call before stamping; returns the number of updated rows.
	TerminatePlanPricesLineItemsV2(
		ctx context.Context,
		p TerminatePlanPricesLineItemsV2Params,
	) (int, error)

	// StampSubsAsSynced sets synced_price_sequence on the given subs.
	// Always uses target as a forward-only update (idempotent).
	StampSubsAsSynced(
		ctx context.Context,
		p StampSubsAsSyncedParams,
	) (int, error)

	// ReanchorSubSyncedSequence sets synced_price_sequence forward or backward.
	ReanchorSubSyncedSequence(ctx context.Context, subscriptionID string, seq int64) error

	// CountUnsyncedSubscriptions returns how many of the plan's subscriptions
	// are stale relative to targetSeq (synced_price_sequence < targetSeq).
	// Mirrors the `stale_subs` eligibility filter used by
	// ListPlanLineItemsToCreateV2, without paging.
	CountUnsyncedSubscriptions(ctx context.Context, planID string, targetSeq int64) (int64, error)

	// ListPlanVersionLineItemsToCreate is ListPlanLineItemsToCreateV2 for a plan version publish.
	// The page is the subscriptions the version targets: on an earlier version, or on this version
	// below its price_sequence. A pair's price is active at the publish and has a
	// sequence in (sub's synced_price_sequence, version's price_sequence]. Stamping is the cursor.
	ListPlanVersionLineItemsToCreate(
		ctx context.Context,
		p ListPlanVersionLineItemsToCreateParams,
	) (items []PlanLineItemCreationDelta, targetSubIDs []string, err error)

	// TerminatePlanVersionLineItems is TerminatePlanPricesLineItemsV2 for a plan version publish:
	// only prices with a sequence up to the version's price_sequence. Call before stamping; returns
	// the number of updated rows.
	TerminatePlanVersionLineItems(
		ctx context.Context,
		p TerminatePlanVersionLineItemsParams,
	) (int, error)

	// StampSubsAsPublished is StampSubsAsSynced for a plan version publish: it also moves the subs
	// to the version. Forward-only, so a retry is a no-op.
	StampSubsAsPublished(
		ctx context.Context,
		p StampSubsAsPublishedParams,
	) (int, error)

	// CountSubscriptionsBehindVersion returns how many subscriptions a publish of version still
	// targets. Same filter as the ListPlanVersionLineItemsToCreate page, without paging.
	CountSubscriptionsBehindVersion(ctx context.Context, version *planversion.PlanVersion) (int64, error)

	// CountSubscriptionsByVersion returns, per plan version, how many of the plan's subscriptions a
	// publish follows are on it.
	CountSubscriptionsByVersion(ctx context.Context, planID string) (map[int]int64, error)

	// ReanchorSubPlanVersion sets plan_version and synced_price_sequence forward or backward, for a
	// subscription moved to another plan.
	ReanchorSubPlanVersion(ctx context.Context, subscriptionID string, planVersion int, seq int64) error
}

// ListPlanLineItemsToCreateV2Params drives the V2 discovery query.
type ListPlanLineItemsToCreateV2Params struct {
	PlanID    string
	TargetSeq int64 // subs stale relative to this value are in scope
	Limit     int   // page size (defaults to implementation-defined)
}

// TerminatePlanPricesLineItemsV2Params drives the V2 termination UPDATE.
type TerminatePlanPricesLineItemsV2Params struct {
	PlanID string
	SubIDs []string
}

// StampSubsAsSyncedParams sets synced_price_sequence on a set of subs.
type StampSubsAsSyncedParams struct {
	TargetSeq int64
	SubIDs    []string
}

// ListPlanVersionLineItemsToCreateParams drives the plan version publish page.
type ListPlanVersionLineItemsToCreateParams struct {
	Version *planversion.PlanVersion
	Limit   int // page size (defaults to implementation-defined)
}

// TerminatePlanVersionLineItemsParams drives the plan version publish termination UPDATE.
type TerminatePlanVersionLineItemsParams struct {
	Version *planversion.PlanVersion
	SubIDs  []string
}

// StampSubsAsPublishedParams moves a set of the plan's subs to a plan version. A sub that has
// moved to another plan meanwhile is left alone.
type StampSubsAsPublishedParams struct {
	Version *planversion.PlanVersion
	SubIDs  []string
}
