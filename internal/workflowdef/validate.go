package workflowdef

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
)

// MaxSteps is the most steps a workflow can have, counting steps inside branches.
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

// branchPos places a step inside a finished if.
type branchPos struct {
	ifID   string
	branch int
	top    bool
}

// scope is what a step can read: steps that always ran before it and steps inside finished ifs.
type scope struct {
	available   map[string]bool
	conditional map[string]branchPos
}

func (s scope) clone() scope {
	return scope{available: maps.Clone(s.available), conditional: maps.Clone(s.conditional)}
}

type definitionValidator struct {
	def         *Definition
	cat         *Catalog
	steps       map[string]Step
	fieldErrors FieldErrors
}

// Validate checks a definition against the catalog and returns every field error in one ErrValidation.
func Validate(def *Definition, cat *Catalog) error {
	v := &definitionValidator{def: def, cat: cat, steps: map[string]Step{}}

	if overMaxSteps(def.Steps) {
		v.addError("steps", fmt.Sprintf("must have at most %d steps, counting steps inside branches.", MaxSteps))
		return v.fieldErrors.Err()
	}

	v.checkShape()
	v.walk(def.Steps, "steps", scope{available: map[string]bool{}, conditional: map[string]branchPos{}})

	return v.fieldErrors.Err()
}

func (v *definitionValidator) addError(path, reason string) {
	v.fieldErrors = append(v.fieldErrors, NewFieldError(path, reason))
}

