package workflows

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/workflows/actions"
	"github.com/samber/lo"
)

// RunState is what references can read while a run walks its steps.
type RunState struct {
	Input   map[string]any
	Outputs map[string]map[string]any
}

func (st RunState) lookup(raw string) (any, bool) {
	ref, err := ParseRef(raw)
	if err != nil {
		return nil, false
	}

	var v any
	var ok bool
	if ref.Input != "" {
		v, ok = st.Input[ref.Input]
	} else {
		v, ok = st.Outputs[ref.StepID][ref.OutputKey]
	}
	return v, ok && v != nil
}

func (st RunState) resolve(v Value) (any, bool) {
	switch {
	case v.IsRef():
		return st.lookup(v.Ref)
	case v.IsGroup():
		out := ResolveInputs(v.Fields, st)
		return out, len(out) > 0
	default:
		return v.Fixed, true
	}
}

// ResolveInputs resolves a step's inputs; a reference with nothing to read is left out.
func ResolveInputs(inputs map[string]Value, st RunState) map[string]any {
	out := make(map[string]any, len(inputs))
	for name, v := range inputs {
		if resolved, ok := st.resolve(v); ok {
			out[name] = resolved
		}
	}
	return out
}

// CheckRunInput checks a trigger's input against the declared inputs.
func (d *Definition) CheckRunInput(input map[string]any) error {
	var fieldErrors actions.FieldErrors

	names := make([]string, 0, len(input))
	for name := range input {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		if _, ok := d.Inputs[name]; !ok {
			fieldErrors = append(fieldErrors, actions.FieldError{Path: "input." + name, Message: fmt.Sprintf("Input %s isn't defined by this workflow.", name)})
		}
	}

	declared := lo.Keys(d.Inputs)
	slices.Sort(declared)

	for _, name := range declared {
		spec := d.Inputs[name]
		v, ok := input[name]
		if !ok || v == nil {
			if spec.Required {
				fieldErrors = append(fieldErrors, actions.FieldError{Path: "input." + name, Message: fmt.Sprintf("Input %s is required.", name)})
			}
			continue
		}

		if !matchesInputType(v, spec.Type) {
			fieldErrors = append(fieldErrors, actions.FieldError{Path: "input." + name, Message: fmt.Sprintf("Input %s must be a %s.", name, spec.Type)})
		}
	}

	return fieldErrors.Err()
}

func matchesInputType(v any, t InputType) bool {
	switch t {
	case InputTypeString:
		_, ok := v.(string)
		return ok
	case InputTypeNumber:
		switch v.(type) {
		case float64, float32, int, int32, int64, json.Number:
			return true
		}
		return false
	case InputTypeBoolean:
		_, ok := v.(bool)
		return ok
	case InputTypeTimestamp:
		s, ok := v.(string)
		if !ok {
			return false
		}
		_, err := time.Parse(time.RFC3339, s)
		return err == nil
	default:
		return false
	}
}
