package models

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// ProductMoveWorkflowInput carries the product saved on the items to their prices, past invoices and revenue.
// FromProductID and ChangedItemID are set on a change, which has exactly one item.
type ProductMoveWorkflowInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	UserID        string `json:"user_id"`
	ProductID     string `json:"product_id"`
	FromProductID string `json:"from_product_id,omitempty"`
	// ChangedItemID keys the run, so a second change of the item is refused while one runs.
	ChangedItemID string   `json:"changed_item_id,omitempty"`
	FeatureIDs    []string `json:"feature_ids,omitempty"`
	PriceIDs      []string `json:"price_ids,omitempty"`
	CommitmentIDs []string `json:"commitment_ids,omitempty"`
}

func (i *ProductMoveWorkflowInput) Validate() error {
	if i.TenantID == "" || i.EnvironmentID == "" {
		return ierr.NewError("tenant ID and environment ID are required").
			WithHint("Tenant ID and environment ID are required").
			Mark(ierr.ErrValidation)
	}
	if i.ProductID == "" || len(i.FeatureIDs)+len(i.PriceIDs)+len(i.CommitmentIDs) == 0 {
		return ierr.NewError("a product and an item are required").
			WithHint("Provide a product and at least one feature, price or commitment").
			Mark(ierr.ErrValidation)
	}
	return nil
}
