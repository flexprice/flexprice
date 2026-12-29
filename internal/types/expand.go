package types

import (
	"fmt"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// ExpandableField represents a field that can be expanded in API responses
type ExpandableField string

// Common expandable fields
const (
	ExpandPrices                    ExpandableField = "prices"
	ExpandPlan                      ExpandableField = "plan"
	ExpandMeters                    ExpandableField = "meters"
	ExpandFeatures                  ExpandableField = "features"
	ExpandPlans                     ExpandableField = "plans"
	ExpandEntitlements              ExpandableField = "entitlements"
	ExpandSchedule                  ExpandableField = "schedule"
	ExpandInvoice                   ExpandableField = "invoice"
	ExpandSubscription              ExpandableField = "subscription"
	ExpandCustomer                  ExpandableField = "customer"
	ExpandCreditNote                ExpandableField = "credit_note"
	ExpandCreditGrant               ExpandableField = "credit_grant"
	ExpandTaxApplied                ExpandableField = "tax_applied"
	ExpandTaxRate                   ExpandableField = "tax_rate"
	ExpandTaxAssociation            ExpandableField = "tax_association"
	ExpandCoupon                    ExpandableField = "coupon"
	ExpandCouponApplications        ExpandableField = "coupon_applications"
	ExpandPriceUnit                 ExpandableField = "priceunit"
	ExpandCouponAssociations        ExpandableField = "coupon_associations"
	ExpandAddons                    ExpandableField = "addons"
	ExpandGroups                    ExpandableField = "groups"
	ExpandWallet                    ExpandableField = "wallet"
	ExpandFeature                   ExpandableField = "feature"
	ExpandCreatedByUser             ExpandableField = "created_by_user"
	ExpandCreditsAvailableBreakdown ExpandableField = "credits_available_breakdown"
	ExpandSubscriptionLineItems     ExpandableField = "subscription_line_items"
	ExpandIntegrations              ExpandableField = "integrations"
	ExpandPriceSyncStatus           ExpandableField = "price_sync_status"
	ExpandVersionStatus             ExpandableField = "version_status"
	ExpandCommitments               ExpandableField = "commitments"
	ExpandInstalments               ExpandableField = "instalments"
	ExpandPayment                   ExpandableField = "payment"
	ExpandSummary                   ExpandableField = "summary"
	ExpandWorkflowDefinition        ExpandableField = "workflow_definition"
	ExpandReferenceCounts           ExpandableField = "reference_counts"
	ExpandReferences                ExpandableField = "references"
	ExpandOverrideCount             ExpandableField = "override_count"
	ExpandPriceCount                ExpandableField = "price_count"
)

// ExpandConfig defines which fields can be expanded and their nested expansions
type ExpandConfig struct {
	// AllowedFields are the fields that can be expanded at this level
	AllowedFields []ExpandableField
	// NestedExpands defines which fields can be expanded within an expanded field
	NestedExpands map[ExpandableField][]ExpandableField
}

// Common expand configurations
var (
	// PlanExpandConfig defines what can be expanded on a plan
	PlanExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandPrices, ExpandMeters, ExpandEntitlements, ExpandCreditGrant, ExpandPriceUnit, ExpandPriceSyncStatus, ExpandVersionStatus},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandPrices:          {ExpandMeters, ExpandPriceUnit, ExpandFeatures},
			ExpandEntitlements:    {ExpandFeatures},
			ExpandCreditGrant:     {ExpandFeatures},
			ExpandPriceUnit:       {},
			ExpandPriceSyncStatus: {},
			ExpandVersionStatus:   {},
		},
	}

	// PriceExpandConfig defines what can be expanded on a price
	PriceExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandMeters, ExpandPriceUnit, ExpandPlan, ExpandAddons, ExpandGroups, ExpandFeatures, ExpandOverrideCount},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandOverrideCount: {},
			ExpandMeters:        {},
			ExpandPriceUnit:     {},
			ExpandGroups:        {},
			ExpandPlan:          {},
			ExpandAddons:        {},
			ExpandFeatures:      {},
		},
	}

	// SubscriptionExpandConfig defines what can be expanded on a subscription
	SubscriptionExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandPlan, ExpandCustomer, ExpandPrices, ExpandMeters, ExpandSchedule, ExpandCouponAssociations, ExpandCoupon, ExpandSubscriptionLineItems, ExpandEntitlements, ExpandCommitments},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandPlan:                  {ExpandPrices},
			ExpandCustomer:              {},
			ExpandPrices:                {ExpandMeters},
			ExpandSchedule:              {},
			ExpandCouponAssociations:    {ExpandCoupon},
			ExpandSubscriptionLineItems: {ExpandPrices, ExpandMeters},
			ExpandEntitlements:          {},
			ExpandCommitments:           {},
		},
	}

	SubscriptionsForCustomerExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandSubscriptionLineItems, ExpandEntitlements},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandSubscriptionLineItems: {ExpandMeters},
			ExpandMeters:                {},
			ExpandEntitlements:          {},
			ExpandPlan:                  {},
			ExpandCustomer:              {},
		},
	}

	// EntitlementExpandConfig defines what can be expanded on an entitlement
	EntitlementExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandFeatures},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandFeatures: {}},
	}

	// CreditNoteExpandConfig defines what can be expanded on a credit note
	CreditNoteExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandInvoice, ExpandSubscription, ExpandCustomer},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandInvoice:      {},
			ExpandSubscription: {},
			ExpandCustomer:     {},
		},
	}

	// TaxAppliedExpandConfig defines what can be expanded on a tax applied
	TaxAppliedExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandTaxRate},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandTaxRate: {},
		},
	}

	// TaxAssociationExpandConfig defines what can be expanded on a tax association
	TaxAssociationExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandTaxRate},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandTaxRate: {},
		},
	}

	// CheckoutSessionExpandConfig defines what can be expanded on a checkout session
	CheckoutSessionExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandInvoice, ExpandPayment},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandInvoice: {},
			ExpandPayment: {},
		},
	}

	// InvoiceExpandConfig defines what can be expanded on an invoice
	InvoiceExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandSubscription, ExpandCustomer, ExpandCouponApplications, ExpandTaxApplied},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandSubscription:       {ExpandPlan},
			ExpandCustomer:           {},
			ExpandCouponApplications: {ExpandCoupon},
			ExpandTaxApplied:         {ExpandTaxRate},
		},
	}

	// AlertLogExpandConfig defines what can be expanded on an alert log
	AlertLogExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandCustomer, ExpandWallet, ExpandFeature},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandCustomer: {},
			ExpandWallet:   {},
			ExpandFeature:  {},
		},
	}

	// CustomerExpandConfig defines what can be expanded on a customer
	CustomerExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandIntegrations},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandIntegrations: {},
		},
	}

	// WalletTransactionExpandConfig defines what can be expanded on a wallet transaction
	WalletTransactionExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandCustomer, ExpandCreatedByUser, ExpandWallet},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandCustomer:      {},
			ExpandCreatedByUser: {},
			ExpandWallet:        {},
		},
	}

	// WalletBalanceExpandConfig defines what can be expanded on a wallet balance response
	WalletBalanceExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandCreditsAvailableBreakdown},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandCreditsAvailableBreakdown: {},
		},
	}

	// AddonAssociationExpandConfig defines what can be expanded on an addon association
	AddonAssociationExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandAddons, ExpandSubscription},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandAddons: {},
		},
	}

	// CouponAssociationExpandConfig defines what can be expanded on a coupon association
	CouponAssociationExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandCoupon, ExpandSubscriptionLineItems},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandCoupon:                {},
			ExpandSubscriptionLineItems: {ExpandPrices},
		},
	}

	// SubscriptionLineItemListExpandConfig defines expands for listing subscription line items (collection APIs).
	// Supports top-level prices (and nested price fields) and subscription_line_items.prices for parity with subscription expand strings.
	SubscriptionLineItemListExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandPrices, ExpandSubscriptionLineItems},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandPrices:                {ExpandMeters, ExpandPriceUnit, ExpandPlan, ExpandAddons, ExpandGroups},
			ExpandSubscriptionLineItems: {ExpandPrices},
		},
	}

	// WorkflowRunExpandConfig defines what can be expanded on a workflow run
	WorkflowRunExpandConfig = ExpandConfig{
		AllowedFields: []ExpandableField{ExpandWorkflowDefinition},
		NestedExpands: map[ExpandableField][]ExpandableField{
			ExpandWorkflowDefinition: {},
		},
	}
)

