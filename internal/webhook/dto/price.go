package webhookDto

import "github.com/flexprice/flexprice/internal/types"

// InternalPriceSyncEvent is emitted when a plan or addon price sync modifies subscription line items.
type InternalPriceSyncEvent struct {
	EntityType types.SystemEntityType `json:"entity_type"`
	EntityID   string                 `json:"entity_id"`
}

// InternalPriceProductAssignedEvent is emitted when a price's product_id is set for the first time.
type InternalPriceProductAssignedEvent struct {
	PriceID    string                `json:"price_id"`
	EntityType types.PriceEntityType `json:"entity_type"`
	EntityID   string                `json:"entity_id"`
	ProductID  string                `json:"product_id"`
}
