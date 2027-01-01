package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// SystemEntityType represents the type of entity for system events
type SystemEntityType string

const (
	SystemEntityTypeFeature         SystemEntityType = "feature"
	SystemEntityTypeCustomer        SystemEntityType = "customer"
	SystemEntityTypePlan            SystemEntityType = "plan"
	SystemEntityTypePlanVersion     SystemEntityType = "plan_version"
	SystemEntityTypeAddon           SystemEntityType = "addon"
	SystemEntityTypeSubscription    SystemEntityType = "subscription"
	SystemEntityTypeInvoice         SystemEntityType = "invoice"
	SystemEntityTypePayment         SystemEntityType = "payment"
	SystemEntityTypeCreditNote      SystemEntityType = "credit_note"
	SystemEntityTypeRefund          SystemEntityType = "refund"
	SystemEntityTypeBankTransaction SystemEntityType = "bank_transaction"
	SystemEntityTypeAlias           SystemEntityType = "alias"
	SystemEntityTypeWallet          SystemEntityType = "wallet"
	SystemEntityTypeEntitlement     SystemEntityType = "entitlement"
	SystemEntityTypeCheckoutSession SystemEntityType = "checkout_session"
	SystemEntityTypePaymentMethod   SystemEntityType = "payment_method"
	SystemEntityTypePrice           SystemEntityType = "price"
	SystemEntityTypeProduct         SystemEntityType = "product"
	SystemEntityTypeEvent           SystemEntityType = "event"
	SystemEntityTypeCommitment      SystemEntityType = "commitment"

	SystemEntityTypeBillingTerm       SystemEntityType = "billing_term"
	SystemEntityTypeBillingInstalment SystemEntityType = "billing_instalment"
	SystemEntityTypeContract          SystemEntityType = "contract"

	SystemEntityTypeWorkflowRun SystemEntityType = "workflow_run"
)

func (t SystemEntityType) ValidateEmailAutoSend() error {
	return validateEnum("auto_send.entities", t, []SystemEntityType{SystemEntityTypeInvoice})
}

type EntityCreationStatus string

const (
	EntityCreationStatusCreated             EntityCreationStatus = "created"
	EntityCreationStatusSuperseded          EntityCreationStatus = "superseded"
	EntityCreationStatusFailedAlreadyExists EntityCreationStatus = "failed_already_exists"
)

type OnExistingEntityPolicy string

const (
	OnExistingEntityPolicyReject    OnExistingEntityPolicy = "reject"
	OnExistingEntityPolicySupersede OnExistingEntityPolicy = "supersede"
)

func (s EntityCreationStatus) String() string { return string(s) }

func (p OnExistingEntityPolicy) String() string { return string(p) }

func (p OnExistingEntityPolicy) Validate() error {
	allowed := []OnExistingEntityPolicy{
		OnExistingEntityPolicyReject,
		OnExistingEntityPolicySupersede,
	}
	if p != "" && !lo.Contains(allowed, p) {
		return ierr.NewError("invalid on existing entity policy").
			WithHint("Allowed values: reject, supersede").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}