// Expand represents the expand parameter in API requests
type Expand struct {
	Fields        map[ExpandableField]bool
	NestedExpands map[ExpandableField]Expand
}

// NewExpand creates a new Expand from a comma-separated string of fields
func NewExpand(expand string) Expand {
	if expand == "" {
		return Expand{
			Fields:        make(map[ExpandableField]bool),
			NestedExpands: make(map[ExpandableField]Expand),
		}
	}

	result := Expand{
		Fields:        make(map[ExpandableField]bool),
		NestedExpands: make(map[ExpandableField]Expand),
	}

	for _, field := range strings.Split(expand, ",") {
		field = strings.TrimSpace(field)
		parts := strings.Split(field, ".")

		// Handle root level field
		rootField := ExpandableField(parts[0])
		result.Fields[rootField] = true

		// Handle nested expands
		if len(parts) > 1 {
			nested := NewExpand(strings.Join(parts[1:], ","))
			result.NestedExpands[rootField] = nested
		}
	}

	return result
}

// Has checks if a field should be expanded
func (e Expand) Has(field ExpandableField) bool {
	return e.Fields[field]
}

// GetNested returns the nested expands for a field
func (e Expand) GetNested(field ExpandableField) Expand {
	if nested, ok := e.NestedExpands[field]; ok {
		return nested
	}
	return NewExpand("")
}

