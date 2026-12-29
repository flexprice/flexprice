package dto

// CreateAnalyticsRollupConfig maps fixed slots property_1 through property_8 to event property names.
type CreateAnalyticsRollupConfig struct {
	PropertySlots map[string]string `json:"property_slots" binding:"required"`
}
