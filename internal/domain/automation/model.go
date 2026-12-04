package automation

import (
	"context"
	"encoding/json"
	"time"
)

// Schedule defines calendar evaluation independent of action handlers.
type Schedule struct {
	Frequency string `json:"frequency"`
	LocalTime string `json:"local_time"`
	Timezone  string `json:"timezone"`
}

// Trigger selects the mechanism that requests evaluation.
type Trigger struct {
	Type     string   `json:"type"`
	Schedule Schedule `json:"schedule"`
}

// Condition is a registered typed predicate.
type Condition struct {
	Field    string          `json:"field"`
	Operator string          `json:"operator"`
	Value    json.RawMessage `json:"value" swaggertype:"string"`
}

// Timing locates an action relative to the resource's date.
type Timing struct {
	Anchor     string `json:"anchor"`
	OffsetDays int    `json:"offset_days"`
}

// Email configures the reusable email handler.
type Email struct {
	RecipientStrategy string `json:"recipient_strategy"`
	Subject           string `json:"subject"`
	Body              string `json:"body"`
	ReviewPolicy      string `json:"review_policy"`
}

// Action describes a logical step stable across revisions.
type Action struct {
	Key      string          `json:"action_key"`
	Type     string          `json:"type"`
	Position int             `json:"position"`
	Timing   Timing          `json:"timing"`
	Email    *Email          `json:"email,omitempty"`
	Config   json.RawMessage `json:"config,omitempty" swaggertype:"object"`
}

// Configuration is the public definition, persisted in separate component tables.
type Configuration struct {
	Name         string      `json:"name"`
	Description  string      `json:"description"`
	Kind         string      `json:"kind"`
	ResourceType string      `json:"resource_type"`
	Priority     int         `json:"priority"`
	Trigger      Trigger     `json:"trigger"`
	Conditions   []Condition `json:"conditions"`
	Actions      []Action    `json:"actions"`
}

// Definition is an automation and the selected immutable or draft revision.
type Definition struct {
	ID                  string        `json:"id"`
	AuthorizedBy        string        `json:"authorized_by,omitempty"`
	State               string        `json:"state"`
	Version             int           `json:"version"`
	RevisionID          string        `json:"revision_id"`
	RevisionState       string        `json:"revision_state"`
	NextEvaluationAt    *time.Time    `json:"next_evaluation_at,omitempty"`
	PublishedRevisionID string        `json:"published_revision_id,omitempty"`
	Configuration       Configuration `json:"configuration"`
	Readiness           *Readiness    `json:"readiness,omitempty"`
}

// Resource contains provider facts used by registered evaluators.
type Resource struct {
	ID         string                     `json:"id"`
	CustomerID string                     `json:"customer_id"`
	Anchor     time.Time                  `json:"anchor"`
	Facts      map[string]json.RawMessage `json:"facts"`
}

// Execution tracks one business occurrence independently of retries.
type Execution struct {
	ID                   string `json:"id"`
	AutomationID         string `json:"automation_id"`
	RevisionID           string `json:"revision_id"`
	ResourceID           string `json:"resource_id"`
	State                string `json:"state"`
	StopReason           string `json:"stop_reason,omitempty"`
	WorkflowExecutionRef string `json:"workflow_execution_ref,omitempty"`
}

// ActionExecution tracks a single effect and its durable downstream reference.
type ActionExecution struct {
	ID          string          `json:"id"`
	ExecutionID string          `json:"execution_id"`
	ActionID    string          `json:"action_id"`
	RevisionID  string          `json:"revision_id"`
	ActionKey   string          `json:"action_key"`
	State       string          `json:"state"`
	DueAt       time.Time       `json:"due_at"`
	Attempts    int             `json:"attempts"`
	ResultRef   json.RawMessage `json:"result_ref,omitempty"`
	ErrorCode   string          `json:"error_code,omitempty"`
}