// IsEmpty checks if no fields are to be expanded
func (e Expand) IsEmpty() bool {
	return len(e.Fields) == 0
}

// String returns a string representation of the expand
func (e Expand) String() string {
	var fields []string
	for field := range e.Fields {
		if nested, ok := e.NestedExpands[field]; ok && !nested.IsEmpty() {
			fields = append(fields, fmt.Sprintf("%s.%s", field, nested.String()))
		} else {
			fields = append(fields, string(field))
		}
	}
	return strings.Join(fields, ",")
}

// Validate checks if the expand request is valid according to the config
func (e Expand) Validate(config ExpandConfig) error {
	for field := range e.Fields {
		// Check if field is allowed
		allowed := false
		for _, allowedField := range config.AllowedFields {
			if field == allowedField {
				allowed = true
				break
			}
		}
		if !allowed {
			return ierr.NewError("field not allowed to be expanded").
				WithHint("Field is not allowed to be expanded").
				WithReportableDetails(
					map[string]any{
						"field": field,
					},
				).
				Mark(ierr.ErrValidation)
		}

		// Check nested expands
		if nested, ok := e.NestedExpands[field]; ok {
			allowedNested, ok := config.NestedExpands[field]
			if !ok {
				return ierr.NewError("field does not support nested expands").
					WithHint("Field does not support nested expands").
					WithReportableDetails(
						map[string]any{
							"field": field,
						},
					).
					Mark(ierr.ErrValidation)
			}

			// Create a config for nested validation
			nestedConfig := ExpandConfig{
				AllowedFields: allowedNested,
			}
			if err := nested.Validate(nestedConfig); err != nil {
				return err
			}
		}
	}
	return nil
}
