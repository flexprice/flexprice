package dto

import "github.com/flexprice/flexprice/internal/types"

// CreateAnalyticsRollupConfig maps up to eight ClickHouse columns to distinct event properties.
type CreateAnalyticsRollupConfig struct {
	PropertyMappings []types.PropertyMapping `json:"property_mappings" binding:"required"`
}
