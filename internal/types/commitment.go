package types

import (
	"fmt"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/shopspring/decimal"
)

// CommitmentType defines how commitment is specified - either as an amount or quantity
type CommitmentType string

const (
	// COMMITMENT_TYPE_AMOUNT indicates commitment is specified as a monetary amount
	COMMITMENT_TYPE_AMOUNT CommitmentType = "amount"
	// COMMITMENT_TYPE_QUANTITY indicates commitment is specified as a usage quantity
	COMMITMENT_TYPE_QUANTITY CommitmentType = "quantity"
)

// Validate checks if the commitment type is valid
func (ct CommitmentType) Validate() bool {
	switch ct {
	case COMMITMENT_TYPE_AMOUNT, COMMITMENT_TYPE_QUANTITY:
		return true
	default:
		return false
	}
}

// String returns the string representation of the commitment type
func (ct CommitmentType) String() string {
	return string(ct)
}

// Bucket is a point in a UTC day expressed as Hour (0-24) and Minute (0-59).
// Hour=24 with Minute=0 is allowed so callers can express "end of day"
// (e.g. {Start: {0, 0}, End: {24, 0}} = the whole day).
type Bucket struct {
	Hour   int `json:"hour" validate:"min=0,max=24"`
	Minute int `json:"minute" validate:"min=0,max=59"`
}

// Validate checks that the bucket values satisfy the contract.
// Hour=24 is only valid when Minute=0 (end-of-day sentinel).
func (b Bucket) Validate() error {
	if b.Hour < 0 || b.Hour > 24 {
		return fmt.Errorf("hour must be in range [0, 24], got %d", b.Hour)
	}
	if b.Minute < 0 || b.Minute > 59 {
		return fmt.Errorf("minute must be in range [0, 59], got %d", b.Minute)
	}
	if b.Hour == 24 && b.Minute != 0 {
		return fmt.Errorf("when hour=24, minute must be 0 (got minute=%d)", b.Minute)
	}
	return nil
}

// MinuteOfDay returns the bucket's position in the day as Hour*60 + Minute,
// in the range [0, 1440]. Used for ordering and overlap checks.
func (b Bucket) MinuteOfDay() int {
	return b.Hour*60 + b.Minute
}

// TimeOfDayBucket defines a [Start, End) half-open range within a UTC day with
// its own commitment + base price. The bucket overrides the line item's
// price/commitment for any window whose start falls inside [Start, End).
//
// Every bucket must carry a commitment (type + value) and a price — filter-only
// buckets are not supported.
type TimeOfDayBucket struct {
	// ID is server-assigned. Stable for the lifetime of the line item;
	// invoice breakdown and analytics responses reference this ID.
	ID    string `json:"id,omitempty"`
	Start Bucket `json:"start"`
	End   Bucket `json:"end"`

	// PriceID is the SUBSCRIPTION-scoped price created at bucket-creation time.
	// Immutable post-create; changing pricing requires a successor line item.
	PriceID string `json:"price_id,omitempty"`

	CommitmentType  CommitmentType   `json:"commitment_type,omitempty"`
	CommitmentValue decimal.Decimal  `json:"commitment_value" swaggertype:"string"`
	OverageFactor   *decimal.Decimal `json:"overage_factor,omitempty" swaggertype:"string"`
	TrueUpEnabled   bool             `json:"true_up_enabled,omitempty"`
}

// HasCommitment reports whether the bucket carries a valid commitment config.
// Valid buckets always do; this is a defensive guard for the billing path.
func (b TimeOfDayBucket) HasCommitment() bool {
	return b.CommitmentType != "" && b.CommitmentValue.GreaterThan(decimal.Zero)
}

// ContainsTime reports whether t falls within this bucket. The check uses the
// UTC hour and minute of t.
func (b TimeOfDayBucket) ContainsTime(t time.Time) bool {
	utc := t.UTC()
	cur := utc.Hour()*60 + utc.Minute()
	start := b.Start.MinuteOfDay()
	end := b.End.MinuteOfDay()
	if start == end {
		// Half-open [n, n) — empty range.
		return false
	}
	if start < end {
		return cur >= start && cur < end
	}
	// Midnight-wrapping: e.g. {22:00, 06:00} covers 22:00..23:59 and 00:00..05:59.
	return cur >= start || cur < end
}

// TimeOfDayBuckets is a slice of TimeOfDayBucket.
type TimeOfDayBuckets []TimeOfDayBucket

// ContainsTime reports whether t falls within any configured bucket.
func (bs TimeOfDayBuckets) ContainsTime(t time.Time) bool {
	for _, b := range bs {
		if b.ContainsTime(t) {
			return true
		}
	}
	return false
}

// BucketIndexAt returns the index of the bucket containing window i's start
// time-of-day, and whether one was found. When starts is nil (no per-window
// timestamps) no bucket can match.
func (bs TimeOfDayBuckets) BucketIndexAt(starts []time.Time, i int) (int, bool) {
	if starts == nil {
		return 0, false
	}
	for idx, b := range bs {
		if b.ContainsTime(starts[i]) {
			return idx, true
		}
	}
	return 0, false
}

