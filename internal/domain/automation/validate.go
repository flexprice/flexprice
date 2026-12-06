package automation

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Issue is one problem in a configuration, with the JSON path it is at.
type Issue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Limits on a definition's size.
const (
	MaxDepth      = 6
	MaxListItems  = 50
	MaxSteps      = 100
	MinWait       = time.Minute
	MaxWait       = 365 * 24 * time.Hour
	maxConcurrent = 50
)

var stepIDRe = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
var localTimeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

var allOps = map[string]bool{
	OpEq: true, OpNeq: true, OpGt: true, OpGte: true, OpLt: true, OpLte: true,
	OpIn: true, OpNotIn: true, OpExists: true, OpNotExists: true, OpContains: true,
}

var opsByType = map[FieldType]map[string]bool{
	FieldString: {OpEq: true, OpNeq: true, OpIn: true, OpNotIn: true, OpContains: true, OpExists: true, OpNotExists: true},
	FieldEnum:   {OpEq: true, OpNeq: true, OpIn: true, OpNotIn: true, OpExists: true, OpNotExists: true},
	FieldNumber: {OpEq: true, OpNeq: true, OpGt: true, OpGte: true, OpLt: true, OpLte: true, OpIn: true, OpNotIn: true, OpExists: true, OpNotExists: true},
	FieldMoney:  {OpEq: true, OpNeq: true, OpGt: true, OpGte: true, OpLt: true, OpLte: true, OpExists: true, OpNotExists: true},
	FieldTime:   {OpGt: true, OpGte: true, OpLt: true, OpLte: true, OpExists: true, OpNotExists: true},
	FieldBool:   {OpEq: true, OpNeq: true, OpExists: true, OpNotExists: true},
}

// Validate checks a definition. With publish false it checks only what is written (a draft may be
// incomplete); with publish true it also requires everything a run needs.
func Validate(d *Definition, cat Catalog, name string, publish bool) []Issue {
	v := &validator{cat: cat, publish: publish, ids: map[string]bool{}}
	if publish && strings.TrimSpace(name) == "" {
		v.add("name", "required", "Add a name.")
	}
	v.trigger(d.Trigger)
	res, ok := cat.Resource(d.Target.Resource)
	switch {
	case d.Target.Resource == "":
		v.add("target.resource", "required", "Choose which records this Playbook evaluates.")
	case !ok:
		v.add("target.resource", "unsupported", fmt.Sprintf("Records of type %q are not supported.", d.Target.Resource))
	}
	v.res = res
	if ok {
		v.expr("target.filter", d.Target.Filter, 1)
		if d.Trigger.Type == TriggerEvent && d.Trigger.Event != "" && !contains(res.Events, d.Trigger.Event) {
			v.add("trigger.event", "unsupported", fmt.Sprintf("The event %q is not available for %s records.", d.Trigger.Event, res.Label))
		}
	}
	v.settings(d.Settings)
	if d.Steps == nil {
		if publish {
			v.add("steps", "required", "Add at least one step.")
		}
	} else {
		v.step("steps", d.Steps, 1, nil)
		if publish && v.actions == 0 {
			v.add("steps", "required", "Add at least one action.")
		}
		if v.count > MaxSteps {
			v.add("steps", "too_many", fmt.Sprintf("A Playbook can have at most %d steps.", MaxSteps))
		}
	}
	return v.issues
}

type validator struct {
	cat     Catalog
	res     ResourceSpec
	publish bool
	issues  []Issue
	ids     map[string]bool
	actions int
	count   int
}

func (v *validator) add(path, code, msg string) {
	v.issues = append(v.issues, Issue{Path: path, Code: code, Message: msg})
}