// Event is a sanitized audit entry.
type Event struct {
	ID                string    `json:"id"`
	ExecutionID       string    `json:"execution_id"`
	ActionExecutionID string    `json:"action_execution_id,omitempty"`
	Type              string    `json:"event_type"`
	From              string    `json:"from_state"`
	To                string    `json:"to_state"`
	At                time.Time `json:"occurred_at"`
}

// Issue explains a definition that cannot be activated.
type Issue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Repository persists scoped configuration and execution ledgers.
type Repository interface {
	Save(context.Context, *Definition, int) error
	Get(context.Context, string, string) (*Definition, error)
	List(context.Context, string, int, ...DefinitionFilter) ([]*Definition, error)
	Lifecycle(context.Context, string, int, string, string) error
	Claim(context.Context, *Definition, Resource, []time.Time) (*Execution, error)
	Executions(context.Context, string, string, int) ([]*Execution, error)
	GetExecution(context.Context, string, string) (*Execution, error)
	Actions(context.Context, string) ([]*ActionExecution, error)
	Transition(context.Context, *Execution, *ActionExecution, string, json.RawMessage, string) error
	Events(context.Context, string, string, int) ([]Event, error)
	PendingStarts(context.Context) ([]*Execution, error)
	MarkStarted(context.Context, string) error
	MarkEvaluated(context.Context, string, string, time.Time) error
}

// ResourceProvider isolates product-specific resource facts and bounded selection.
type ResourceProvider interface {
	Candidates(context.Context, string, int) ([]Resource, error)
	Load(context.Context, string) (Resource, bool, error)
	ValidateTiming(Timing) error
	Validate(Condition) error
	Match(Condition, Resource) (bool, error)
}

// ActionHandler delegates an allowlisted effect to its existing owning service.
type ActionHandler interface {
	Validate(Action) error
	Execute(context.Context, *Definition, *Execution, *ActionExecution, Resource, Action) (string, json.RawMessage, error)
}

// ResourceRepository supplies scoped facts without condition business logic.
type ResourceRepository interface {
	Candidates(context.Context, string, int) ([]Resource, error)
	Load(context.Context, string) (Resource, bool, error)
}

// ResourceRepositories binds supported resource facts without coupling the engine to a product.
type ResourceRepositories map[string]ResourceRepository

// WorkflowInput carries validated tenant scope into Temporal activities.
type WorkflowInput struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	AutomationID  string `json:"automation_id,omitempty"`
	ExecutionID   string `json:"execution_id,omitempty"`
}

// TickResult tells durable orchestration when to evaluate again.
type TickResult struct {
	Done   bool      `json:"done"`
	NextAt time.Time `json:"next_at"`
}

// Readiness reports missing configuration without blocking draft storage.
type Readiness struct {
	CanActivate bool    `json:"can_activate"`
	Issues      []Issue `json:"issues"`
}

// DefinitionFilter selects a supported product and lifecycle state.
type DefinitionFilter struct {
	Kind  string
	State string
}

// PreviewResult explains a bounded candidate page without executing it.
type PreviewResult struct {
	AutomationID         string         `json:"automation_id"`
	RevisionID           string         `json:"revision_id"`
	EvaluatedAt          time.Time      `json:"evaluated_at"`
	Matches              []PreviewMatch `json:"matches"`
	Pagination           Pagination     `json:"pagination"`
	Readiness            Readiness      `json:"readiness"`
	SideEffectsPerformed bool           `json:"side_effects_performed"`
}

// Pagination exposes progress through resource candidates or history.
type Pagination struct {
	NextCursor *string `json:"next_cursor"`
	HasMore    bool    `json:"has_more"`
}

// PreviewMatch includes future steps for one qualifying record.
type PreviewMatch struct {
	ResourceID        string          `json:"resource_id"`
	ResourceType      string          `json:"resource_type"`
	MatchedConditions []string        `json:"matched_conditions"`
	PlannedActions    []PlannedAction `json:"planned_actions"`
}

// PlannedAction is a projection, not an execution record.
type PlannedAction struct {
	ActionKey        string    `json:"action_key"`
	DueAt            time.Time `json:"due_at"`
	RequiresApproval bool      `json:"requires_approval"`
}
