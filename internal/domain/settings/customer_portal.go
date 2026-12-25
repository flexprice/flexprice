package settings

import "github.com/flexprice/flexprice/internal/validator"

// CustomerPortalConfig is the top-level configuration for the customer self-service portal.
// It controls branding, section layout, and per-tab behaviour.
type CustomerPortalConfig struct {
	// Version is a user-managed schema version string (e.g. "1.0")
	Version string `json:"version,omitempty"`

	// Theme holds the visual branding colours for the portal
	Theme CustomerPortalTheme `json:"theme,omitempty"`

	// Sections defines the ordered list of navigation sections shown in the portal
	Sections []CustomerPortalSection `json:"sections,omitempty" validate:"omitempty,dive"`

	AnalyticsConfig *CustomerPortalAnalyticsConfig `json:"analytics_config,omitempty"`

	PlanChange CustomerPortalPlanChange `json:"plan_change" validate:"-"`
}

// Validate implements SettingConfig interface
func (c CustomerPortalConfig) Validate() error {
	if err := validator.ValidateRequest(c); err != nil {
		return err
	}
	return c.PlanChange.Validate()
}

// CostMetricsEnabled reports whether any enabled section contains an enabled
// metric_cards tab with show_cost_metrics turned on.
func (c CustomerPortalConfig) CostMetricsEnabled() bool {
	for _, sec := range c.Sections {
		if !sec.Enabled {
			continue
		}
		for _, tab := range sec.Tabs {
			if !tab.Enabled || tab.Type != "metric_cards" || tab.MetricCards == nil {
				continue
			}
			if tab.MetricCards.ShowCostMetrics {
				return true
			}
		}
	}
	return false
}

// CustomerPortalAnalyticsConfig holds analytics settings for the portal
type CustomerPortalAnalyticsConfig struct {
	UsageProperties *CustomerPortalUsageProperties `json:"usage_properties,omitempty"`
}

// CustomerPortalUsageProperties controls which event property keys portal users can group and filter by.
// Off unless Enabled. When AllowedKeys is set, only those keys are visible; HiddenKeys are always hidden.
type CustomerPortalUsageProperties struct {
	Enabled     bool     `json:"enabled"`
	AllowedKeys []string `json:"allowed_keys,omitempty"`
	HiddenKeys  []string `json:"hidden_keys,omitempty"`
}

// CustomerPortalTheme holds brand colour tokens used by the portal UI
type CustomerPortalTheme struct {
	PrimaryColor   string `json:"primary_color,omitempty"`
	SecondaryColor string `json:"secondary_color,omitempty"`
	TertiaryColor  string `json:"tertiary_color,omitempty"`
}

// CustomerPortalSection represents a top-level navigation section in the portal
type CustomerPortalSection struct {
	ID      string              `json:"id" validate:"required"`
	Label   string              `json:"label,omitempty"`
	Enabled bool                `json:"enabled"`
	Order   int                 `json:"order,omitempty"`
	Tabs    []CustomerPortalTab `json:"tabs,omitempty" validate:"omitempty,dive"`
}

// CustomerPortalTab represents a single tab within a portal section
type CustomerPortalTab struct {
	ID          string                     `json:"id" validate:"required"`
	Type        string                     `json:"type" validate:"required"`
	Enabled     bool                       `json:"enabled"`
	Order       int                        `json:"order,omitempty"`
	UsageGraph  *CustomerPortalUsageGraph  `json:"usage_graph,omitempty"`
	MetricCards *CustomerPortalMetricCards `json:"metric_cards,omitempty"`
}

// CustomerPortalUsageGraph holds configuration for usage_graph tab types
type CustomerPortalUsageGraph struct {
	DatePresets          []string `json:"date_presets,omitempty"`
	DefaultPreset        string   `json:"default_preset,omitempty"`
	AllowCustomDateRange bool     `json:"allow_custom_date_range"`
	FeatureFilterMode    string   `json:"feature_filter_mode,omitempty"`
}

// CustomerPortalMetricCards holds configuration for metric_cards tab types
type CustomerPortalMetricCards struct {
	ShowCostMetrics   bool `json:"show_cost_metrics"`
	ShowCustomMetrics bool `json:"show_custom_metrics"`
	ShowRevenueMetric bool `json:"show_revenue_metric"`
}

func DefaultCustomerPortalConfig() CustomerPortalConfig {
	return CustomerPortalConfig{
		Version: "1.0",
		Theme:   CustomerPortalTheme{},
		Sections: []CustomerPortalSection{
			{
				ID: "usage", Label: "Usage", Enabled: true, Order: 1,
				Tabs: []CustomerPortalTab{
					{
						ID: "1", Type: "metric_cards", Order: 1, Enabled: true,
						MetricCards: &CustomerPortalMetricCards{
							ShowCostMetrics:   false,
							ShowCustomMetrics: true,
							ShowRevenueMetric: true,
						},
					},
					{
						ID: "2", Type: "usage_graph", Order: 2, Enabled: true,
						UsageGraph: &CustomerPortalUsageGraph{
							DatePresets:          []string{"today", "last_7_days", "last_30_days", "current_month", "last_month"},
							DefaultPreset:        "last_7_days",
							FeatureFilterMode:    "inc",
							AllowCustomDateRange: true,
						},
					},
					{ID: "4", Type: "current_usage", Order: 3, Enabled: true},
					{ID: "3", Type: "usage_breakdown", Order: 4, Enabled: true},
				},
			},
			{
				ID: "credits", Label: "Credits", Enabled: true, Order: 2,
				Tabs: []CustomerPortalTab{
					{ID: "6", Type: "wallet_balance", Order: 1, Enabled: true},
					{ID: "7", Type: "wallet_transactions", Order: 2, Enabled: true},
				},
			},
			{
				ID: "invoices", Label: "Invoices", Enabled: true, Order: 3,
				Tabs: []CustomerPortalTab{
					{ID: "8", Type: "invoices", Order: 1, Enabled: true},
				},
			},
			{
				ID: "overview", Label: "Overview", Enabled: true, Order: 4,
				Tabs: []CustomerPortalTab{
					{ID: "9", Type: "wallet_balance", Order: 1, Enabled: true},
					{ID: "10", Type: "subscriptions", Order: 2, Enabled: true},
					{
						ID: "11", Type: "usage_graph", Order: 3, Enabled: true,
						UsageGraph: &CustomerPortalUsageGraph{
							DatePresets:          []string{"last_7_days", "last_30_days"},
							DefaultPreset:        "last_7_days",
							FeatureFilterMode:    "all",
							AllowCustomDateRange: true,
						},
					},
				},
			},
		},
		PlanChange: DefaultCustomerPortalPlanChange(),
	}
}