func (v *validator) trigger(t Trigger) {
	switch t.Type {
	case "":
		if v.publish {
			v.add("trigger.type", "required", "Choose what starts this Playbook.")
		}
	case TriggerManual:
	case TriggerEvent:
		if t.Event == "" && v.publish {
			v.add("trigger.event", "required", "Choose the event that starts this Playbook.")
		}
	case TriggerSchedule:
		s := t.Schedule
		if s == nil {
			if v.publish {
				v.add("trigger.schedule", "required", "Set when the schedule runs.")
			}
			return
		}
		switch s.Frequency {
		case FrequencyHourly:
			if s.Minute != nil && (*s.Minute < 0 || *s.Minute > 59) {
				v.add("trigger.schedule.minute", "invalid", "Pick a minute from 0 to 59.")
			}
		case FrequencyDaily, FrequencyWeekly, FrequencyMonthly:
			if s.LocalTime == "" && v.publish {
				v.add("trigger.schedule.local_time", "required", "Set the time of day, such as 09:00.")
			} else if s.LocalTime != "" && !localTimeRe.MatchString(s.LocalTime) {
				v.add("trigger.schedule.local_time", "invalid", "Use a 24-hour time such as 09:00.")
			}
		case "":
			if v.publish {
				v.add("trigger.schedule.frequency", "required", "Choose how often the schedule runs.")
			}
		default:
			v.add("trigger.schedule.frequency", "invalid", "Use hourly, daily, weekly or monthly.")
		}
		if s.Frequency == FrequencyWeekly && (s.DayOfWeek == nil || *s.DayOfWeek < 0 || *s.DayOfWeek > 6) {
			v.add("trigger.schedule.day_of_week", "invalid", "Pick a day of the week, 0 (Sunday) to 6.")
		}
		if s.Frequency == FrequencyMonthly && (s.DayOfMonth == nil || *s.DayOfMonth < 1 || *s.DayOfMonth > 28) {
			v.add("trigger.schedule.day_of_month", "invalid", "Pick a day of the month from 1 to 28.")
		}
		if s.Timezone != "" {
			if _, err := time.LoadLocation(s.Timezone); err != nil {
				v.add("trigger.schedule.timezone", "invalid", fmt.Sprintf("%q is not a known time zone.", s.Timezone))
			}
		} else if v.publish {
			v.add("trigger.schedule.timezone", "required", "Choose a time zone.")
		}
	default:
		v.add("trigger.type", "invalid", "Use schedule, manual or event.")
	}
}

func (v *validator) settings(s Settings) {
	if s.Participation != "" && s.Participation != ParticipationOccurrence && s.Participation != ParticipationResource {
		v.add("settings.participation", "invalid", "Use occurrence or resource.")
	}
	if s.Reentry != "" && s.Reentry != ReentryNever && s.Reentry != ReentryAfterCompletion {
		v.add("settings.reentry", "invalid", "Use never or after_completion.")
	}
	if s.MaxConcurrency < 0 || s.MaxConcurrency > maxConcurrent {
		v.add("settings.max_concurrency", "invalid", fmt.Sprintf("Use 1 to %d.", maxConcurrent))
	}
	if s.FailurePolicy != "" && s.FailurePolicy != FailureIsolate && s.FailurePolicy != FailureFailFast {
		v.add("settings.failure_policy", "invalid", "Use isolate or fail_fast.")
	}
}

func (v *validator) expr(path string, e *Expr, depth int) {
	if e == nil {
		return
	}
	if depth > MaxDepth {
		v.add(path, "too_deep", fmt.Sprintf("Conditions can be nested at most %d levels deep.", MaxDepth))
		return
	}
	kinds := 0
	if len(e.All) > 0 {
		kinds++
	}
	if len(e.Any) > 0 {
		kinds++
	}
	if e.Not != nil {
		kinds++
	}
	if e.Field != "" || e.Op != "" {
		kinds++
	}
	if kinds != 1 {
		v.add(path, "invalid", "A condition is one of: all, any, not, or a field comparison.")
		return
	}
	group := func(name string, list []*Expr) {
		if len(list) > MaxListItems {
			v.add(path+"."+name, "too_many", fmt.Sprintf("A group can hold at most %d conditions.", MaxListItems))
		}
		for i, c := range list {
			v.expr(fmt.Sprintf("%s.%s[%d]", path, name, i), c, depth+1)
		}
	}
	switch {
	case len(e.All) > 0:
		group("all", e.All)
		return
	case len(e.Any) > 0:
		group("any", e.Any)
		return
	case e.Not != nil:
		v.expr(path+".not", e.Not, depth+1)
		return
	}
	f, ok := v.res.Field(e.Field)
	if !ok {
		v.add(path+".field", "unknown_field", fmt.Sprintf("%q is not a field of %s records.", e.Field, v.res.Label))
		return
	}
	if !allOps[e.Op] {
		v.add(path+".op", "invalid", fmt.Sprintf("%q is not an operator.", e.Op))
		return
	}
	if !opsByType[f.Type][e.Op] {
		v.add(path+".op", "invalid", fmt.Sprintf("%s cannot be compared with %s.", f.Label, e.Op))
		return
	}
	if e.Op == OpExists || e.Op == OpNotExists {
		return
	}
	if msg := checkValue(f, e.Op, e.Value); msg != "" {
		v.add(path+".value", "invalid", msg)
	}
}

