package flow

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// ErrorCode is the stable code of a failed step.
type ErrorCode string

const (
	ErrorCodeNoSubscription        ErrorCode = "no_subscription"
	ErrorCodeAmbiguousSubscription ErrorCode = "ambiguous_subscription"
	ErrorCodePendingChange         ErrorCode = "pending_change"
	ErrorCodeSubscriptionPaused    ErrorCode = "subscription_paused"
	ErrorCodeSubscriptionNotActive ErrorCode = "subscription_not_active"
	ErrorCodeSubscriptionHasPhases ErrorCode = "subscription_has_phases"
	ErrorCodePlanNotFound          ErrorCode = "plan_not_found"
	ErrorCodePlanChangeRejected    ErrorCode = "plan_change_rejected"
	ErrorCodeInvalidInput          ErrorCode = "invalid_input"
	ErrorCodeConditionError        ErrorCode = "condition_error"
	ErrorCodeFlowsDisabled         ErrorCode = "flows_disabled"
	ErrorCodeInternalError         ErrorCode = "internal_error"
)

// StepError is a final step failure with a finished client message.
type StepError struct {
	Code    ErrorCode
	Message string
}

func (e *StepError) Error() string {
	return string(e.Code) + ": " + e.Message
}

// Problem is one invalid field, with its JSON path.
type Problem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
	reason  string
}

// NewProblem reports reason, a finished sentence such as "must be a string.", at path.
func NewProblem(path, reason string) Problem {
	return Problem{Path: path, Message: path + " " + reason, reason: reason}
}

// under moves the problem below prefix.
func (p Problem) under(prefix string) Problem {
	if p.reason == "" {
		return Problem{Path: prefix + "." + p.Path, Message: p.Message}
	}
	return NewProblem(prefix+"."+p.Path, p.reason)
}

// Problems is a list of invalid fields.
type Problems []Problem

func (p Problems) Error() string {
	if len(p) == 0 {
		return "invalid"
	}
	return p[0].Message
}

// Err returns nil or an ErrValidation hinted with the first problem and listing all of them.
func (p Problems) Err() error {
	if len(p) == 0 {
		return nil
	}
	return ierr.WithError(p).
		WithHint(p[0].Message).
		WithReportableDetails(map[string]any{"errors": p}).
		Mark(ierr.ErrValidation)
}
