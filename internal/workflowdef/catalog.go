package workflowdef

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/invopop/jsonschema"
)

// ActionKind says whether a catalog entry runs an activity or controls the step tree.
type ActionKind string

const (
	ActionKindAction  ActionKind = "action"
	ActionKindControl ActionKind = "control"
)

// Category groups actions in the dashboard palette.
type Category string

const (
	CategoryLogic        Category = "logic"
	CategoryCustomer     Category = "customer"
	CategorySubscription Category = "subscription"
)

var categoryOrder = []Category{CategoryLogic, CategoryCustomer, CategorySubscription}

// RetryPolicy is the Temporal retry policy of an action's activity.
type RetryPolicy struct {
	InitialInterval    time.Duration `json:"initial_interval"`
	BackoffCoefficient float64       `json:"backoff_coefficient"`
	MaximumInterval    time.Duration `json:"maximum_interval"`
	MaximumAttempts    int32         `json:"maximum_attempts"`
}

var defaultRetry = RetryPolicy{
	InitialInterval:    time.Second,
	BackoffCoefficient: 2.0,
	MaximumInterval:    time.Minute,
	MaximumAttempts:    3,
}

const defaultStartToClose = 2 * time.Minute

// Bookkeeping activities of the workflow run workflow.
const (
	ActivityMarkRunStarted = "MarkWorkflowRunStartedActivity"
	ActivityFinishRun      = "FinishWorkflowRunActivity"
)

// Input is an action input that validates itself.
type Input interface {
	Validate() error
}

// Action is one catalog entry.
type Action struct {
	Name         string
	Version      int
	Kind         ActionKind
	Category     Category
	Title        string
	Description  string
	ActivityName string
	StartToClose time.Duration
	Retry        RetryPolicy
	Entities     []types.Entity

	input  func() any
	output func() any
}

// NewInput returns an empty input struct of the action, or nil for a control step.
func (a *Action) NewInput() Input {
	in, _ := a.input().(Input)
	return in
}

// InputSchema returns the JSON Schema of the action's input.
func (a *Action) InputSchema() *jsonschema.Schema {
	return reflectSchema(a.input())
}

// OutputSchema returns the JSON Schema of the action's output.
func (a *Action) OutputSchema() *jsonschema.Schema {
	if a.output == nil {
		return &jsonschema.Schema{Type: "object"}
	}
	return reflectSchema(a.output())
}

// outputKeys lists the keys a later step may reference.
func (a *Action) outputKeys() []string {
	if a.output == nil {
		return nil
	}
	return jsonFieldNames(reflect.TypeOf(a.output()))
}

func reflectSchema(v any) *jsonschema.Schema {
	r := jsonschema.Reflector{DoNotReference: true, ExpandedStruct: true}
	s := r.Reflect(v)
	s.Version = ""
	s.ID = ""
	return s
}

// Catalog holds every action a workflow can use.
type Catalog struct {
	actions map[string]*Action
	// branching offers if steps; they are built but not part of this release.
	branching bool
}

func NewCatalog() *Catalog {
	actions := []*Action{
		{
			Name:        "if",
			Version:     1,
			Kind:        ActionKindControl,
			Category:    CategoryLogic,
			Title:       "If",
			Description: "Runs the then steps when the condition is true, otherwise the else steps.",
			input:       func() any { return &IfInput{} },
		},
		{
			Name:         "ensure_customer",
			Version:      1,
			Kind:         ActionKindAction,
			Category:     CategoryCustomer,
			Title:        "Ensure customer",
			Description:  "Finds the customer by external id, or creates it.",
			ActivityName: "EnsureCustomerActivity",
			StartToClose: defaultStartToClose,
			Retry:        defaultRetry,
			Entities:     []types.Entity{types.EntityCustomer},
			input:        func() any { return &EnsureCustomerInput{} },
			output:       func() any { return &EnsureCustomerOutput{} },
		},
		{
			Name:         "ensure_subscription",
			Version:      1,
			Kind:         ActionKindAction,
			Category:     CategorySubscription,
			Title:        "Ensure subscription",
			Description:  "Puts the customer on the plan: creates, changes or leaves the subscription as it is.",
			ActivityName: "EnsureSubscriptionActivity",
			StartToClose: defaultStartToClose,
			Retry:        defaultRetry,
			Entities:     []types.Entity{types.EntitySubscription},
			input:        func() any { return &EnsureSubscriptionInput{} },
			output:       func() any { return &EnsureSubscriptionOutput{} },
		},
	}

	c := &Catalog{actions: make(map[string]*Action, len(actions))}
	for _, a := range actions {
		c.actions[a.Name+"@"+strconv.Itoa(a.Version)] = a
	}
	return c
}

// Lookup resolves name or name@N; a bare name is version 1.
func (c *Catalog) Lookup(ref string) (*Action, error) {
	name, version := ref, "1"
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		name, version = ref[:i], ref[i+1:]
	}

	if a, ok := c.actions[name+"@"+version]; ok {
		return a, nil
	}

	return nil, ierr.NewErrorf("unknown workflow action %q", ref).
		WithHintf("Workflow action %s was not found.", ref).
		Mark(ierr.ErrNotFound)
}

// List returns every action ordered by category, name and version.
func (c *Catalog) List() []*Action {
	out := make([]*Action, 0, len(c.actions))
	for _, a := range c.actions {
		if a.Kind == ActionKindControl && !c.branching {
			continue
		}
		out = append(out, a)
	}

	slices.SortFunc(out, func(a, b *Action) int {
		if d := slices.Index(categoryOrder, a.Category) - slices.Index(categoryOrder, b.Category); d != 0 {
			return d
		}
		if d := strings.Compare(a.Name, b.Name); d != 0 {
			return d
		}
		return a.Version - b.Version
	})
	return out
}

// Entities returns the sorted entities the definition's actions write.
func (c *Catalog) Entities(def *Definition) []types.Entity {
	var out []types.Entity
	walkSteps(def.Steps, func(s Step) {
		if s.Kind != StepKindAction {
			return
		}
		a, err := c.Lookup(s.Action)
		if err != nil {
			return
		}
		for _, e := range a.Entities {
			if !slices.Contains(out, e) {
				out = append(out, e)
			}
		}
	})

	slices.Sort(out)
	return out
}

func walkSteps(steps []Step, visit func(Step)) {
	for _, s := range steps {
		visit(s)
		walkSteps(s.Then, visit)
		walkSteps(s.Else, visit)
	}
}
