package workflows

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
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/workflows/actions"
)

// SchemaVersion is the definition format this release reads.
const SchemaVersion = 1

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

type StepKind string

const (
	StepKindAction StepKind = "action"
)

// Definition is the saved body of a workflow definition version.
type Definition struct {
	SchemaVersion int                  `json:"schema_version"`
	Trigger       Trigger              `json:"trigger"`
	Inputs        map[string]InputSpec `json:"inputs,omitempty"`
	Steps         []Step               `json:"steps"`
}

// Trigger says how runs start.
type Trigger struct {
	Type types.WorkflowTriggerType `json:"type"`
}

// InputSpec declares a run input.
type InputSpec struct {
	Type     InputType `json:"type"`
	Required bool      `json:"required,omitempty"`
}

// Step is one step of the workflow; steps run in order.
type Step struct {
	ID     string           `json:"id"`
	Kind   StepKind         `json:"kind"`
	Action string           `json:"action,omitempty"`
	Inputs map[string]Value `json:"inputs,omitempty"`
}

// MaxDefinitionBytes is the size limit of a definition sent to be saved.
const MaxDefinitionBytes = 256 << 10

// CheckDefinitionSize refuses a definition sent to be saved that is over the limit. Stored definitions are not
// checked again: Postgres returns jsonb with extra whitespace.
func CheckDefinitionSize(raw json.RawMessage) error {
	if len(raw) > MaxDefinitionBytes {
		return actions.FieldErrors{actions.NewFieldError("definition", fmt.Sprintf("must be at most %d KB.", MaxDefinitionBytes>>10))}.Err()
	}
	return nil
}

// ParseDefinition strictly decodes a definition; shape errors come back as actions.FieldErrors.
func ParseDefinition(raw json.RawMessage) (*Definition, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var def Definition
	if err := dec.Decode(&def); err != nil {
		return nil, actions.FieldErrors{decodeFieldError(err, raw)}.Err()
	}
	if dec.More() {
		return nil, actions.FieldErrors{actions.NewFieldError("definition", "must be a single JSON object.")}.Err()
	}

	return &def, nil
}

// decodeFieldError turns a JSON decode error into a field error at the field it names.
func decodeFieldError(err error, raw json.RawMessage) actions.FieldError {
	var typeErr *json.UnmarshalTypeError
	if ierr.As(err, &typeErr) {
		path := stepsPath(raw, typeErr.Field)
		if path == "" {
			path = "definition"
		}
		return actions.NewFieldError(path, fmt.Sprintf("must be %s.", jsonKind(typeErr.Type)))
	}

	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		if unquoted, err := strconv.Unquote(name); err == nil {
			name = unquoted
		}
		path := name
		if field, found := unknownFieldPath(raw, reflect.TypeOf(Definition{}), "", name); found {
			path = stepsPath(raw, field)
		}
		return actions.NewFieldError(path, "is not a field of a workflow definition.")
	}

	return actions.NewFieldError("definition", "must be a JSON object.")
}

// decoderPath turns a decoder field path such as steps.0.id into steps[0].id.
func decoderPath(field string) string {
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

// stepsPath turns a decoder field path such as steps.1.id into an error path that names the step by its id,
// as Validate does: steps.c.id, or steps[1].id when that step has no valid id.
func stepsPath(raw json.RawMessage, field string) string {
	if field == "" {
		return ""
	}

	parts := strings.Split(field, ".")
	path, node := "", raw
	for i := 0; i < len(parts); i++ {
		if node != nil && i+1 < len(parts) {
			if step, ok := stepAt(node, parts[i], parts[i+1]); ok {
				if id := validStepID(step); id != "" {
					path = "steps." + id
				} else {
					path = joinPath(path, parts[i]) + "[" + parts[i+1] + "]"
				}
				node = step
				i++
				continue
			}
		}

		node = nil
		if i > 0 && isIndex(parts[i]) {
			path += "[" + parts[i] + "]"
		} else {
			path = joinPath(path, parts[i])
		}
	}
	return path
}

// stepAt returns item index of the steps list in the object node.
func stepAt(node json.RawMessage, list, index string) (json.RawMessage, bool) {
	if list != "steps" {
		return nil, false
	}
	i, err := strconv.Atoi(index)
	if err != nil {
		return nil, false
	}

	var obj map[string]json.RawMessage
	var items []json.RawMessage
	if json.Unmarshal(node, &obj) != nil || json.Unmarshal(obj[list], &items) != nil || i < 0 || i >= len(items) {
		return nil, false
	}
	return items[i], true
}

func validStepID(step json.RawMessage) string {
	var s struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(step, &s) != nil || !stepIDPattern.MatchString(s.ID) {
		return ""
	}
	return s.ID
}

func isIndex(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

// unknownFieldPath finds the first key called name that isn't a field of the struct holding it, and returns its path.
func unknownFieldPath(raw json.RawMessage, t reflect.Type, prefix, name string) (string, bool) {
	t = actions.DerefType(t)
	if reflect.PointerTo(t).Implements(unmarshalerType) {
		return "", false
	}

	switch t.Kind() {
	case reflect.Struct:
		return unknownStructFieldPath(raw, t, prefix, name)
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
			if found, ok := unknownFieldPath(item, t.Elem(), joinPath(prefix, strconv.Itoa(i)), name); ok {
				return found, true
			}
		}
	}
	return "", false
}

func unknownStructFieldPath(raw json.RawMessage, t reflect.Type, prefix, name string) (string, bool) {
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
	return "", false
}

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

// fieldByJSONName matches a key to a struct field the way the decoder does, ignoring case.
func fieldByJSONName(t reflect.Type, key string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		if strings.EqualFold(actions.JSONName(t.Field(i)), key) {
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
