package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateProductRequest represents the request to create a product
type CreateProductRequest struct {
	Name        string `json:"name" validate:"required"`
	LookupKey   string `json:"lookup_key" validate:"required"`
	Description string `json:"description"`
}

func (r *CreateProductRequest) Validate() error {
	return validator.ValidateRequest(r)
}

func (r *CreateProductRequest) ToProduct() *product.Product {
	now := clock.Now()
	return product.NewBuilder(nil).
		WithID(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRODUCT)).
		WithName(r.Name).
		WithDescription(r.Description).
		WithLookupKey(r.LookupKey).
		WithStatus(types.StatusPublished).
		WithCreatedAt(now).
		WithUpdatedAt(now).
		Build()
}

// UpdateProductRequest represents the request to update a product
type UpdateProductRequest struct {
	ProductID   string  `json:"-"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
}

func (r *UpdateProductRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ProductItemsRequest lists the items an assign or change request gives the product to; a change takes one item.
type ProductItemsRequest struct {
	ProductID     string   `json:"-"`
	FeatureIDs    []string `json:"feature_ids,omitempty"`
	PriceIDs      []string `json:"price_ids,omitempty"`
	CommitmentIDs []string `json:"commitment_ids,omitempty"`
	// Preview returns what would move and changes nothing.
	Preview bool `json:"preview,omitempty"`
}

// ProductItemsResponse has the workflow that moves the items' past invoices and revenue, or for a preview what it would
// move.
type ProductItemsResponse struct {
	WorkflowID string            `json:"workflow_id,omitempty"`
	Movements  *ProductMovements `json:"movements,omitempty"`
}

// ProductMovements is what takes the new product: current prices, their overrides, invoices with a line that has an amount,
// and active subscriptions, whose next invoices use it.
type ProductMovements struct {
	Prices              ProductMovementItems `json:"prices"`
	Overrides           ProductMovementItems `json:"overrides"`
	DraftInvoices       ProductMovementItems `json:"draft_invoices"`
	FinalizedInvoices   ProductMovementItems `json:"finalized_invoices"`
	ActiveSubscriptions ProductMovementItems `json:"active_subscriptions"`
	// KeptContractPrices are the prices of a contract's subscription, which keep the product they were signed with.
	KeptContractPrices ProductMovementItems `json:"kept_contract_prices"`
}

// ProductMovementItems is how many items of one kind move, with the IDs of the first 100.
type ProductMovementItems struct {
	Total int      `json:"total"`
	IDs   []string `json:"ids"`
}

// ProductResponse represents the product response
type ProductResponse struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	LookupKey   string       `json:"lookup_key"`
	Status      types.Status `json:"status"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`

	// ReferenceCounts is set only when the request expands reference_counts.
	ReferenceCounts *ProductReferenceCounts `json:"reference_counts,omitempty"`
	// References is set only when the request expands references.
	References *ProductReferences `json:"references,omitempty"`
}

// ProductReferenceCounts is how many published items use a product. Prices leave out ended prices, subscription
// overrides of a plan or add-on price, and prices of a contract's subscription.
type ProductReferenceCounts struct {
	Contracts   int `json:"contracts"`
	Features    int `json:"features"`
	Prices      int `json:"prices"`
	Commitments int `json:"commitments"`
}

// ProductReferences is the first page of each search that lists what uses a product, with its total. Subscription prices
// are those made directly on one subscription; overrides are counted on the plan or add-on price they follow,
// and those of a contract's subscription are left out, since the contract is listed.
type ProductReferences struct {
	Contracts          *ListContractsResponse   `json:"contracts"`
	Features           *ListFeaturesResponse    `json:"features"`
	PlanPrices         *ListPricesResponse      `json:"plan_prices"`
	AddonPrices        *ListPricesResponse      `json:"addon_prices"`
	SubscriptionPrices *ListPricesResponse      `json:"subscription_prices"`
	Commitments        *ListCommitmentsResponse `json:"commitments"`
}

func NewProductResponse(p *product.Product) *ProductResponse {
	if p == nil {
		return nil
	}
	return &ProductResponse{
		ID:          p.ID(),
		Name:        p.Name(),
		Description: p.Description(),
		LookupKey:   p.LookupKey(),
		Status:      p.Status(),
		CreatedAt:   p.CreatedAt(),
		UpdatedAt:   p.UpdatedAt(),
	}
}

// ListProductsResponse represents the response for listing products
type ListProductsResponse = types.ListResponse[*ProductResponse] // @name ListProductsResponse
