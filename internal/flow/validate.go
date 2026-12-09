package flow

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

// MaxSteps is the most steps a flow can have, counting steps inside branches.
const MaxSteps = 50

var (
	stepIDPattern    = regexp.MustCompile(`^[a-z0-9_]+$`)
	inputNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	timeType         = reflect.TypeOf(time.Time{})
)

// EntityRef is a fixed id of an entity in a step input.
type EntityRef struct {
	Path   string
	Entity string
	ID     string
}

// branchRef places a step inside a finished if.
type branchRef struct {
	ifID   string
	branch int
	top    bool
}

// scope is what a step can read: steps that always ran before it and steps inside finished ifs.
type scope struct {
	available   map[string]bool
	conditional map[string]branchRef
}

func (s scope) clone() scope {
	return scope{available: maps.Clone(s.available), conditional: maps.Clone(s.conditional)}
}

type validation struct {
	def      *Definition
	cat      *Catalog
	steps    map[string]Step
	problems Problems
}

// Validate checks a definition against the catalog and returns every problem in one ErrValidation.
func Validate(def *Definition, cat *Catalog) error {
	v := &validation{def: def, cat: cat, steps: map[string]Step{}}

	v.checkShape()
	v.walk(def.Steps, "steps", scope{available: map[string]bool{}, conditional: map[string]branchRef{}})

	return v.problems.asError()
}

func (v *validation) add(path, reason string) {
	v.problems = append(v.problems, newProblem(path, reason))
}