func checkValue(f FieldSpec, op string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return "Enter a value."
	}
	list := op == OpIn || op == OpNotIn
	switch f.Type {
	case FieldMoney:
		if _, err := parseMoney(raw); err != nil {
			return "Enter an amount and a three-letter currency."
		}
	case FieldNumber:
		if list {
			var xs []json.Number
			if json.Unmarshal(raw, &xs) != nil || len(xs) == 0 {
				return "Enter a list of numbers."
			}
		} else if _, err := parseNumber(raw); err != nil {
			return "Enter a number."
		}
	case FieldTime:
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "Enter a date and time."
		}
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			return "Enter a date and time."
		}
	case FieldBool:
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return "Enter true or false."
		}
	default:
		if list {
			var xs []string
			if json.Unmarshal(raw, &xs) != nil || len(xs) == 0 {
				return "Enter a list of values."
			}
			for _, x := range xs {
				if f.Type == FieldEnum && len(f.Options) > 0 && !contains(f.Options, x) {
					return fmt.Sprintf("%q is not one of %s.", x, strings.Join(f.Options, ", "))
				}
			}
			return ""
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "Enter text."
		}
		if f.Type == FieldEnum && len(f.Options) > 0 && !contains(f.Options, s) {
			return fmt.Sprintf("%q is not one of %s.", s, strings.Join(f.Options, ", "))
		}
	}
	return ""
}

// step validates s; before lists step IDs that run before s on its path, for output references.
func (v *validator) step(path string, s *Step, depth int, before []string) []string {
	v.count++
	if depth > MaxDepth {
		v.add(path, "too_deep", fmt.Sprintf("Steps can be nested at most %d levels deep.", MaxDepth))
		return before
	}
	switch {
	case !stepIDRe.MatchString(s.ID):
		v.add(path+".id", "invalid", "Step IDs use lowercase letters, digits and underscores, up to 64 characters.")
	case v.ids[s.ID]:
		v.add(path+".id", "duplicate", fmt.Sprintf("The step ID %q is used twice.", s.ID))
	default:
		v.ids[s.ID] = true
	}
	v.expr(path+".when", s.When, 1)
	children := func(name string, list []*Step, sequential bool, prior []string) {
		if len(list) > MaxListItems {
			v.add(path+"."+name, "too_many", fmt.Sprintf("A group can hold at most %d steps.", MaxListItems))
		}
		acc := prior
		for i, c := range list {
			if c == nil {
				v.add(fmt.Sprintf("%s.%s[%d]", path, name, i), "invalid", "Empty step.")
				continue
			}
			next := v.step(fmt.Sprintf("%s.%s[%d]", path, name, i), c, depth+1, acc)
			if sequential {
				acc = next
			}
		}
	}
	switch s.Type {
	case StepGroup:
		if s.Mode != ModeSequential && s.Mode != ModeParallel {
			v.add(path+".mode", "invalid", "A group runs its steps sequential or parallel.")
		}
		if len(s.Steps) == 0 && v.publish {
			v.add(path+".steps", "required", "Add a step to this group.")
		}
		children("steps", s.Steps, s.Mode == ModeSequential, before)
		return before
	case StepAction:
		v.actions++
		v.action(path, s, before)
	case StepWait:
		switch {
		case s.Duration != "" && s.Until != nil:
			v.add(path, "invalid", "Wait for a duration or until a date, not both.")
		case s.Duration != "":
			v.duration(path+".duration", s.Duration, false)
		case s.Until != nil:
			f, ok := v.res.Field(s.Until.Field)
			if !ok || f.Type != FieldTime {
				v.add(path+".until.field", "invalid", "Wait until a date field of the record.")
			}
			if s.Until.Offset != "" {
				if _, err := ParseDuration(s.Until.Offset); err != nil {
					v.add(path+".until.offset", "invalid", err.Error())
				}
			}
		default:
			v.add(path, "required", "Set how long to wait.")
		}
	case StepApproval:
		if strings.TrimSpace(s.Title) == "" && v.publish {
			v.add(path+".title", "required", "Say what the approver decides.")
		}
		v.templates(path+".title", s.Title, before)
		if s.Timeout == "" && v.publish {
			v.add(path+".timeout", "required", "Set how long to wait for a decision.")
		} else if s.Timeout != "" {
			v.duration(path+".timeout", s.Timeout, false)
		}
		if s.OnTimeout != "" && s.OnTimeout != OnTimeoutExit && s.OnTimeout != OnTimeoutContinue {
			v.add(path+".on_timeout", "invalid", "On timeout, exit or continue.")
		}
	case StepBranch:
		if len(s.Cases) == 0 {
			v.add(path+".cases", "required", "Add at least one case.")
		}
		for i, c := range s.Cases {
			cp := fmt.Sprintf("%s.cases[%d]", path, i)
			if c.When == nil {
				v.add(cp+".when", "required", "Each case needs a condition.")
			}
			v.expr(cp+".when", c.When, 1)
			for j, st := range c.Steps {
				v.step(fmt.Sprintf("%s.steps[%d]", cp, j), st, depth+1, before)
			}
		}
		for j, st := range s.Default {
			v.step(fmt.Sprintf("%s.default[%d]", path, j), st, depth+1, before)
		}
	case StepExit:
	default:
		v.add(path+".type", "invalid", fmt.Sprintf("%q is not a step type.", s.Type))
	}
	return append(append([]string{}, before...), s.ID)
}