// Validate reports per-field issues with the bucket. It does NOT enforce
// array-level invariants (overlap, window alignment) — those live in the
// commitment_bucket_validation file and require external context.
//
// Every bucket must carry a commitment (type + value > 0) and an overage factor
// greater than 1.0 — filter-only buckets are not supported.
func (b TimeOfDayBucket) Validate() error {
	// Start/End point sanity is enforced by the DTO layer (validateBucketPoint),
	// but we still need start != end at the type level.
	if b.Start.Hour == b.End.Hour && b.Start.Minute == b.End.Minute {
		return ierr.NewError("bucket start must differ from end").
			WithHint("Empty buckets are not allowed").
			Mark(ierr.ErrValidation)
	}
	if b.CommitmentType == "" || !b.CommitmentType.Validate() {
		return ierr.NewError("commitment_type is required").
			WithHint(`Set commitment_type to "amount" or "quantity" on every bucket`).
			Mark(ierr.ErrValidation)
	}
	if !b.CommitmentValue.GreaterThan(decimal.Zero) {
		return ierr.NewError("commitment_value must be > 0").
			WithHint("Provide a positive decimal value for commitment_value").
			Mark(ierr.ErrValidation)
	}
	// Overage factor is required and must be at least 1.0. Exactly 1.0 means
	// usage beyond the commitment bills at the base rate (no premium), which is
	// a valid bucket configuration.
	if b.OverageFactor == nil {
		return ierr.NewError("overage_factor is required").
			WithHint("Specify an overage_factor of 1.0 or greater on every bucket").
			Mark(ierr.ErrValidation)
	}
	if b.OverageFactor.LessThan(decimal.NewFromInt(1)) {
		return ierr.NewError("overage_factor must be at least 1.0").
			WithHint("Overage factor determines the multiplier for usage beyond the bucket commitment").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// WindowCapacity reports reserved and unused capacity in the commitment's native units.
type WindowCapacity struct {
	// AllocatedCommitmentCost is the share of scheduled and invoiced instalments for this capacity. It is excluded from billed cost.
	AllocatedCommitmentCost decimal.Decimal `json:"allocated_commitment_cost,omitzero" swaggertype:"string"`
	// Idle allocation follows period weights when analytics groups the remaining capacity.
	AllocatedIdleCost decimal.Decimal `json:"-" swaggerignore:"true"`
	CommittedQuantity decimal.Decimal `json:"committed_quantity,omitzero" swaggertype:"string"`
	UnusedQuantity    decimal.Decimal `json:"unused_quantity,omitzero" swaggertype:"string"`
	CommittedAmount   decimal.Decimal `json:"committed_amount,omitzero" swaggertype:"string"`
	UnusedAmount      decimal.Decimal `json:"unused_amount,omitzero" swaggertype:"string"`
}

// AddCapacity combines allocations without mixing money and usage units.
func (wc WindowCapacity) AddCapacity(other WindowCapacity) WindowCapacity {
	return WindowCapacity{
		AllocatedCommitmentCost: wc.AllocatedCommitmentCost.Add(other.AllocatedCommitmentCost),
		AllocatedIdleCost:       wc.AllocatedIdleCost.Add(other.AllocatedIdleCost),
		CommittedQuantity:       wc.CommittedQuantity.Add(other.CommittedQuantity),
		UnusedQuantity:          wc.UnusedQuantity.Add(other.UnusedQuantity),
		CommittedAmount:         wc.CommittedAmount.Add(other.CommittedAmount),
		UnusedAmount:            wc.UnusedAmount.Add(other.UnusedAmount),
	}
}

// CommitmentInfo holds information about a commitment. Each commitment version fills only its own fields and zero
// values are omitted: Quantity, Duration and OverageFactor are v1 line-item settings, the computed quantities are v2.
type CommitmentInfo struct {
	Type CommitmentType `json:"type"`
	// Amount is the commitment amount (v1), or computed_commitment_utilized_amount + computed_true_up_amount (v2).
	Amount        decimal.Decimal  `json:"amount,omitzero" swaggertype:"string"`
	Quantity      decimal.Decimal  `json:"quantity,omitzero" swaggertype:"string"` // Only used for quantity-based commitments
	Duration      BillingPeriod    `json:"duration,omitempty"`
	OverageFactor *decimal.Decimal `json:"overage_factor,omitempty" swaggertype:"string"`
	TrueUpEnabled bool             `json:"true_up_enabled"`
	IsWindowed    bool             `json:"is_windowed"`
	// total_cost = computed_commitment_utilized_amount + computed_overage_amount + computed_true_up_amount
	ComputedTrueUpAmount             decimal.Decimal `json:"computed_true_up_amount,omitzero" swaggertype:"string"`
	ComputedOverageAmount            decimal.Decimal `json:"computed_overage_amount,omitzero" swaggertype:"string"`
	ComputedCommitmentUtilizedAmount decimal.Decimal `json:"computed_commitment_utilized_amount,omitzero" swaggertype:"string"`
	// Usage units behind the computed amounts: usage a billing-terms commitment covers counts as utilized at no
	// charge, and a quantity commitment's true-up counts its unused units.
	ComputedCommitmentUtilizedQuantity decimal.Decimal `json:"computed_commitment_utilized_quantity,omitzero" swaggertype:"string"`
	WindowCapacity
	ComputedOverageQuantity decimal.Decimal `json:"computed_overage_quantity,omitzero" swaggertype:"string"`
	ComputedTrueUpQuantity  decimal.Decimal `json:"computed_true_up_quantity,omitzero" swaggertype:"string"`
}

// DefaultOverageFactor returns the overage factor applied when a commitment is
// configured without an explicit one. 1.0 means usage beyond the commitment
// bills at the base rate (no premium), which matches the API contract where
// overage_factor / commitment_overage_factor are optional fields.
func DefaultOverageFactor() *decimal.Decimal {
	f := decimal.NewFromInt(1)
	return &f
}
