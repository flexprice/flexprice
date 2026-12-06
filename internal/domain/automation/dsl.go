// Package automation holds Playbooks: their stable identity, revisions, runs and step results, and the DSL a
// revision's configuration is written in. The DSL is specified in docs/design/2026-12-07-playbooks-dsl.md.
package automation

import (
	"encoding/json"
)

// Trigger types: what starts an evaluation.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
	TriggerEvent    = "event"
)

// Schedule frequencies.
const (
	FrequencyHourly  = "hourly"
	FrequencyDaily   = "daily"
	FrequencyWeekly  = "weekly"
	FrequencyMonthly = "monthly"
)

// Step types.
const (
	StepGroup    = "group"
	StepAction   = "action"
	StepWait     = "wait"
	StepApproval = "approval"
	StepBranch   = "branch"
	StepExit     = "exit"
)

// Group modes.
const (
	ModeSequential = "sequential"
	ModeParallel   = "parallel"
)

// Participation, re-entry and failure settings.
const (
	ParticipationOccurrence = "occurrence"
	ParticipationResource   = "resource"
	ReentryNever            = "never"
	ReentryAfterCompletion  = "after_completion"
	FailureIsolate          = "isolate"
	FailureFailFast         = "fail_fast"
)

// Review policies an action can ask for. The tenant's mandatory controls can only make review stricter.
const (
	ReviewInherit            = "inherit"
	ReviewRequire            = "require_review"
	ReviewAutomaticIfAllowed = "automatic_if_allowed"
)

// Approval timeout behaviour.
const (
	OnTimeoutExit     = "exit"
	OnTimeoutContinue = "continue"
)

// Definition is a revision's whole configuration.
type Definition struct {
	Trigger  Trigger  `json:"trigger"`
	Target   Target   `json:"target"`
	Steps    *Step    `json:"steps,omitempty"`
	Settings Settings `json:"settings"`
}

// Trigger says what starts an evaluation.
type Trigger struct {
	Type     string    `json:"type"`
	Schedule *Schedule `json:"schedule,omitempty"`
	// Event is a registered system event name, for event triggers.
	Event string `json:"event,omitempty"`
}

// Schedule is a calendar recurrence in a timezone.
type Schedule struct {
	Frequency  string `json:"frequency"`
	LocalTime  string `json:"local_time,omitempty"`
	Timezone   string `json:"timezone,omitempty"`
	DayOfWeek  *int   `json:"day_of_week,omitempty"`
	DayOfMonth *int   `json:"day_of_month,omitempty"`
	// Minute is the minute past the hour for hourly schedules.
	Minute *int `json:"minute,omitempty"`
}

// Target says which records are evaluated.
type Target struct {
	Resource string `json:"resource"`
	Filter   *Expr  `json:"filter,omitempty"`
}

// Settings tune how targets are processed.
type Settings struct {
	Participation  string `json:"participation,omitempty"`
	Reentry        string `json:"reentry,omitempty"`
	MaxConcurrency int    `json:"max_concurrency,omitempty"`
	FailurePolicy  string `json:"failure_policy,omitempty"`
}

// WithDefaults fills unset settings.
func (s Settings) WithDefaults() Settings {
	if s.Participation == "" {
		s.Participation = ParticipationOccurrence
	}
	if s.Reentry == "" {
		s.Reentry = ReentryNever
	}
	if s.MaxConcurrency == 0 {
		s.MaxConcurrency = 10
	}
	if s.FailurePolicy == "" {
		s.FailurePolicy = FailureIsolate
	}
	return s
}

// Step is one node of the step tree. Type decides which fields apply.
type Step struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
	// When is the step's eligibility gate. A false gate skips the step.
	When *Expr `json:"when,omitempty"`

	// group
	Mode  string  `json:"mode,omitempty"`
	Steps []*Step `json:"steps,omitempty"`

	// action
	Action string                     `json:"action,omitempty"`
	Inputs map[string]json.RawMessage `json:"inputs,omitempty"`
	Review string                     `json:"review,omitempty"`
	Retry  *Retry                     `json:"retry,omitempty"`

	// wait
	Duration string     `json:"duration,omitempty"`
	Until    *WaitUntil `json:"until,omitempty"`

	// approval
	Title     string `json:"title,omitempty"`
	Timeout   string `json:"timeout,omitempty"`
	OnTimeout string `json:"on_timeout,omitempty"`

	// branch
	Cases   []BranchCase `json:"cases,omitempty"`
	Default []*Step      `json:"default,omitempty"`

	// exit
	Reason string `json:"reason,omitempty"`
}

// Retry bounds an action's attempts.
type Retry struct {
	MaxAttempts int `json:"max_attempts"`
}

// WaitUntil waits until a date field of the target, shifted by an ISO 8601 offset such as "-P14D".
type WaitUntil struct {
	Field  string `json:"field"`
	Offset string `json:"offset,omitempty"`
}

// BranchCase runs Steps when its When is true.
type BranchCase struct {
	When  *Expr   `json:"when"`
	Steps []*Step `json:"steps"`
}

// Expr is a condition: exactly one of All, Any, Not or a leaf comparison (Field, Op, Value).
type Expr struct {
	All   []*Expr         `json:"all,omitempty"`
	Any   []*Expr         `json:"any,omitempty"`
	Not   *Expr           `json:"not,omitempty"`
	Field string          `json:"field,omitempty"`
	Op    string          `json:"op,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

// Operators.
const (
	OpEq        = "eq"
	OpNeq       = "neq"
	OpGt        = "gt"
	OpGte       = "gte"
	OpLt        = "lt"
	OpLte       = "lte"
	OpIn        = "in"
	OpNotIn     = "not_in"
	OpExists    = "exists"
	OpNotExists = "not_exists"
	OpContains  = "contains"
)

// Walk calls fn for every step in the tree, depth first, in configuration order.
func (s *Step) Walk(fn func(*Step)) {
	if s == nil {
		return
	}
	fn(s)
	for _, c := range s.Steps {
		c.Walk(fn)
	}
	for _, bc := range s.Cases {
		for _, c := range bc.Steps {
			c.Walk(fn)
		}
	}
	for _, c := range s.Default {
		c.Walk(fn)
	}
}

// Find returns the step with id, or nil.
func (s *Step) Find(id string) *Step {
	var found *Step
	s.Walk(func(st *Step) {
		if found == nil && st.ID == id {
			found = st
		}
	})
	return found
}

// ParseDefinition reads the four JSON documents a revision stores.
func ParseDefinition(trigger, target, steps, settings map[string]interface{}) (*Definition, error) {
	d := &Definition{}
	for _, part := range []struct {
		src map[string]interface{}
		dst any
	}{{trigger, &d.Trigger}, {target, &d.Target}, {settings, &d.Settings}} {
		if len(part.src) == 0 {
			continue
		}
		raw, err := json.Marshal(part.src)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, part.dst); err != nil {
			return nil, err
		}
	}
	if len(steps) > 0 {
		raw, err := json.Marshal(steps)
		if err != nil {
			return nil, err
		}
		d.Steps = &Step{}
		if err := json.Unmarshal(raw, d.Steps); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// ToMap turns any DSL part into the map stored in a jsonb column.
func ToMap(v any) (map[string]interface{}, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	if string(raw) == "null" {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
