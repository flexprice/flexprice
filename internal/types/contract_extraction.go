package types

import (
	"encoding/json"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

type ContractExtractionStatus string

const (
	ContractExtractionStatusPending    ContractExtractionStatus = "pending"
	ContractExtractionStatusProcessing ContractExtractionStatus = "processing"
	ContractExtractionStatusCompleted  ContractExtractionStatus = "completed"
	ContractExtractionStatusFailed     ContractExtractionStatus = "failed"
)

// ContractChargeKind is the kind of a fixed charge read from a contract.
type ContractChargeKind string

const (
	ContractChargeKindRecurringFixed ContractChargeKind = "recurring_fixed"
	ContractChargeKindOneTime        ContractChargeKind = "one_time"
)

func (k ContractChargeKind) Validate() error {
	return validateEnum("kind", k, []ContractChargeKind{
		ContractChargeKindRecurringFixed,
		ContractChargeKindOneTime,
	})
}

// ContractReviewStep is a stage of the contract review.
type ContractReviewStep string

const (
	ContractReviewStepOverview  ContractReviewStep = "overview"
	ContractReviewStepProducts  ContractReviewStep = "products"
	ContractReviewStepInvoicing ContractReviewStep = "invoicing"
	ContractReviewStepRevenue   ContractReviewStep = "revenue"
)

// ContractReviewStages are the stages in the order they are reviewed.
var ContractReviewStages = []ContractReviewStep{
	ContractReviewStepOverview, ContractReviewStepProducts, ContractReviewStepInvoicing, ContractReviewStepRevenue,
}

// TODO(FLE-3155): remove these old steps once the portal saves the four stages above.
const (
	ContractReviewStepCustomer ContractReviewStep = "customer"
	ContractReviewStepCharges  ContractReviewStep = "charges"
	ContractReviewStepPromises ContractReviewStep = "promises"
	ContractReviewStepTerms    ContractReviewStep = "terms"
)

func (s ContractReviewStep) Validate() error {
	switch s {
	case ContractReviewStepOverview, ContractReviewStepProducts, ContractReviewStepInvoicing, ContractReviewStepRevenue,
		ContractReviewStepCustomer, ContractReviewStepCharges, ContractReviewStepPromises, ContractReviewStepTerms:
		return nil
	}
	return ierr.NewError("unknown review step").
		WithHint("The step must be overview, products, invoicing or revenue").
		WithReportableDetails(map[string]any{"step": s}).
		Mark(ierr.ErrValidation)
}

// ContractValidationType is why a contract can't be created yet.
type ContractValidationType string

const (
	// ContractValidationNeedsReview is a value to confirm or change.
	ContractValidationNeedsReview ContractValidationType = "needs_review"
	// ContractValidationInvalid is a value creation would refuse.
	ContractValidationInvalid ContractValidationType = "invalid"
)

// ContractReviewChoice is whether the reviewer picked an existing customer or product, or a new one.
type ContractReviewChoice string

const (
	ContractReviewChoiceExisting ContractReviewChoice = "existing"
	ContractReviewChoiceNew      ContractReviewChoice = "new"
)

type ContractPromiseKind string

const ContractPromiseKindFixed ContractPromiseKind = "fixed"

// ContractServiceDurationUnit is the unit of a revenue line's service duration.
type ContractServiceDurationUnit string

const (
	ContractServiceDurationDay   ContractServiceDurationUnit = "day"
	ContractServiceDurationMonth ContractServiceDurationUnit = "month"
	ContractServiceDurationYear  ContractServiceDurationUnit = "year"
)

// ContractCustomerMatchStatus is how well an existing customer matches the one named in a contract.
type ContractCustomerMatchStatus string

const (
	ContractCustomerMatchPending     ContractCustomerMatchStatus = "pending"
	ContractCustomerMatchExisting    ContractCustomerMatchStatus = "existing"
	ContractCustomerMatchPossible    ContractCustomerMatchStatus = "possible"
	ContractCustomerMatchNew         ContractCustomerMatchStatus = "new"
	ContractCustomerMatchUnavailable ContractCustomerMatchStatus = "unavailable"
)

// ContractProductMatchStatus is how well existing products match a charge.
type ContractProductMatchStatus string

const (
	ContractProductMatchMatched     ContractProductMatchStatus = "matched"
	ContractProductMatchPossible    ContractProductMatchStatus = "possible"
	ContractProductMatchNew         ContractProductMatchStatus = "new"
	ContractProductMatchUnavailable ContractProductMatchStatus = "unavailable"
)

// ContractProductMatchReason is why a product is suggested for a charge.
type ContractProductMatchReason string

const (
	ContractProductMatchReasonExactName   ContractProductMatchReason = "exact_name"
	ContractProductMatchReasonLookupKey   ContractProductMatchReason = "lookup_key"
	ContractProductMatchReasonSimilarName ContractProductMatchReason = "similar_name"
)

type ContractDocument struct {
	Key       string `json:"key"`
	FileName  string `json:"file_name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// ContractJSON is a stored JSON document on a contract (the extraction or the review). It is opaque
// so Ent stores it unchanged and generates no slice-append API for it.
type ContractJSON struct {
	raw json.RawMessage
}

func NewContractJSON(raw json.RawMessage) *ContractJSON {
	if len(raw) == 0 {
		return nil
	}
	return &ContractJSON{raw: raw}
}

func (e *ContractJSON) Raw() json.RawMessage {
	if e == nil {
		return nil
	}
	return e.raw
}

func (e ContractJSON) MarshalJSON() ([]byte, error) {
	if len(e.raw) == 0 {
		return []byte("null"), nil
	}
	return e.raw, nil
}

func (e *ContractJSON) UnmarshalJSON(data []byte) error {
	e.raw = append(json.RawMessage(nil), data...)
	return nil
}
