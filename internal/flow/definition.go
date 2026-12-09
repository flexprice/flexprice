package flow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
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
		return nil, Problems{decodeProblem(err, raw)}.Err()
	}
	if dec.More() {
		return nil, Problems{NewProblem("definition", "must be a single JSON object.")}.Err()
	}

	return &def, nil
}

// decodeProblem turns a JSON decode error into a problem at the field it names.
func decodeProblem(err error, raw json.RawMessage) Problem {
	var typeErr *json.UnmarshalTypeError
	if ierr.As(err, &typeErr) {
		path := problemPath(typeErr.Field)
		if path == "" {
			path = "definition"
		}
		return NewProblem(path, fmt.Sprintf("must be %s.", jsonKind(typeErr.Type)))
	}

	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		if unquoted, err := strconv.Unquote(name); err == nil {
			name = unquoted
		}
		path, found := unknownFieldPath(raw, reflect.TypeOf(Definition{}), "", name)
		if !found {
			path = name
		}
		return NewProblem(path, "is not a field of a flow definition.")
	}

	return NewProblem("definition", "must be a JSON object.")
}

// problemPath turns a decoder field path such as steps.0.id into steps[0].id.
func problemPath(field string) string {
	var b strings.Builder
	for i, part := range strings.Split(field, ".") {
		switch {
		case i > 0 && isIndex(part):
			b.WriteString("[" + part + "]")
		case i > 0:
			b.WriteString("." + part)
		default:
			b.WriteString(part)
		}
	}
	return b.String()
}

func isIndex(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

// unknownFieldPath finds the first key called name that isn't a field of the struct holding it, and returns its path.
func unknownFieldPath(raw json.RawMessage, t reflect.Type, prefix, name string) (string, bool) {
	t = indirect(t)
	if reflect.PointerTo(t).Implements(unmarshalerType) {
		return "", false
	}

	switch t.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return "", false
		}
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			path := joinPath(prefix, key)
			f, known := fieldByJSONName(t, key)
			if !known && key == name {
				return path, true
			}
			if known {
				if found, ok := unknownFieldPath(obj[key], f.Type, path, name); ok {
					return found, true
				}
			}
		}
	case reflect.Map:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return "", false
		}
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			if found, ok := unknownFieldPath(obj[key], t.Elem(), joinPath(prefix, key), name); ok {
				return found, true
			}
		}
	case reflect.Slice:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return "", false
		}
		for i, item := range items {
			if found, ok := unknownFieldPath(item, t.Elem(), fmt.Sprintf("%s[%d]", prefix, i), name); ok {
				return found, true
			}
		}
	}
	return "", false
}

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

// fieldByJSONName matches a key to a struct field the way the decoder does, ignoring case.
func fieldByJSONName(t reflect.Type, key string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		if strings.EqualFold(jsonName(t.Field(i)), key) {
			return t.Field(i), true
		}
	}
	return reflect.StructField{}, false
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}
