package dto

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
)

// CreateAutomationRequest creates a Playbook with a draft. Definition may be incomplete.
type CreateAutomationRequest struct {
	Name        string                 `json:"name" validate:"required,max=255"`
	Description *string                `json:"description,omitempty"`
	Definition  *automation.Definition `json:"definition" validate:"required"`
}

func (r *CreateAutomationRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if r.Definition.Target.Resource == "" {
		return ierr.NewError("target.resource is required").
			WithHint("Choose which records this Playbook evaluates.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// SaveDraftRequest replaces the draft's configuration. Saving never changes the published version.
type SaveDraftRequest struct {
	ExpectedVersion int                    `json:"expected_version" validate:"required,min=1"`
	Name            string                 `json:"name" validate:"required,max=255"`
	Description     *string                `json:"description,omitempty"`
	Definition      *automation.Definition `json:"definition" validate:"required"`
}

func (r *SaveDraftRequest) Validate() error { return validator.ValidateRequest(r) }

// VersionedRequest guards a lifecycle command against concurrent changes.
type VersionedRequest struct {
	ExpectedVersion int `json:"expected_version" validate:"required,min=1"`
}

func (r *VersionedRequest) Validate() error { return validator.ValidateRequest(r) }

// PreviewAutomationRequest evaluates a version without any effect.
type PreviewAutomationRequest struct {
	// Version is "draft" (default) or "published".
	Version string `json:"version,omitempty" validate:"omitempty,oneof=draft published"`
	// Limit caps how many matching records are returned with their step decisions.
	Limit int `json:"limit,omitempty" validate:"omitempty,min=1,max=100"`
}

func (r *PreviewAutomationRequest) Validate() error { return validator.ValidateRequest(r) }

// StartRunRequest starts a run now: for every record, or for one record.
type StartRunRequest struct {
	TargetID string `json:"target_id,omitempty"`
	// RerunOf repeats a past run's evaluation; RepeatEffects also repeats effects that already happened.
	RerunOf       string `json:"rerun_of,omitempty"`
	RepeatEffects bool   `json:"repeat_effects,omitempty"`
}

func (r *StartRunRequest) Validate() error {
	if r.RepeatEffects && r.RerunOf == "" {
		return ierr.NewError("repeat_effects needs rerun_of").
			WithHint("Repeating effects is only possible when rerunning a past run.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// DecideRequest approves or rejects a waiting review or approval.
type DecideRequest struct {
	Decision string  `json:"decision" validate:"required,oneof=approved rejected"`
	Note     *string `json:"note,omitempty" validate:"omitempty,max=2000"`
}

func (r *DecideRequest) Validate() error { return validator.ValidateRequest(r) }

// AutomationSummary is one row of the Playbooks list.
type AutomationSummary struct {
	*automation.Automation
	Description      *string            `json:"description,omitempty"`
	Trigger          string             `json:"trigger_summary"`
	PublishedNumber  *int               `json:"published_revision_number,omitempty"`
	HasDraftChanges  bool               `json:"has_draft_changes"`
	LastRun          *automation.Run    `json:"last_run,omitempty"`
	NextRunAt        *time.Time         `json:"next_run_at,omitempty"`
	WaitingApprovals int                `json:"waiting_approvals"`
	Issues           []automation.Issue `json:"issues"`
}

// ListAutomationsResponse is a page of Playbooks.
type ListAutomationsResponse struct {
	Items  []*AutomationSummary `json:"items"`
	Total  int                  `json:"total"`
	Limit  int                  `json:"limit"`
	Offset int                  `json:"offset"`
}

// AutomationResponse is one Playbook with its draft and published versions.
type AutomationResponse struct {
	*automation.Automation
	Draft     *automation.Revision `json:"draft,omitempty"`
	Published *automation.Revision `json:"published,omitempty"`
	// Issues block publishing the draft (or the published version when there is no draft).
	Issues    []automation.Issue `json:"issues"`
	NextRunAt *time.Time         `json:"next_run_at,omitempty"`
}

// CatalogResponse lists what Playbooks can select and do in this environment.
type CatalogResponse struct {
	Resources []automation.ResourceSpec `json:"resources"`
	Actions   []CatalogAction           `json:"actions"`
	Controls  CatalogControls           `json:"controls"`
}

// CatalogAction is an action with its availability here.
type CatalogAction struct {
	automation.ActionSpec
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// CatalogControls are the company controls every Playbook follows.
type CatalogControls struct {
	RequireReview bool `json:"require_review"`
}

// PreviewMatch is one matching record and what each step would decide for it now.
type PreviewMatch struct {
	TargetID string            `json:"target_id"`
	Label    string            `json:"label"`
	Steps    []PreviewDecision `json:"steps"`
}

// PreviewDecision is a step's decision for one record, without effects.
type PreviewDecision struct {
	StepID string `json:"step_id"`
	// Decision is eligible, not_eligible, review (eligible but waits for a person) or depends (decided later,
	// after a wait or an earlier step).
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// PreviewAutomationResponse is the effect-free evaluation of a version.
type PreviewAutomationResponse struct {
	RevisionID string `json:"revision_id"`
	Evaluated  int    `json:"evaluated"`
	Matched    int    `json:"matched"`
	// Truncated is set when more records exist than preview scans.
	Truncated   bool               `json:"truncated"`
	Matches     []PreviewMatch     `json:"matches"`
	NonMatches  []PreviewMatch     `json:"non_matches"`
	StepMatches map[string]int     `json:"step_matches"`
	Issues      []automation.Issue `json:"issues"`
	SideEffects bool               `json:"side_effects"`
}

// ListRunsResponse is a page of runs.
type ListRunsResponse struct {
	Items  []*automation.Run `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

// StepSummary aggregates one step's results.
type StepSummary struct {
	StepID    string         `json:"step_id"`
	Total     int            `json:"total"`
	ByState   map[string]int `json:"by_state"`
	ByOutcome map[string]int `json:"by_outcome"`
	ByReason  map[string]int `json:"by_reason"`
}

// RunResponse is a run with per-step counts.
type RunResponse struct {
	*automation.Run
	RevisionNumber int           `json:"revision_number"`
	Steps          []StepSummary `json:"steps"`
	Targets        int           `json:"targets"`
}

// StepResultView is a step result with the owning service's delivery status for messages.
type StepResultView struct {
	*automation.StepResult
	Delivery *DeliveryView `json:"delivery,omitempty"`
}

// DeliveryView is an email's status from the email service.
type DeliveryView struct {
	Status string     `json:"status"`
	SentAt *time.Time `json:"sent_at,omitempty"`
	Reason string     `json:"reason,omitempty"`
}

// ListResultsResponse is a page of step results.
type ListResultsResponse struct {
	Items  []*StepResultView `json:"items"`
	Total  int               `json:"total"`
	Limit  int               `json:"limit"`
	Offset int               `json:"offset"`
}

// AutomationStatsResponse summarises an automation over a period.
type AutomationStatsResponse struct {
	Since     time.Time      `json:"since"`
	Runs      int            `json:"runs"`
	ByOutcome map[string]int `json:"by_outcome"`
	Evaluated int            `json:"evaluated"`
	Matched   int            `json:"matched"`
	Steps     []StepSummary  `json:"steps"`
}
