package models

import (
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/automation"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// Signal and activity names of the Playbook workflows.
const (
	PlaybookDecisionSignal = "playbook-decision"

	ActivityPlaybookBindRun        = "PlaybookBindRun"
	ActivityPlaybookSelectPage     = "PlaybookSelectPage"
	ActivityPlaybookFinishRun      = "PlaybookFinishRun"
	ActivityPlaybookCheckStep      = "PlaybookCheckStep"
	ActivityPlaybookRecordStep     = "PlaybookRecordStep"
	ActivityPlaybookExecuteAction  = "PlaybookExecuteAction"
	ActivityPlaybookCompleteReview = "PlaybookCompleteReview"
	ActivityPlaybookOpenApproval   = "PlaybookOpenApproval"
	ActivityPlaybookCloseApproval  = "PlaybookCloseApproval"
	ActivityPlaybookResolveWait    = "PlaybookResolveWait"
	ActivityPlaybookChooseBranch   = "PlaybookChooseBranch"
)

// PlaybookScope carries the tenant, environment and actor every activity runs as.
type PlaybookScope struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id"`
	UserID        string `json:"user_id,omitempty"`
}

// PlaybookRunWorkflowInput starts or continues one logical evaluation.
type PlaybookRunWorkflowInput struct {
	PlaybookScope
	AutomationID  string `json:"automation_id"`
	TriggerType   string `json:"trigger_type"`
	OccurrenceKey string `json:"occurrence_key,omitempty"`
	// TargetID limits the evaluation to one record (event triggers and single-record runs).
	TargetID      string `json:"target_id,omitempty"`
	RerunOf       string `json:"rerun_of,omitempty"`
	RepeatEffects bool   `json:"repeat_effects,omitempty"`

	// Continue-as-new state.
	RunID     string `json:"run_id,omitempty"`
	Offset    int    `json:"offset,omitempty"`
	Evaluated int    `json:"evaluated,omitempty"`
	Matched   int    `json:"matched,omitempty"`
}

func (i PlaybookRunWorkflowInput) Validate() error {
	if i.TenantID == "" || i.EnvironmentID == "" || i.AutomationID == "" {
		return ierr.NewError("tenant, environment and automation are required").Mark(ierr.ErrValidation)
	}
	return nil
}

// PlaybookBindRunInput creates (or recovers) the run row and pins its revision. With RunID set (a run started
// by the API, or continued as new) it loads that run, whatever the Playbook's state is now.
type PlaybookBindRunInput struct {
	PlaybookScope
	RunID         string    `json:"run_id,omitempty"`
	AutomationID  string    `json:"automation_id"`
	TriggerType   string    `json:"trigger_type"`
	OccurrenceKey string    `json:"occurrence_key"`
	WorkflowID    string    `json:"workflow_id"`
	TargetID      string    `json:"target_id,omitempty"`
	RerunOf       string    `json:"rerun_of,omitempty"`
	RepeatEffects bool      `json:"repeat_effects,omitempty"`
	Now           time.Time `json:"now"`
}

