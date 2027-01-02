package types

// PropertyMapping identifies the event property stored in a ClickHouse column.
type PropertyMapping struct {
	Column        string `json:"column" example:"property_1"`
	EventProperty string `json:"event_property" example:"project_id"`
}
