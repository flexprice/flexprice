package events

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
)

// Event represents the base event structure
type Event struct {
	// Unique identifier for the event
	ID string `json:"id" ch:"id" validate:"required"`

	// Tenant identifier
	TenantID string `json:"tenant_id" ch:"tenant_id" validate:"required"`

	// Environment identifier
	EnvironmentID string `json:"environment_id" ch:"environment_id"`

	// Event name is an identifier for the event and will be used for filtering and aggregation
	EventName string `json:"event_name" ch:"event_name" validate:"required"`

	// Additional properties
	Properties map[string]interface{} `json:"properties" ch:"properties"`

	// Source of the event
	Source string `json:"source" ch:"source"`

	// Timestamps
	Timestamp time.Time `json:"timestamp" ch:"timestamp,timezone('UTC')" validate:"required"`

	// IngestedAt is the time the event was ingested into the database and it is automatically set to the current time
	// at the clickhouse server level and is not required to be set by the caller
	IngestedAt time.Time `json:"ingested_at" ch:"ingested_at,timezone('UTC')"`

	// Subject identifiers - at least one is required
	// CustomerID is the identifier of the customer in Flexprice's system
	CustomerID string `json:"customer_id" ch:"customer_id"`

	// ExternalCustomerID is the identifier of the customer in the external system ex Customer DB or Stripe
	ExternalCustomerID string `json:"external_customer_id" ch:"external_customer_id"`

	ForceReprocess bool `json:"-" ch:"-"` // if true, the event will be reprocessed even if it has already been processed
}

// RawEvent represents a raw event from the raw_events table
type RawEvent struct {
	ID                 string    `json:"id" ch:"id"`
	TenantID           string    `json:"tenant_id" ch:"tenant_id"`
	EnvironmentID      string    `json:"environment_id" ch:"environment_id"`
	ExternalCustomerID string    `json:"external_customer_id" ch:"external_customer_id"`
	EventName          string    `json:"event_name" ch:"event_name"`
	Source             *string   `json:"source" ch:"source"`
	Payload            string    `json:"payload" ch:"payload"`
	Field1             *string   `json:"field1" ch:"field1"`
	Field2             *string   `json:"field2" ch:"field2"`
	Field3             *string   `json:"field3" ch:"field3"`
	Field4             *string   `json:"field4" ch:"field4"`
	Field5             *string   `json:"field5" ch:"field5"`
	Field6             *string   `json:"field6" ch:"field6"`
	Field7             *string   `json:"field7" ch:"field7"`
	Field8             *string   `json:"field8" ch:"field8"`
	Field9             *string   `json:"field9" ch:"field9"`
	Field10            *string   `json:"field10" ch:"field10"`
	Timestamp          time.Time `json:"timestamp" ch:"timestamp,timezone('UTC')"`
	IngestedAt         time.Time `json:"ingested_at" ch:"ingested_at,timezone('UTC')"`
	Version            uint64    `json:"version" ch:"version"`
	Sign               int8      `json:"sign" ch:"sign"`
}

// KeysetCursor holds the pagination position for keyset-based pagination.
// The caller passes this back on the next request to continue from where
// the previous batch left off.
type KeysetCursor struct {
	LastTimestamp time.Time // Timestamp of the last row in the previous batch
	LastID        string    // ID of the last row in the previous batch
}

// FindRawEventsParams contains parameters for finding raw events
type FindRawEventsParams struct {
	ExternalCustomerIDs []string      // Optional filter by external customer IDs
	EventNames          []string      // Optional filter by event names
	StartTime           time.Time     // Optional filter by start time
	EndTime             time.Time     // Optional filter by end time
	BatchSize           int           // Number of events to return per batch
	Offset              int           // Offset for pagination (OFFSET/LIMIT approach)
	EventIDs            []string      // Optional filter by specific event IDs
	KeysetCursor        *KeysetCursor // Optional cursor for keyset pagination (used by FindUnprocessedRawEvents)
}

// ReprocessRawEventsParams contains parameters for raw event reprocessing
type ReprocessRawEventsParams struct {
	ExternalCustomerIDs []string  // Filter by external customer IDs (optional)
	EventNames          []string  // Filter by event names (optional)
	StartTime           time.Time // Filter by start time (optional)
	EndTime             time.Time // Filter by end time (optional)
	BatchSize           int       // Number of events to process per batch (default 1000)
	EventIDs            []string  // Filter by specific event IDs (optional)
	UseUnprocessed      bool      // When true, use FindUnprocessedRawEvents instead of FindRawEvents
}

// NewEvent creates a new event with defaults
func NewEvent(
	eventName, tenantID, externalCustomerID string, // primary keys
	properties map[string]interface{},
	timestamp time.Time,
	eventID, customerID, source string,
	environmentID string, // Add environmentID parameter
) *Event {
	if eventID == "" {
		eventID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT)
	}

	now := clock.Now()

	if timestamp.IsZero() {
		timestamp = now
	} else {
		timestamp = timestamp.UTC()
	}

	return &Event{
		ID:                 eventID,
		TenantID:           tenantID,
		CustomerID:         customerID,
		ExternalCustomerID: externalCustomerID,
		Source:             source,
		EventName:          strings.TrimSpace(eventName),
		Timestamp:          timestamp,
		Properties:         properties,
		EnvironmentID:      environmentID,
	}
}

// Validate validates the event
func (e *Event) Validate() error {
	if e.CustomerID == "" && e.ExternalCustomerID == "" {
		return ierr.NewError("customer_id or external_customer_id is required").
			WithHint("Customer ID or external customer ID is required").
			Mark(ierr.ErrValidation)
	}

	return validator.ValidateRequest(e)
}

// MatchesExclusion compares strings directly and other values as stored in
// events.properties, matching ClickHouse JSONExtractString and JSONExtractRaw.
func (e *Event) MatchesExclusion(key string, values []string) bool {
	value, exists := e.Properties[key]
	if !exists {
		return false
	}
	text, ok := value.(string)
	if !ok {
		encoded, err := json.Marshal(value)
		if err != nil {
			return false
		}
		text = string(encoded)
	}
	return slices.Contains(values, text)
}
