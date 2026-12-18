package workflows

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/workflows/actions"
)

// MaxSteps is the most steps a workflow can have.
const MaxSteps = 50

var (
	stepIDPattern    = regexp.MustCompile(`^[a-z0-9_]{1,50}$`)
	inputNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	timeType         = reflect.TypeOf(time.Time{})
)

// EntityRef is a fixed id of an entity in a step input.
type EntityRef struct {
	Path   string
	Entity string
	ID     string
}

type definitionValidator struct {
	def         *Definition
	cat         *actions.Catalog
	steps       map[string]Step
	fieldErrors actions.FieldErrors
}

// Validate checks a definition against the catalog and returns every field error in one ErrValidation.
func Validate(def *Definition, cat *actions.Catalog) error {
	v := &definitionValidator{def: def, cat: cat, steps: map[string]Step{}}

	if len(def.Steps) > MaxSteps {
		v.addError("steps", fmt.Sprintf("must have at most %d steps.", MaxSteps))
		return v.fieldErrors.Err()
	}

	v.checkShape()
	v.checkSteps()

	return v.fieldErrors.Err()
}

func (v *definitionValidator) addError(path, reason string) {
	v.fieldErrors = append(v.fieldErrors, actions.NewFieldError(path, reason))
}

func (v *definitionValidator) checkShape() {
	if v.def.SchemaVersion != SchemaVersion {
		v.addError("schema_version", fmt.Sprintf("must be %d.", SchemaVersion))
	}
	if v.def.Trigger.Type.Validate() != nil {
		v.addError("trigger.type", "must be manual.")
	}

	for _, name := range slices.Sorted(maps.Keys(v.def.Inputs)) {
		if !inputNamePattern.MatchString(name) {
			v.addError("inputs."+name, "must start with a lowercase letter and use only lowercase letters, digits and _.")
		}
		if !slices.Contains(InputTypeValues, v.def.Inputs[name].Type) {
			v.addError("inputs."+name+".type", "must be one of string, number, boolean, timestamp.")
		}
	}

	if len(v.def.Steps) == 0 {
		v.addError("steps", "must have at least one step.")
	}

	for _, s := range v.def.Steps {
		if _, seen := v.steps[s.ID]; !seen {
			v.steps[s.ID] = s
		} else if s.ID != "" {
			v.addError("steps."+s.ID, "is used by more than one step.")
		}
	}
}

func (v *definitionValidator) inputDeclared(name string) bool {
	_, ok := v.def.Inputs[name]
	return ok
}

// checkSteps validates the steps in order; a step can read the outputs of the steps before it.
func (v *definitionValidator) checkSteps() {
	earlier := map[string]bool{}
	for i, s := range v.def.Steps {
		path := "steps." + s.ID
		if !stepIDPattern.MatchString(s.ID) {
			path = fmt.Sprintf("steps[%d]", i)
			v.addError(path+".id", "must be 1 to 50 lowercase letters, digits or _.")
		}

		if s.Kind != StepKindAction {
			v.addError(path+".kind", "must be action.")
			continue
		}
		v.checkAction(s, path, earlier)
		earlier[s.ID] = true
	}
}

func (v *definitionValidator) checkAction(s Step, path string, earlier map[string]bool) {
	if s.Action == "" {
		v.addError(path+".action", "is required.")
		return
	}

	a, err := v.cat.Lookup(s.Action)
	if err != nil {
		v.addError(path+".action", fmt.Sprintf("refers to %s, which is not a workflow action.", s.Action))
		return
	}

	v.checkInputs(a, s, path, earlier)
}

// checkInputs decodes the fixed values into the action's input struct and checks every reference.
func (v *definitionValidator) checkInputs(a *actions.Action, s Step, path string, earlier map[string]bool) {
	in := a.NewInput()
	inputsPath := path + ".inputs"
	reportedPaths := map[string]bool{}

	fixed := v.buildFixedInputs(reflect.TypeOf(in), s.Inputs, inputsPath, "", reportedPaths, a, earlier)

	raw, err := json.Marshal(fixed)
	if err != nil {
		v.addError(inputsPath, "can't be read.")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		var typeErr *json.UnmarshalTypeError
		if ierr.As(err, &typeErr) && typeErr.Field != "" {
			v.addError(inputsPath+"."+decoderPath(typeErr.Field), fmt.Sprintf("must be %s.", jsonKind(typeErr.Type)))
		} else {
			v.addError(inputsPath, "can't be read.")
		}
		return
	}

	var fieldErrors actions.FieldErrors
	if !ierr.As(in.Validate(), &fieldErrors) {
		return
	}
	for _, p := range fieldErrors {
		if !isReported(reportedPaths, p.Path) {
			v.fieldErrors = append(v.fieldErrors, p.Under(inputsPath))
		}
	}
}

func isReported(reportedPaths map[string]bool, path string) bool {
	for skip := range reportedPaths {
		if path == skip || strings.HasPrefix(path, skip+".") {
			return true
		}
	}
	return false
}