func (v *validator) action(path string, s *Step, before []string) {
	spec, ok := v.cat.Action(s.Action)
	if !ok {
		v.add(path+".action", "unsupported", fmt.Sprintf("%q is not an available action.", s.Action))
		return
	}
	if v.res.Name != "" && !spec.SupportsResource(v.res.Name) {
		v.add(path+".action", "unsupported", fmt.Sprintf("%s cannot act on %s records.", spec.Label, v.res.Label))
	}
	if v.publish {
		if why := v.cat.ActionAvailable(s.Action); why != "" {
			v.add(path+".action", "unavailable", why)
		}
	}
	if s.Review != "" {
		if !spec.SupportsReview {
			v.add(path+".review", "invalid", fmt.Sprintf("%s has no review step.", spec.Label))
		} else if s.Review != ReviewInherit && s.Review != ReviewRequire && s.Review != ReviewAutomaticIfAllowed {
			v.add(path+".review", "invalid", "Use inherit, require_review or automatic_if_allowed.")
		}
	}
	if s.Retry != nil && (s.Retry.MaxAttempts < 1 || s.Retry.MaxAttempts > 10) {
		v.add(path+".retry.max_attempts", "invalid", "Use 1 to 10 attempts.")
	}
	known := map[string]InputSpec{}
	for _, in := range spec.Inputs {
		known[in.Name] = in
		raw, present := s.Inputs[in.Name]
		ip := path + ".inputs." + in.Name
		if !present || string(raw) == `""` || string(raw) == "null" {
			if in.Required && v.publish {
				v.add(ip, "required", fmt.Sprintf("Enter %s.", strings.ToLower(in.Label)))
			}
			continue
		}
		v.input(ip, in, raw, before)
	}
	for name := range s.Inputs {
		if _, ok := known[name]; !ok {
			v.add(path+".inputs."+name, "unknown_input", fmt.Sprintf("%s has no input %q.", spec.Label, name))
		}
	}
}

func (v *validator) input(path string, in InputSpec, raw json.RawMessage, before []string) {
	switch in.Type {
	case FieldNumber:
		if _, err := parseNumber(raw); err != nil {
			v.add(path, "invalid", "Enter a number.")
		}
	case FieldBool:
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			v.add(path, "invalid", "Enter true or false.")
		}
	default:
		var s string
		if json.Unmarshal(raw, &s) != nil {
			v.add(path, "invalid", "Enter text.")
			return
		}
		if len(in.Options) > 0 && !contains(in.Options, s) {
			v.add(path, "invalid", fmt.Sprintf("Use one of %s.", strings.Join(in.Options, ", ")))
		}
		if in.Template {
			v.templates(path, s, before)
		}
	}
}

func (v *validator) templates(path, s string, before []string) {
	for _, ref := range TemplateRefs(s) {
		if strings.HasPrefix(ref, "steps.") {
			parts := strings.SplitN(ref, ".", 4)
			if len(parts) != 4 || parts[2] != "output" || !contains(before, parts[1]) {
				v.add(path, "unknown_reference", fmt.Sprintf("{{%s}} must name an earlier step's output on the same path.", ref))
			}
			continue
		}
		if _, ok := v.res.Field(ref); !ok {
			v.add(path, "unknown_reference", fmt.Sprintf("{{%s}} is not a field of %s records.", ref, v.res.Label))
		}
	}
}

func (v *validator) duration(path, s string, allowNegative bool) {
	d, err := ParseDuration(s)
	switch {
	case err != nil:
		v.add(path, "invalid", err.Error())
	case d < 0 && !allowNegative:
		v.add(path, "invalid", "Use a positive duration.")
	case d < MinWait || d > MaxWait:
		v.add(path, "invalid", "Use a duration from 1 minute to 365 days.")
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
