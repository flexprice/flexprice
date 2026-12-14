package workflowdef

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// StepError is a final step failure with a finished client message.
type StepError struct {
	Message string
}

func (e *StepError) Error() string {
	return e.Message
}

// FieldError is one invalid field, with its JSON path.
type FieldError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
	reason  string
}

// NewFieldError reports reason, a finished sentence such as "must be a string.", at path.
func NewFieldError(path, reason string) FieldError {
	return FieldError{Path: path, Message: path + " " + reason, reason: reason}
}

// under moves the field error below prefix.
func (p FieldError) under(prefix string) FieldError {
	if p.reason == "" {
		return FieldError{Path: prefix + "." + p.Path, Message: p.Message}
	}
	return NewFieldError(prefix+"."+p.Path, p.reason)
}

// FieldErrors is a list of invalid fields.
type FieldErrors []FieldError

func (p FieldErrors) Error() string {
	if len(p) == 0 {
		return "invalid"
	}
	return p[0].Message
}

// Err returns nil or an ErrValidation hinted with the first field error and listing all of them.
func (p FieldErrors) Err() error {
	if len(p) == 0 {
		return nil
	}
	return ierr.WithError(p).
		WithHint(p[0].Message).
		WithReportableDetails(map[string]any{"errors": p}).
		Mark(ierr.ErrValidation)
}