// buildFixedInputs builds the JSON object of fixed values for a struct type; reportedPaths gets the leaves it left out on purpose.
func (v *definitionValidator) buildFixedInputs(t reflect.Type, values map[string]Value, inputsPath, prefix string, reportedPaths map[string]bool, a *actions.Action, earlier map[string]bool) map[string]any {
	t = actions.DerefType(t)
	fields := map[string]reflect.StructField{}
	for i := range t.NumField() {
		fields[actions.JSONName(t.Field(i))] = t.Field(i)
	}

	out := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		value := values[name]
		rel := strings.TrimPrefix(prefix+"."+name, ".")
		path := inputsPath + "." + rel

		f, ok := fields[name]
		if !ok {
			v.addError(path, fmt.Sprintf("is not an input of %s.", a.Name))
			continue
		}

		if value.parseError != "" {
			reportedPaths[rel] = true
			v.addError(path, value.parseError)
			continue
		}

		if isGroupType(f.Type) {
			if !value.IsGroup() {
				reportedPaths[rel] = true
				v.addError(path, "must be an object.")
				continue
			}
			out[name] = v.buildFixedInputs(f.Type, value.Fields, inputsPath, rel, reportedPaths, a, earlier)
			continue
		}

		switch {
		case value.IsGroup():
			reportedPaths[rel] = true
			v.addError(path, "must be a single value, not an object.")
		case value.IsRef():
			reportedPaths[rel] = true
			v.checkRef(path, value, earlier)
		default:
			out[name] = value.Fixed
		}
	}
	return out
}

// checkRef checks that a reference names a declared run input or an output of an earlier step.
func (v *definitionValidator) checkRef(path string, value Value, earlier map[string]bool) {
	ref, ok := v.parseRef(path, value.Ref)
	if !ok {
		return
	}

	if ref.Input != "" {
		if !v.inputDeclared(ref.Input) {
			v.addError(path, fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
		}
		return
	}

	if !v.checkOutputKey(path, ref) {
		return
	}
	if !earlier[ref.StepID] {
		v.addError(path, fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
	}
}

func (v *definitionValidator) parseRef(path, s string) (Ref, bool) {
	ref, err := ParseRef(s)
	if err != nil {
		v.addError(path, fmt.Sprintf("refers to %s, which is not a valid reference.", s))
		return Ref{}, false
	}
	return ref, true
}

// checkOutputKey reports whether the referenced step has the output key; otherwise it records a field error.
func (v *definitionValidator) checkOutputKey(path string, ref Ref) bool {
	s, ok := v.steps[ref.StepID]
	if !ok {
		v.addError(path, fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
		return false
	}

	a, err := v.cat.Lookup(s.Action)
	if err != nil {
		return false
	}
	if !slices.Contains(a.OutputKeys(), ref.OutputKey) {
		v.addError(path, fmt.Sprintf("refers to %s, but %s has no output %s.", ref, a.Name, ref.OutputKey))
		return false
	}
	return true
}

// FixedEntityRefs returns the fixed ids of x-entity fields, so the caller can check they exist.
func FixedEntityRefs(def *Definition, cat *actions.Catalog) []EntityRef {
	var out []EntityRef
	for _, s := range def.Steps {
		a, err := cat.Lookup(s.Action)
		if err != nil {
			continue
		}
		out = append(out, fixedEntityRefs(reflect.TypeOf(a.NewInput()), s.Inputs, "steps."+s.ID+".inputs")...)
	}
	return out
}

func fixedEntityRefs(t reflect.Type, values map[string]Value, path string) []EntityRef {
	t = actions.DerefType(t)
	var out []EntityRef
	for i := range t.NumField() {
		f := t.Field(i)
		value, ok := values[actions.JSONName(f)]
		if !ok {
			continue
		}
		fieldPath := path + "." + actions.JSONName(f)

		if isGroupType(f.Type) {
			out = append(out, fixedEntityRefs(f.Type, value.Fields, fieldPath)...)
			continue
		}

		entity := entityOf(f)
		id, isString := value.Fixed.(string)
		if entity != "" && !value.IsRef() && isString && id != "" {
			out = append(out, EntityRef{Path: fieldPath, Entity: entity, ID: id})
		}
	}
	return out
}

func entityOf(f reflect.StructField) string {
	for _, extra := range strings.Split(f.Tag.Get("jsonschema_extras"), ",") {
		if entity, ok := strings.CutPrefix(extra, "x-entity="); ok {
			return entity
		}
	}
	return ""
}

func isGroupType(t reflect.Type) bool {
	t = actions.DerefType(t)
	return t.Kind() == reflect.Struct && t != timeType
}

func jsonKind(t reflect.Type) string {
	switch actions.DerefType(t).Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "a boolean"
	case reflect.Int, reflect.Int32, reflect.Int64, reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		return "a list"
	default:
		return "an object"
	}
}