func (v *definitionValidator) checkShape() {
	if v.def.SchemaVersion != SchemaVersion {
		v.addError("schema_version", fmt.Sprintf("must be %d.", SchemaVersion))
	}
	if v.def.Trigger.Type != TriggerTypeAPI {
		v.addError("trigger.type", "must be api.")
	}

	for _, name := range slices.Sorted(maps.Keys(v.def.Inputs)) {
		if !inputNamePattern.MatchString(name) {
			v.addError("inputs."+name, "must start with a lowercase letter and use only lowercase letters, digits and _.")
		}
		if !slices.Contains(InputTypeValues, v.def.Inputs[name].Type) {
			v.addError("inputs."+name+".type", "must be one of string, number, boolean, timestamp.")
		}
	}

	if c := v.def.Concurrency; c != nil {
		ref, err := ParseRef(c.Key.Ref)
		switch {
		case !c.Key.IsRef() || c.Key.Or != nil || err != nil || ref.Input == "":
			v.addError("concurrency.key", "must be a reference to a run input.")
		case !v.inputDeclared(ref.Input):
			v.addError("concurrency.key", fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
		}
	}

	if len(v.def.Steps) == 0 {
		v.addError("steps", "must have at least one step.")
	}

	walkSteps(v.def.Steps, func(s Step) {
		if _, seen := v.steps[s.ID]; !seen {
			v.steps[s.ID] = s
		} else if s.ID != "" {
			v.addError("steps."+s.ID, "is used by more than one step.")
		}
	})
}

// overMaxSteps reports whether steps, counting those inside branches, exceed MaxSteps; it stops counting once they do.
func overMaxSteps(steps []Step) bool {
	count := 0
	var over func(list []Step) bool
	over = func(list []Step) bool {
		for _, s := range list {
			count++
			if count > MaxSteps || over(s.Then) || over(s.Else) {
				return true
			}
		}
		return false
	}
	return over(steps)
}

func (v *definitionValidator) inputDeclared(name string) bool {
	_, ok := v.def.Inputs[name]
	return ok
}

// walk validates a list of steps in order and returns the scope after them.
func (v *definitionValidator) walk(steps []Step, listPath string, sc scope) scope {
	for i, s := range steps {
		path := "steps." + s.ID
		if !stepIDPattern.MatchString(s.ID) {
			v.addError(fmt.Sprintf("%s[%d].id", listPath, i), "must be 1 to 50 lowercase letters, digits or _.")
		}

		switch {
		case s.Kind == StepKindAction:
			v.checkAction(s, path, sc)
			sc.available[s.ID] = true
		case s.Kind == StepKindIf && v.cat.branching:
			v.checkIf(s, path, sc)
			sc = v.joinBranches(s, path, sc)
		default:
			v.addError(path+".kind", "must be action.")
		}
	}
	return sc
}

func (v *definitionValidator) checkAction(s Step, path string, sc scope) {
	if s.Condition != "" {
		v.addError(path+".condition", "is only allowed on if steps.")
	}
	if len(s.Then) > 0 || len(s.Else) > 0 {
		v.addError(path+".then", "is only allowed on if steps.")
	}
	if s.Action == "" {
		v.addError(path+".action", "is required.")
		return
	}

	a, err := v.cat.Lookup(s.Action)
	if err != nil || a.Kind != ActionKindAction {
		v.addError(path+".action", fmt.Sprintf("refers to %s, which is not a workflow action.", s.Action))
		return
	}

	v.checkInputs(a, s, path, sc)
}

func (v *definitionValidator) checkIf(s Step, path string, sc scope) {
	if s.Action != "" {
		v.addError(path+".action", "is only allowed on action steps.")
	}
	if len(s.Inputs) > 0 {
		v.addError(path+".inputs", "is only allowed on action steps.")
	}
	if len(s.Then) == 0 {
		v.addError(path+".then", "must have at least one step.")
	}

	if s.Condition == "" {
		v.addError(path+".condition", "is required.")
		return
	}

	ast, err := CompileCondition(s.Condition)
	if err != nil {
		v.addError(path+".condition", err.Error()+".")
		return
	}

	refs, invalid := conditionRefs(ast)
	for _, chain := range invalid {
		v.addError(path+".condition", fmt.Sprintf("refers to %s, which is not a valid reference.", chain))
	}
	for _, ref := range refs {
		if ref.Input != "" {
			if !v.inputDeclared(ref.Input) {
				v.addError(path+".condition", fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
			}
			continue
		}
		if !sc.available[ref.StepID] {
			v.addError(path+".condition", fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
			continue
		}
		v.checkOutputKey(path+".condition", ref)
	}
}

// joinBranches walks both branches of an if and marks their steps as conditional after it.
func (v *definitionValidator) joinBranches(s Step, path string, sc scope) scope {
	branches := [][]Step{s.Then, s.Else}
	out := sc.clone()

	for b, steps := range branches {
		after := v.walk(steps, fmt.Sprintf("%s.%s", path, []string{"then", "else"}[b]), sc.clone())

		for id := range after.available {
			if !sc.available[id] {
				out.conditional[id] = branchPos{ifID: s.ID, branch: b, top: true}
			}
		}
		for id := range after.conditional {
			if _, ok := sc.conditional[id]; !ok {
				out.conditional[id] = branchPos{ifID: s.ID, branch: b}
			}
		}
	}
	return out
}

// checkInputs decodes the fixed values into the action's input struct and checks every reference.
func (v *definitionValidator) checkInputs(a *Action, s Step, path string, sc scope) {
	in := a.NewInput()
	inputsPath := path + ".inputs"
	reportedPaths := map[string]bool{}

	fixed := v.buildFixedInputs(reflect.TypeOf(in), s.Inputs, inputsPath, "", reportedPaths, a, sc)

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

	var fieldErrors FieldErrors
	if !ierr.As(in.Validate(), &fieldErrors) {
		return
	}
	for _, p := range fieldErrors {
		if !isReported(reportedPaths, p.Path) {
			v.fieldErrors = append(v.fieldErrors, p.under(inputsPath))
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
func (v *definitionValidator) buildFixedInputs(t reflect.Type, values map[string]Value, inputsPath, prefix string, reportedPaths map[string]bool, a *Action, sc scope) map[string]any {
	t = derefType(t)
	fields := map[string]reflect.StructField{}
	for i := range t.NumField() {
		fields[jsonName(t.Field(i))] = t.Field(i)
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
			out[name] = v.buildFixedInputs(f.Type, value.Fields, inputsPath, rel, reportedPaths, a, sc)
			continue
		}

		switch {
		case value.IsGroup():
			reportedPaths[rel] = true
			v.addError(path, "must be a single value, not an object.")
		case value.IsRef():
			reportedPaths[rel] = true
			v.checkRef(path, value, isRequired(f), sc)
		default:
			out[name] = value.Fixed
		}
	}
	return out
}

// checkRef checks a reference and its $or fallback against the scope at the step.
func (v *definitionValidator) checkRef(path string, value Value, required bool, sc scope) {
	ref, ok := v.parseRef(path, value.Ref)
	if !ok || !v.inScope(path, ref, sc) {
		return
	}
	if value.Or != nil && value.Or.IsRef() {
		or, ok := v.parseRef(path, value.Or.Ref)
		if !ok || !v.inScope(path, or, sc) {
			return
		}
	}

	if ref.Input != "" || sc.available[ref.StepID] {
		return
	}
	if !required || v.orIsTotal(value.Or, sc.conditional[ref.StepID], sc) {
		return
	}
	v.addError(path, fmt.Sprintf("refers to %s, which may not have run; add a $or that is set on every path.", ref))
}

func (v *definitionValidator) parseRef(path, s string) (Ref, bool) {
	ref, err := ParseRef(s)
	if err != nil {
		v.addError(path, fmt.Sprintf("refers to %s, which is not a valid reference.", s))
		return Ref{}, false
	}
	return ref, true
}

// inScope reports whether a step can read the reference, at least on some paths; otherwise it records a field error.
func (v *definitionValidator) inScope(path string, ref Ref, sc scope) bool {
	if ref.Input != "" {
		if !v.inputDeclared(ref.Input) {
			v.addError(path, fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
			return false
		}
		return true
	}

	if !v.checkOutputKey(path, ref) {
		return false
	}
	if _, conditional := sc.conditional[ref.StepID]; conditional || sc.available[ref.StepID] {
		return true
	}
	v.addError(path, fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
	return false
}

// orIsTotal reports whether an in-scope fallback is set whenever the referenced step inside an if did not run.
func (v *definitionValidator) orIsTotal(or *Value, at branchPos, sc scope) bool {
	if or == nil {
		return false
	}
	if !or.IsRef() {
		return or.Fixed != nil
	}

	ref, _ := ParseRef(or.Ref)
	if ref.Input != "" {
		return v.def.Inputs[ref.Input].Required
	}
	if sc.available[ref.StepID] {
		return true
	}

	other := sc.conditional[ref.StepID]
	return at.top && other.top && other.ifID == at.ifID && other.branch != at.branch
}

// checkOutputKey reports whether the referenced step has the output key; otherwise it records a field error.
func (v *definitionValidator) checkOutputKey(path string, ref Ref) bool {
	s, ok := v.steps[ref.StepID]
	if !ok {
		v.addError(path, fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
		return false
	}

	if s.Kind != StepKindAction {
		v.addError(path, fmt.Sprintf("refers to %s, but if steps have no output.", ref))
		return false
	}

	a, err := v.cat.Lookup(s.Action)
	if err != nil {
		return false
	}
	if !slices.Contains(a.outputKeys(), ref.OutputKey) {
		v.addError(path, fmt.Sprintf("refers to %s, but %s has no output %s.", ref, a.Name, ref.OutputKey))
		return false
	}
	return true
}

// FixedEntityRefs returns the fixed ids of x-entity fields, so the caller can check they exist.
func FixedEntityRefs(def *Definition, cat *Catalog) []EntityRef {
	var out []EntityRef
	walkSteps(def.Steps, func(s Step) {
		if s.Kind != StepKindAction {
			return
		}
		a, err := cat.Lookup(s.Action)
		if err != nil || a.Kind != ActionKindAction {
			return
		}
		out = append(out, fixedEntityRefs(reflect.TypeOf(a.NewInput()), s.Inputs, "steps."+s.ID+".inputs")...)
	})
	return out
}

func fixedEntityRefs(t reflect.Type, values map[string]Value, path string) []EntityRef {
	t = derefType(t)
	var out []EntityRef
	for i := range t.NumField() {
		f := t.Field(i)
		value, ok := values[jsonName(f)]
		if !ok {
			continue
		}
		fieldPath := path + "." + jsonName(f)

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
	t = derefType(t)
	return t.Kind() == reflect.Struct && t != timeType
}

func isRequired(f reflect.StructField) bool {
	return slices.Contains(strings.Split(f.Tag.Get("validate"), ","), "required")
}

func jsonKind(t reflect.Type) string {
	switch derefType(t).Kind() {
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
