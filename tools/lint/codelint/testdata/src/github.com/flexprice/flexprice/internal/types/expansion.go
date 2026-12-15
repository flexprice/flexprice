package types

type ExpandableField string

const ExpandSummary ExpandableField = "summary"

type Expand struct{}

type TransactionListInclude string

const TransactionListIncludeSummary TransactionListInclude = "summary"

type TransactionFilter struct {
	Include TransactionListInclude `form:"include" json:"include,omitempty"` // want "warning: CL012: .*TransactionListInclude.*types.ExpandableField"
	Expand  []ExpandableField      `json:"expand"`
}
