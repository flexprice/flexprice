package automation

import (
	"encoding/json"
	"time"
)

// ActionCommand carries a scoped invocation to the shared business-action executor.
type ActionCommand struct {
	Type               string          `json:"type"`
	Key                string          `json:"key"`
	Config             json.RawMessage `json:"config"`
	CustomerID         string          `json:"customer_id,omitempty"`
	ExternalCustomerID string          `json:"external_customer_id,omitempty"`
	Name               string          `json:"name,omitempty"`
	Email              string          `json:"email,omitempty"`
	EventTimestamp     *time.Time      `json:"event_timestamp,omitempty"`
}

// ActionResult references the owning service's durable resource and typed result.
type ActionResult struct {
	ResourceID   string          `json:"resource_id"`
	ResourceType string          `json:"resource_type"`
	Payload      json.RawMessage `json:"payload"`
}
