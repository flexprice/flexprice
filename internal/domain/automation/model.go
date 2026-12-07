package automation

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Automation lifecycle states.
const (
	StateDraft    = "draft"
	StateActive   = "active"
	StatePaused   = "paused"
	StateArchived = "archived"
)

// Revision states.
const (
	RevisionDraft      = "draft"
	RevisionPublished  = "published"
	RevisionSuperseded = "superseded"
)

// Run trigger types, execution statuses and business outcomes.
const (
	RunTriggerSchedule = "schedule"
	RunTriggerManual   = "manual"
	RunTriggerEvent    = "event"
	RunTriggerRerun    = "rerun"

	ExecRunning   = "running"
	ExecCompleted = "completed"
	ExecFailed    = "failed"
	ExecCancelled = "cancelled"

	OutcomeRunning        = "running"
	OutcomeNoMatches      = "no_matches"
	OutcomeCompleted      = "completed"
	OutcomePartialFailure = "partial_failure"
	OutcomeFailed         = "failed"
)

// Step result states.
const (
	ResultPending   = "pending"
	ResultRunning   = "running"
	ResultWaiting   = "waiting"
	ResultSucceeded = "succeeded"
	ResultFailed    = "failed"
	ResultSkipped   = "skipped"
	ResultCancelled = "cancelled"
)

// Reasons recorded on step results.
const (
	ReasonConditionNotMet   = "condition_not_met"
	ReasonAlreadyDone       = "already_done"
	ReasonNoLongerEligible  = "no_longer_eligible"
	ReasonRecordNotFound    = "record_not_found"
	ReasonExited            = "exited"
	ReasonApproved          = "approved"
	ReasonRejected          = "rejected"
	ReasonTimedOut          = "timed_out"
	ReasonAwaitingReview    = "awaiting_review"
	ReasonUpstreamFailed    = "upstream_failed"
	ReasonAlreadyInProgress = "already_participating"
)

// Approval decisions.
const (
	DecisionApproved  = "approved"
	DecisionRejected  = "rejected"
	DecisionTimedOut  = "timed_out"
	DecisionCancelled = "cancelled"
)

// Automation is a Playbook's stable identity and lifecycle.
type Automation struct {
	ID                  string  `json:"id"`
	EnvironmentID       string  `json:"environment_id"`
	ResourceType        string  `json:"resource_type"`
	State               string  `json:"state"`
	Version             int     `json:"version"`
	DraftRevisionID     *string `json:"draft_revision_id,omitempty"`
	PublishedRevisionID *string `json:"published_revision_id,omitempty"`
	TriggerType         string  `json:"trigger_type"`
	TriggerEvent        *string `json:"trigger_event,omitempty"`
	Name                string  `json:"name"`
	types.BaseModel
}

// Revision is one version of a Playbook's configuration.
type Revision struct {
	ID             string     `json:"id"`
	EnvironmentID  string     `json:"environment_id"`
	AutomationID   string     `json:"automation_id"`
	RevisionNumber int        `json:"revision_number"`
	State          string     `json:"state"`
	Name           string     `json:"name"`
	Description    *string    `json:"description,omitempty"`
	Definition     Definition `json:"definition"`
	PublishedAt    *time.Time `json:"published_at,omitempty"`
	PublishedBy    *string    `json:"published_by,omitempty"`
	types.BaseModel
}

// Run is one logical evaluation.
type Run struct {
	ID              string     `json:"id"`
	EnvironmentID   string     `json:"environment_id"`
	AutomationID    string     `json:"automation_id"`
	RevisionID      string     `json:"revision_id"`
	TriggerType     string     `json:"trigger_type"`
	OccurrenceKey   string     `json:"occurrence_key"`
	WorkflowID      string     `json:"workflow_id"`
	RerunOf         *string    `json:"rerun_of,omitempty"`
	RepeatEffects   bool       `json:"repeat_effects"`
	TargetID        *string    `json:"target_id,omitempty"`
	EvaluatedAt     time.Time  `json:"evaluated_at"`
	ExecutionStatus string     `json:"execution_status"`
	BusinessOutcome string     `json:"business_outcome"`
	EvaluatedCount  int        `json:"evaluated_count"`
	MatchedCount    int        `json:"matched_count"`
	StartedAt       time.Time  `json:"started_at"`
	EndedAt         *time.Time `json:"ended_at,omitempty"`
	Error           *string    `json:"error,omitempty"`
	types.BaseModel
}

