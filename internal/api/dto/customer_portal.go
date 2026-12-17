package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// PortalAnalyticsRequest represents a request for usage analytics from the customer portal
// The ExternalCustomerID is implicitly derived from the authentication context
type PortalAnalyticsRequest struct {
	FeatureIDs      []string            `json:"feature_ids,omitempty" example:"feat_123,feat_456"`
	Sources         []string            `json:"sources,omitempty" example:"api,web"`
	StartTime       time.Time           `json:"start_time,omitempty" example:"2024-01-01T00:00:00Z"`
	EndTime         time.Time           `json:"end_time,omitempty" example:"2024-01-31T23:59:59Z"`
	GroupBy         []string            `json:"group_by,omitempty" example:"source,feature_id"`
	WindowSize      types.WindowSize    `json:"window_size,omitempty" example:"DAY"`
	Expand          []string            `json:"expand,omitempty" example:"price,meter,feature"`
	PropertyFilters map[string][]string `json:"property_filters,omitempty"`
}

// ToInternalRequest converts the portal analytics request to an internal GetUsageAnalyticsRequest
// with the customer ID injected from the authentication context
func (r *PortalAnalyticsRequest) ToInternalRequest(externalCustomerID string) *GetUsageAnalyticsRequest {
	return &GetUsageAnalyticsRequest{
		ExternalCustomerID: externalCustomerID,
		FeatureIDs:         r.FeatureIDs,
		Sources:            r.Sources,
		StartTime:          r.StartTime,
		EndTime:            r.EndTime,
		GroupBy:            r.GroupBy,
		WindowSize:         r.WindowSize,
		Expand:             r.Expand,
		PropertyFilters:    r.PropertyFilters,
	}
}

// PortalCostAnalyticsRequest represents a request for cost analytics from the customer portal
// The ExternalCustomerID is implicitly derived from the authentication context
type PortalCostAnalyticsRequest struct {
	FeatureIDs []string  `json:"feature_ids,omitempty" example:"feat_123,feat_456"`
	StartTime  time.Time `json:"start_time" binding:"required" example:"2024-01-01T00:00:00Z"`
	EndTime    time.Time `json:"end_time" binding:"required" example:"2024-01-31T23:59:59Z"`
	// Expand specifies which related entities to include. Supported values: "meter", "price"
	Expand []string `json:"expand,omitempty" example:"meter,price"`
	// PropertyFilters filters usage events by property key and values, e.g. {"region": ["us-east-1"]}
	PropertyFilters map[string][]string `json:"property_filters,omitempty"`
}

// ToInternalRequest converts the portal cost analytics request to an internal GetCostAnalyticsRequest
// with the customer ID injected from the authentication context. Expand is intentionally omitted so
// internal meter and price objects are never loaded for portal callers.
func (r *PortalCostAnalyticsRequest) ToInternalRequest(externalCustomerID string) *GetCostAnalyticsRequest {
	return &GetCostAnalyticsRequest{
		ExternalCustomerID: externalCustomerID,
		FeatureIDs:         r.FeatureIDs,
		StartTime:          r.StartTime,
		EndTime:            r.EndTime,
		PropertyFilters:    r.PropertyFilters,
	}
}

// PortalCostAnalyticsResponse is the end-customer projection of GetDetailedCostAnalyticsResponse.
// It omits tenant-internal margin, ROI, and costsheet metadata so end customers only see
// cost and revenue figures for their own usage.
type PortalCostAnalyticsResponse struct {
	CostAnalytics         []PortalCostAnalyticItem `json:"cost_analytics"`
	TotalRevenue          decimal.Decimal          `json:"total_revenue" swaggertype:"string"`
	TotalCost             decimal.Decimal          `json:"total_cost" swaggertype:"string"`
	CostUnavailableReason string                   `json:"cost_unavailable_reason,omitempty"`
	Currency              string                   `json:"currency"`
	StartTime             time.Time                `json:"start_time"`
	EndTime               time.Time                `json:"end_time"`
}

// PortalCostAnalyticItem is the end-customer projection of CostAnalyticItem,
// omitting internal meter, price, source, and costsheet fields.
type PortalCostAnalyticItem struct {
	CustomerID         string            `json:"customer_id,omitempty"`
	ExternalCustomerID string            `json:"external_customer_id,omitempty"`
	Properties         map[string]string `json:"properties,omitempty"`
	TotalCost          decimal.Decimal   `json:"total_cost" swaggertype:"string"`
	TotalQuantity      decimal.Decimal   `json:"total_quantity" swaggertype:"string"`
	TotalEvents        int64             `json:"total_events"`
	CostByPeriod       []CostPoint       `json:"cost_by_period,omitempty"`
	Currency           string            `json:"currency"`
}

// NewPortalCostAnalyticsResponse projects an internal detailed cost analytics response
// into the customer-portal-safe DTO.
func NewPortalCostAnalyticsResponse(resp *GetDetailedCostAnalyticsResponse) *PortalCostAnalyticsResponse {
	items := make([]PortalCostAnalyticItem, 0, len(resp.CostAnalytics))
	for _, item := range resp.CostAnalytics {
		items = append(items, PortalCostAnalyticItem{
			CustomerID:         item.CustomerID,
			ExternalCustomerID: item.ExternalCustomerID,
			Properties:         item.Properties,
			TotalCost:          item.TotalCost,
			TotalQuantity:      item.TotalQuantity,
			TotalEvents:        item.TotalEvents,
			CostByPeriod:       item.CostByPeriod,
			Currency:           item.Currency,
		})
	}
	return &PortalCostAnalyticsResponse{
		CostAnalytics:         items,
		TotalRevenue:          resp.TotalRevenue,
		TotalCost:             resp.TotalCost,
		CostUnavailableReason: resp.CostUnavailableReason,
		Currency:              resp.Currency,
		StartTime:             resp.StartTime,
		EndTime:               resp.EndTime,
	}
}

// PortalPropertyKeysRequest asks for the property keys in the portal customer's usage
type PortalPropertyKeysRequest struct {
	FeatureIDs []string  `json:"feature_ids,omitempty" example:"feat_123,feat_456"`
	StartTime  time.Time `json:"start_time" binding:"required" example:"2024-01-01T00:00:00Z"`
	EndTime    time.Time `json:"end_time" binding:"required" example:"2024-01-31T23:59:59Z"`
}

// PortalPropertyValuesRequest asks for one property key's values in the portal customer's usage
type PortalPropertyValuesRequest struct {
	PortalPropertyKeysRequest
	Key    string `json:"key" binding:"required" example:"region"`
	Prefix string `json:"prefix,omitempty" example:"us-"`
	Limit  int    `json:"limit,omitempty" binding:"omitempty,min=1,max=200" example:"50"`
}

// PortalPaginatedRequest represents a paginated request from the customer portal
type PortalPaginatedRequest struct {
	Page  int `form:"page" json:"page" example:"1"`
	Limit int `form:"limit" json:"limit" example:"20"`
}

// PortalBrandingResponse is the issuer shown in the customer portal.
type PortalBrandingResponse struct {
	Name    string `json:"name"`
	LogoURL string `json:"logo_url,omitempty"`
	IconURL string `json:"icon_url,omitempty"`
}
