package dto

import "github.com/flexprice/flexprice/internal/types"

type UsageExpand string

type UsageAnalyticsRequest struct {
	Expand []UsageExpand `json:"expand,omitempty"` // want "warning: CL012: .*UsageExpand.*types.ExpandableField"
}

type Expansion = types.ExpandableField
type LocalExpansion = UsageExpand

type SearchFilter struct {
	Fields *[]*LocalExpansion `json:"-" form:"expand"` // want "warning: CL012: .*UsageExpand.*types.ExpandableField"
}

type SearchRequest struct {
	Expand  []Expansion  `json:"expand"`
	Options types.Expand `form:"expand"`
	Include bool         `json:"include"`
	IDs     []string     `form:"include"`
	Other   UsageExpand  `json:"expanded"`
	private UsageExpand  `json:"include"`
	Raw     Token        `json:"include"`
}

type Token string

type SearchResponse struct {
	Expand UsageExpand `json:"expand"`
}