func (v *validation) checkShape() {
	if v.def.SchemaVersion != SchemaVersion {
		v.add("schema_version", fmt.Sprintf("must be %d.", SchemaVersion))
	}
	if v.def.Trigger.Type != TriggerTypeAPI {
		v.add("trigger.type", "must be api.")
	}

	for _, name := range slices.Sorted(maps.Keys(v.def.Inputs)) {
		if !inputNamePattern.MatchString(name) {
			v.add("inputs."+name, "must start with a lowercase letter and use only lowercase letters, digits and _.")
		}
		if !slices.Contains(InputTypeValues, v.def.Inputs[name].Type) {
			v.add("inputs."+name+".type", "must be one of string, number, boolean, timestamp.")
		}
	}

	if c := v.def.Concurrency; c != nil {
		ref, err := ParseRef(c.Key.Ref)
		switch {
		case !c.Key.IsRef() || c.Key.Or != nil || err != nil || ref.Input == "":
			v.add("concurrency.key", "must be a reference to a run input.")
		case !v.inputDeclared(ref.Input):
			v.add("concurrency.key", fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
		}
	}

	if len(v.def.Steps) == 0 {
		v.add("steps", "must have at least one step.")
	}

	count := 0
	walkSteps(v.def.Steps, func(s Step) {
		count++
		if _, seen := v.steps[s.ID]; !seen {
			v.steps[s.ID] = s
		} else if s.ID != "" {
			v.add("steps."+s.ID, "is used by more than one step.")
		}
	})
	if count > MaxSteps {
		v.add("steps", fmt.Sprintf("has %d steps; a flow can have at most %d.", count, MaxSteps))
	}
}

func (v *validation) inputDeclared(name string) bool {
	_, ok := v.def.Inputs[name]
	return ok
}

// walk validates a list of steps in order and returns the scope after them.
func (v *validation) walk(steps []Step, listPath string, sc scope) scope {
	for i, s := range steps {
		path := "steps." + s.ID
		if !stepIDPattern.MatchString(s.ID) {
			v.add(fmt.Sprintf("%s[%d].id", listPath, i), "must use only lowercase letters, digits and _.")
		}

		switch s.Kind {
		case StepKindAction:
			v.checkAction(s, path, sc)
			sc.available[s.ID] = true
		case StepKindIf:
			v.checkIf(s, path, sc)
			sc = v.joinBranches(s, path, sc)
		default:
			v.add(path+".kind", "must be action or if.")
		}
	}
	return sc
}

func (v *validation) checkAction(s Step, path string, sc scope) {
	if s.Condition != "" {
		v.add(path+".condition", "is only allowed on if steps.")
	}
	if len(s.Then) > 0 || len(s.Else) > 0 {
		v.add(path+".then", "is only allowed on if steps.")
	}
	if s.Action == "" {
		v.add(path+".action", "is required.")
		return
	}

	a, err := v.cat.Lookup(s.Action)
	if err != nil || a.Kind != ActionKindAction {
		v.add(path+".action", fmt.Sprintf("refers to %s, which is not a flow action.", s.Action))
		return
	}

	v.checkInputs(a, s, path, sc)
}

func (v *validation) checkIf(s Step, path string, sc scope) {
	if s.Action != "" {
		v.add(path+".action", "is only allowed on action steps.")
	}
	if len(s.Inputs) > 0 {
		v.add(path+".inputs", "is only allowed on action steps.")
	}
	if len(s.Then) == 0 {
		v.add(path+".then", "must have at least one step.")
	}

	if s.Condition == "" {
		v.add(path+".condition", "is required.")
		return
	}

	ast, err := CompileCondition(s.Condition)
	if err != nil {
		v.add(path+".condition", err.Error()+".")
		return
	}

	refs, invalid := conditionRefs(ast)
	for _, chain := range invalid {
		v.add(path+".condition", fmt.Sprintf("refers to %s, which is not a valid reference.", chain))
	}
	for _, ref := range refs {
		if ref.Input != "" {
			if !v.inputDeclared(ref.Input) {
				v.add(path+".condition", fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
			}
			continue
		}
		if !sc.available[ref.StepID] {
			v.add(path+".condition", fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
			continue
		}
		v.checkOutputKey(path+".condition", ref)
	}
}

// joinBranches walks both branches of an if and marks their steps as conditional after it.
func (v *validation) joinBranches(s Step, path string, sc scope) scope {
	branches := [][]Step{s.Then, s.Else}
	out := sc.clone()

	for b, steps := range branches {
		after := v.walk(steps, fmt.Sprintf("%s.%s", path, []string{"then", "else"}[b]), sc.clone())

		for id := range after.available {
			if !sc.available[id] {
				out.conditional[id] = branchRef{ifID: s.ID, branch: b, top: slices.ContainsFunc(steps, func(st Step) bool { return st.ID == id })}
			}
		}
		for id := range after.conditional {
			if _, ok := sc.conditional[id]; !ok {
				out.conditional[id] = branchRef{ifID: s.ID, branch: b}
			}
		}
	}
	return out
}

// checkInputs decodes the fixed values into the action's input struct and checks every reference.
func (v *validation) checkInputs(a *Action, s Step, path string, sc scope) {
	in := a.NewInput()
	inputsPath := path + ".inputs"
	skipPaths := map[string]bool{}

	fixed := v.assemble(reflect.TypeOf(in), s.Inputs, inputsPath, "", skipPaths, a, sc)

	raw, err := json.Marshal(fixed)
	if err != nil {
		v.add(inputsPath, "can't be read.")
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		var typeErr *json.UnmarshalTypeError
		if ierr.As(err, &typeErr) && typeErr.Field != "" {
			v.add(inputsPath+"."+typeErr.Field, fmt.Sprintf("must be a %s.", jsonKind(typeErr.Type)))
		} else {
			v.add(inputsPath, "can't be read: "+strings.TrimPrefix(err.Error(), "json: ")+".")
		}
		return
	}

	var problems Problems
	if !ierr.As(in.Validate(), &problems) {
		return
	}
	for _, p := range problems {
		if !skipped(skipPaths, p.Path) {
			v.problems = append(v.problems, p.under(inputsPath))
		}
	}
}

func skipped(skipPaths map[string]bool, path string) bool {
	for skip := range skipPaths {
		if path == skip || strings.HasPrefix(path, skip+".") {
			return true
		}
	}
	return false
}

// assemble builds the JSON object of fixed values for a struct type; skipPaths gets the leaves it left out on purpose.
func (v *validation) assemble(t reflect.Type, values map[string]Value, inputsPath, prefix string, skipPaths map[string]bool, a *Action, sc scope) map[string]any {
	t = indirect(t)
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
			v.add(path, fmt.Sprintf("is not an input of %s.", a.Name))
			continue
		}

		if isGroupType(f.Type) {
			if !value.IsGroup() {
				skipPaths[rel] = true
				v.add(path, "must be an object.")
				continue
			}
			out[name] = v.assemble(f.Type, value.Fields, inputsPath, rel, skipPaths, a, sc)
			continue
		}

		switch {
		case value.IsGroup():
			skipPaths[rel] = true
			v.add(path, "must be a single value, not an object.")
		case value.IsRef():
			skipPaths[rel] = true
			v.checkRef(path, value, isRequired(f), sc)
		default:
			out[name] = value.Fixed
		}
	}
	return out
}

// checkRef checks a reference and its $or fallback against the scope at the step.
func (v *validation) checkRef(path string, value Value, required bool, sc scope) {
	ref, ok := v.parseRef(path, value.Ref)
	if !ok {
		return
	}
	if value.Or != nil && value.Or.IsRef() {
		if _, ok := v.parseRef(path, value.Or.Ref); !ok {
			return
		}
	}

	if ref.Input != "" {
		if !v.inputDeclared(ref.Input) {
			v.add(path, fmt.Sprintf("refers to %s, which isn't declared in inputs.", ref))
		}
		return
	}

	if !v.checkOutputKey(path, ref) {
		return
	}

	if sc.available[ref.StepID] {
		return
	}

	at, conditional := sc.conditional[ref.StepID]
	if !conditional {
		v.add(path, fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
		return
	}

	if !required || v.orIsTotal(value.Or, at, sc) {
		return
	}
	v.add(path, fmt.Sprintf("refers to %s, which may not have run; add a $or that is set on every path.", ref))
}

func (v *validation) parseRef(path, s string) (Ref, bool) {
	ref, err := ParseRef(s)
	if err != nil {
		v.add(path, fmt.Sprintf("refers to %s, which is not a valid reference.", s))
		return Ref{}, false
	}
	return ref, true
}

// orIsTotal reports whether a fallback is set whenever the referenced step inside an if did not run.
func (v *validation) orIsTotal(or *Value, at branchRef, sc scope) bool {
	if or == nil {
		return false
	}
	if !or.IsRef() {
		return true
	}

	ref, _ := ParseRef(or.Ref)
	if ref.Input != "" {
		return v.inputDeclared(ref.Input)
	}
	if !v.checkOutputKey("", ref) {
		return false
	}
	if sc.available[ref.StepID] {
		return true
	}

	other, ok := sc.conditional[ref.StepID]
	return ok && at.top && other.top && other.ifID == at.ifID && other.branch != at.branch
}

// checkOutputKey reports whether the referenced step has the output key; with a path it records the problem.
func (v *validation) checkOutputKey(path string, ref Ref) bool {
	s, ok := v.steps[ref.StepID]
	if !ok {
		if path != "" {
			v.add(path, fmt.Sprintf("refers to %s, which isn't available at this step.", ref))
		}
		return false
	}

	if s.Kind != StepKindAction {
		if path != "" {
			v.add(path, fmt.Sprintf("refers to %s, but if steps have no output.", ref))
		}
		return false
	}

	a, err := v.cat.Lookup(s.Action)
	if err != nil {
		return false
	}
	if !slices.Contains(a.outputKeys(), ref.OutputKey) {
		if path != "" {
			v.add(path, fmt.Sprintf("refers to %s, but %s has no output %s.", ref, a.Name, ref.OutputKey))
		}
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
	t = indirect(t)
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
	t = indirect(t)
	return t.Kind() == reflect.Struct && t != timeType
}

func isRequired(f reflect.StructField) bool {
	return slices.Contains(strings.Split(f.Tag.Get("validate"), ","), "required")
}

func jsonKind(t reflect.Type) string {
	switch indirect(t).Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int32, reflect.Int64, reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		return "list"
	default:
		return "object"
	}
}
