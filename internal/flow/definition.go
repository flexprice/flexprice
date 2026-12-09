package flow

import (
	"bytes"
	"encoding/json"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// SchemaVersion is the definition format this release reads.
const SchemaVersion = 1

// TriggerTypeAPI starts runs from POST /v1/flow-runs.
const TriggerTypeAPI = "api"

// InputType is the type of a run input.
type InputType string

const (
	InputTypeString    InputType = "string"
	InputTypeNumber    InputType = "number"
	InputTypeBoolean   InputType = "boolean"
	InputTypeTimestamp InputType = "timestamp"
)

// InputTypeValues lists the run input types.
var InputTypeValues = []InputType{InputTypeString, InputTypeNumber, InputTypeBoolean, InputTypeTimestamp}

// StepKind is the kind of a step.
type StepKind string

const (
	StepKindAction StepKind = "action"
	StepKindIf     StepKind = "if"
)

// Definition is the saved body of a flow version.
type Definition struct {
	SchemaVersion int                  `json:"schema_version"`
	Trigger       Trigger              `json:"trigger"`
	Inputs        map[string]InputSpec `json:"inputs,omitempty"`
	Concurrency   *Concurrency         `json:"concurrency,omitempty"`
	Steps         []Step               `json:"steps"`
}

// Trigger says how runs start.
type Trigger struct {
	Type string `json:"type"`
}

// InputSpec declares a run input.
type InputSpec struct {
	Type     InputType `json:"type"`
	Required bool      `json:"required,omitempty"`
}

// Concurrency allows at most one open run per key value.
type Concurrency struct {
	Key Value `json:"key"`
}

// Step is one node of the step tree.
type Step struct {
	ID        string           `json:"id"`
	Kind      StepKind         `json:"kind"`
	Action    string           `json:"action,omitempty"`
	Inputs    map[string]Value `json:"inputs,omitempty"`
	Condition string           `json:"condition,omitempty"`
	Then      []Step           `json:"then,omitempty"`
	Else      []Step           `json:"else,omitempty"`
}

// ParseDefinition strictly decodes a saved definition.
func ParseDefinition(raw json.RawMessage) (*Definition, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var def Definition
	if err := dec.Decode(&def); err != nil {
		return nil, ierr.WithError(err).
			WithHintf("The flow definition is invalid: %s.", strings.TrimPrefix(err.Error(), "json: ")).
			Mark(ierr.ErrValidation)
	}
	if dec.More() {
		return nil, ierr.NewError("trailing data after flow definition").
			WithHint("The flow definition must be a single JSON object.").
			Mark(ierr.ErrValidation)
	}

	return &def, nil
}
