package flow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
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

// MaxDefinitionBytes is the size limit of a saved definition.
const MaxDefinitionBytes = 256 << 10

// ParseDefinition strictly decodes a saved definition; shape errors come back as Problems.
func ParseDefinition(raw json.RawMessage) (*Definition, error) {
	if len(raw) > MaxDefinitionBytes {
		return nil, Problems{NewProblem("definition", fmt.Sprintf("must be at most %d KB.", MaxDefinitionBytes>>10))}.Err()
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var def Definition
	if err := dec.Decode(&def); err != nil {
		return nil, Problems{decodeProblem(err)}.Err()
	}
	if dec.More() {
		return nil, Problems{NewProblem("definition", "must be a single JSON object.")}.Err()
	}

	return &def, nil
}

// decodeProblem turns a JSON decode error into a problem at the field it names.
func decodeProblem(err error) Problem {
	var typeErr *json.UnmarshalTypeError
	if ierr.As(err, &typeErr) {
		path := typeErr.Field
		if path == "" {
			path = "definition"
		}
		return NewProblem(path, fmt.Sprintf("must be %s.", jsonKind(typeErr.Type)))
	}

	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		if unquoted, err := strconv.Unquote(name); err == nil {
			name = unquoted
		}
		return NewProblem(name, "is not a field of a flow definition.")
	}

	return NewProblem("definition", "must be a JSON object.")
}