// StepResult is one step's outcome for one target in one run.
type StepResult struct {
	ID            string                 `json:"id"`
	EnvironmentID string                 `json:"environment_id"`
	AutomationID  string                 `json:"automation_id"`
	RunID         string                 `json:"run_id"`
	RevisionID    string                 `json:"revision_id"`
	StepID        string                 `json:"step_id"`
	StepType      string                 `json:"step_type"`
	Action        *string                `json:"action,omitempty"`
	TargetType    string                 `json:"target_type"`
	TargetID      string                 `json:"target_id"`
	State         string                 `json:"state"`
	Reason        *string                `json:"reason,omitempty"`
	Outcome       *string                `json:"outcome,omitempty"`
	EffectKey     *string                `json:"effect_key,omitempty"`
	Attempts      int                    `json:"attempts"`
	ResultRef     map[string]interface{} `json:"result_ref,omitempty"`
	Output        map[string]interface{} `json:"output,omitempty"`
	Error         *string                `json:"error,omitempty"`
	StartedAt     *time.Time             `json:"started_at,omitempty"`
	EndedAt       *time.Time             `json:"ended_at,omitempty"`
	Deadline      *time.Time             `json:"deadline,omitempty"`
	Decision      *string                `json:"decision,omitempty"`
	DecidedBy     *string                `json:"decided_by,omitempty"`
	DecidedAt     *time.Time             `json:"decided_at,omitempty"`
	DecisionNote  *string                `json:"decision_note,omitempty"`
	Title         *string                `json:"title,omitempty"`
	types.BaseModel
}

// IsFinal reports a result that will not change again.
func (r *StepResult) IsFinal() bool {
	switch r.State {
	case ResultSucceeded, ResultFailed, ResultSkipped, ResultCancelled:
		return true
	}
	return false
}

// ListFilter selects automations.
type ListFilter struct {
	States       []string
	ResourceType string
	TriggerEvent string
	Search       string
	Limit        int
	Offset       int
}

// RunFilter selects runs of one automation.
type RunFilter struct {
	AutomationID string
	Outcomes     []string
	Limit        int
	Offset       int
}

// ResultFilter selects step results.
type ResultFilter struct {
	AutomationID string
	RunID        string
	StepID       string
	TargetID     string
	StepType     string
	States       []string
	// Undecided leaves out reviews and approvals that already have a decision being processed.
	Undecided bool
	Limit     int
	Offset    int
}

// StepCount is the number of results of one step in one state, outcome and reason.
type StepCount struct {
	StepID  string `json:"step_id"`
	State   string `json:"state"`
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Count   int    `json:"count"`
}

// Repository stores Playbooks. Every method scopes to the context's tenant and environment.
type Repository interface {
	Create(ctx context.Context, a *Automation, r *Revision) error
	Get(ctx context.Context, id string) (*Automation, error)
	List(ctx context.Context, f ListFilter) ([]*Automation, int, error)
	// Update writes a with a.Version+1 when the stored version is still a.Version; else ErrVersionConflict.
	Update(ctx context.Context, a *Automation) error

	GetRevision(ctx context.Context, id string) (*Revision, error)
	ListRevisions(ctx context.Context, automationID string) ([]*Revision, error)
	CreateRevision(ctx context.Context, r *Revision) error
	// UpdateRevision writes a draft revision; a published revision cannot change.
	UpdateRevision(ctx context.Context, r *Revision) error
	// SetRevisionState moves a revision between states and stamps publication.
	SetRevisionState(ctx context.Context, id, from, to string, at *time.Time, by *string) error
	NextRevisionNumber(ctx context.Context, automationID string) (int, error)

	// CreateRun inserts a run, or returns the existing run with the same automation and occurrence key.
	CreateRun(ctx context.Context, r *Run) (*Run, bool, error)
	GetRun(ctx context.Context, id string) (*Run, error)
	ListRuns(ctx context.Context, f RunFilter) ([]*Run, int, error)
	UpdateRun(ctx context.Context, r *Run) error

	// UpsertResult inserts a result, or returns the existing one for the same run, step and target.
	UpsertResult(ctx context.Context, r *StepResult) (*StepResult, bool, error)
	GetResult(ctx context.Context, id string) (*StepResult, error)
	// FindEffect returns the result that already claimed an effect key, if any.
	FindEffect(ctx context.Context, effectKey string) (*StepResult, error)
	// ClaimEffect sets a result's effect key; ErrAlreadyExists when another result holds it.
	ClaimEffect(ctx context.Context, resultID, effectKey string) error
	UpdateResult(ctx context.Context, r *StepResult) error
	// DecideApproval records the first decision on a waiting approval or reviewed action (a waiting result with a
	// deadline); a later decision, or one at or after the deadline, gets ErrVersionConflict.
	DecideApproval(ctx context.Context, id, decision string, by *string, note *string, at time.Time) (*StepResult, error)
	ListResults(ctx context.Context, f ResultFilter) ([]*StepResult, int, error)
	CountResults(ctx context.Context, runID string) ([]StepCount, error)
	// CountResultsByAutomation counts results across an automation's runs started at or after since.
	CountResultsByAutomation(ctx context.Context, automationID string, since time.Time) ([]StepCount, error)
}