// PlaybookBindRunResult is the pinned configuration of a run.
type PlaybookBindRunResult struct {
	RunID       string              `json:"run_id"`
	RevisionID  string              `json:"revision_id"`
	Resource    string              `json:"resource"`
	Steps       *automation.Step    `json:"steps"`
	Settings    automation.Settings `json:"settings"`
	EvaluatedAt time.Time           `json:"evaluated_at"`
	// Skip is set when the Playbook cannot run (paused, archived, nothing published); SkipReason says why.
	Skip       bool   `json:"skip,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	// Finished is set when this occurrence's run already ended (a retry of a completed occurrence).
	Finished bool `json:"finished,omitempty"`
}

// PlaybookSelectPageInput evaluates one page of candidates. Evaluated and Matched are the run's totals before
// this page; the page adds its own and records the new totals on the run, so they show while it runs.
type PlaybookSelectPageInput struct {
	PlaybookScope
	RunID     string `json:"run_id"`
	Offset    int    `json:"offset"`
	Limit     int    `json:"limit"`
	Evaluated int    `json:"evaluated"`
	Matched   int    `json:"matched"`
}

// PlaybookSelectPageResult lists the page's matching records.
type PlaybookSelectPageResult struct {
	Matched   []string `json:"matched"`
	Evaluated int      `json:"evaluated"`
	// Scanned is how many rows were read, including ones created after the evaluation time.
	Scanned int  `json:"scanned"`
	Done    bool `json:"done"`
}

// PlaybookFinishRunInput closes a run with its counts.
type PlaybookFinishRunInput struct {
	PlaybookScope
	RunID     string `json:"run_id"`
	Evaluated int    `json:"evaluated"`
	Matched   int    `json:"matched"`
	Error     string `json:"error,omitempty"`
	Cancelled bool   `json:"cancelled,omitempty"`
}

// PlaybookTargetWorkflowInput processes one record through the pinned step tree.
type PlaybookTargetWorkflowInput struct {
	PlaybookScope
	AutomationID  string              `json:"automation_id"`
	RunID         string              `json:"run_id"`
	RevisionID    string              `json:"revision_id"`
	Resource      string              `json:"resource"`
	TargetID      string              `json:"target_id"`
	Steps         *automation.Step    `json:"steps"`
	Settings      automation.Settings `json:"settings"`
	RepeatEffects bool                `json:"repeat_effects,omitempty"`
	EvaluatedAt   time.Time           `json:"evaluated_at"`
}

// PlaybookStepInput is one step for one record.
type PlaybookStepInput struct {
	PlaybookScope
	AutomationID  string                    `json:"automation_id"`
	RunID         string                    `json:"run_id"`
	RevisionID    string                    `json:"revision_id"`
	Resource      string                    `json:"resource"`
	TargetID      string                    `json:"target_id"`
	Step          *automation.Step          `json:"step"`
	Outputs       map[string]map[string]any `json:"outputs,omitempty"`
	RepeatEffects bool                      `json:"repeat_effects,omitempty"`
	EvaluatedAt   time.Time                 `json:"evaluated_at"`
	// State and Reason are what RecordStep writes.
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

// PlaybookStepOutcome is what a step activity decided.
type PlaybookStepOutcome struct {
	ResultID string         `json:"result_id"`
	State    string         `json:"state"`
	Reason   string         `json:"reason,omitempty"`
	Found    bool           `json:"found"`
	Eligible bool           `json:"eligible"`
	Output   map[string]any `json:"output,omitempty"`
	// Until is when a wait ends; Deadline is when an approval or review times out.
	Until    *time.Time `json:"until,omitempty"`
	Deadline *time.Time `json:"deadline,omitempty"`
	// Decision is set when an approval or review was already decided.
	Decision string `json:"decision,omitempty"`
	// CaseIndex is the branch case chosen: -1 for default, -2 for none.
	CaseIndex int `json:"case_index"`
}

// PlaybookDecisionInput completes a review or approval. The decision itself is read from the database.
type PlaybookDecisionInput struct {
	PlaybookStepInput
	ResultID string `json:"result_id"`
	TimedOut bool   `json:"timed_out,omitempty"`
}

// PlaybookDecision is the signal sent when a person decides a review or approval.
type PlaybookDecision struct {
	ResultID string `json:"result_id"`
}

// PlaybookScheduleID is the Temporal schedule of a Playbook with a schedule trigger.
func PlaybookScheduleID(automationID string) string {
	return "playbook-schedule-" + automationID
}

// PlaybookRunWorkflowID is the run workflow of one occurrence.
func PlaybookRunWorkflowID(automationID, occurrenceKey string) string {
	return "playbook-run-" + automationID + "-" + strings.ReplaceAll(occurrenceKey, " ", "_")
}

// PlaybookTargetWorkflowID is the workflow processing one record. With resource participation it is the same
// for every run, so a record already in the Playbook is not entered again while its path is open.
func PlaybookTargetWorkflowID(participation, automationID, runID, targetID string) string {
	if participation == automation.ParticipationResource {
		return "playbook-target-" + automationID + "-" + targetID
	}
	return "playbook-target-" + runID + "-" + targetID
}
