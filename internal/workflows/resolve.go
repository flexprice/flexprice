package workflowdef

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/samber/lo"
)

const (
	// maxConcurrencyValueLength matches the concurrency_value column.
	maxConcurrencyValueLength = 255
	conditionEvalCostLimit    = 100000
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
		if out, ok := st.lookup(v.Ref); ok {
			return out, true
		}
		if v.Or != nil {
			return st.resolve(*v.Or)
		}
		return nil, false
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

// EvaluateCondition runs a condition against the run state; steps.<id>.output.<key> reads a step's output.
func EvaluateCondition(expr string, st RunState) (bool, error) {
	ast, err := CompileCondition(expr)
	if err != nil {
		return false, &StepError{Code: ErrorCodeConditionError, Message: fmt.Sprintf("The condition %s.", err)}
	}

	prg, err := conditionEnv.Program(ast, cel.CostLimit(conditionEvalCostLimit))
	if err != nil {
		return false, &StepError{Code: ErrorCodeConditionError, Message: fmt.Sprintf("The condition couldn't be prepared: %s.", err)}
	}

	steps := make(map[string]any, len(st.Outputs))
	for id, output := range st.Outputs {
		steps[id] = map[string]any{"output": output}
	}

	input := st.Input
	if input == nil {
		input = map[string]any{}
	}

	out, _, err := prg.Eval(map[string]any{"input": input, "steps": steps})
	if err != nil {
		return false, &StepError{Code: ErrorCodeConditionError, Message: fmt.Sprintf("The condition couldn't be evaluated: %s.", err)}
	}

	result, ok := out.Value().(bool)
	if !ok {
		return false, &StepError{Code: ErrorCodeConditionError, Message: fmt.Sprintf("The condition must give true or false, not %v.", out.Value())}
	}
	return result, nil
}

// SelectBranch returns the steps an if step runs: then, else, or none.
func SelectBranch(step Step, st RunState) ([]Step, error) {
	ok, err := EvaluateCondition(step.Condition, st)
	if err != nil {
		var stepErr *StepError
		if errors.As(err, &stepErr) {
			stepErr.Message = "Step " + step.ID + ": " + stepErr.Message
		}
		return nil, err
	}

	if ok {
		return step.Then, nil
	}
	return step.Else, nil
}

// CheckRunInput checks a trigger's input against the declared inputs.
func (d *Definition) CheckRunInput(input map[string]any) error {
	var problems Problems

	names := make([]string, 0, len(input))
	for name := range input {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		if _, ok := d.Inputs[name]; !ok {
			problems = append(problems, Problem{Path: "input." + name, Message: fmt.Sprintf("Input %s isn't defined by this workflow.", name)})
		}
	}

	declared := lo.Keys(d.Inputs)
	slices.Sort(declared)

	for _, name := range declared {
		spec := d.Inputs[name]
		v, ok := input[name]
		if !ok || v == nil {
			if spec.Required {
				problems = append(problems, Problem{Path: "input." + name, Message: fmt.Sprintf("Input %s is required.", name)})
			}
			continue
		}

		if !matchesInputType(v, spec.Type) {
			problems = append(problems, Problem{Path: "input." + name, Message: fmt.Sprintf("Input %s must be a %s.", name, spec.Type)})
		}
	}

	if len(d.ConcurrencyValue(input)) > maxConcurrencyValueLength {
		name := d.concurrencyInput()
		problems = append(problems, Problem{Path: "input." + name, Message: fmt.Sprintf("Input %s must be at most %d characters.", name, maxConcurrencyValueLength)})
	}

	return problems.Err()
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

func (d *Definition) concurrencyInput() string {
	if d.Concurrency == nil {
		return ""
	}
	ref, err := ParseRef(d.Concurrency.Key.Ref)
	if err != nil {
		return ""
	}
	return ref.Input
}

// ConcurrencyValue returns the run's concurrency value, or "" when the workflow has no key or the input is absent.
func (d *Definition) ConcurrencyValue(input map[string]any) string {
	name := d.concurrencyInput()
	if name == "" {
		return ""
	}

	switch v := input[name].(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	default:
		return fmt.Sprint(v)
	}
}

// ActionSteps returns every action step, branches included.
func (d *Definition) ActionSteps() []Step {
	var out []Step
	walkSteps(d.Steps, func(s Step) {
		if s.Kind == StepKindAction {
			out = append(out, s)
		}
	})
	return out
}
