package dto

// CreateAnalyticsRollupConfig maps fixed slots f1 through f8 to event property names.
type CreateAnalyticsRollupConfig struct {
	Enabled       bool              `json:"enabled"`
	PropertySlots map[string]string `json:"property_slots" binding:"required"`
}

// UpdateAnalyticsRollupConfig replaces the configuration at the supplied version.
type UpdateAnalyticsRollupConfig struct {
	CreateAnalyticsRollupConfig
	Version int64 `json:"version" binding:"required,min=1"`
}
