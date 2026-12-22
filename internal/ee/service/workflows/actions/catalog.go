package actions

import (
	"reflect"
	"slices"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/invopop/jsonschema"
)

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

// Input is an action input that validates itself.
type Input interface {
	Validate() error
}

// Action is one catalog entry.
type Action struct {
	Name         string
	Kind         types.WorkflowActionKind
	Category     types.WorkflowActionCategory
	Title        string
	Description  string
	ActivityName string
	StartToClose time.Duration
	Retry        RetryPolicy
	Entities     []types.Entity

	input  func() any
	output func() any
}

// NewInput returns an empty input struct of the action.
func (a *Action) NewInput() Input {
	return a.input().(Input)
}

// InputSchema returns the JSON Schema of the action's input.
func (a *Action) InputSchema() *jsonschema.Schema {
	return reflectSchema(a.input())
}

// OutputSchema returns the JSON Schema of the action's output.
func (a *Action) OutputSchema() *jsonschema.Schema {
	return reflectSchema(a.output())
}

// outputKeys lists the keys a later step may reference.
func (a *Action) OutputKeys() []string {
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
}

func NewCatalog() *Catalog {
	entries := slices.Concat(customerActions(), subscriptionActions(), dunningActions())

	c := &Catalog{actions: make(map[string]*Action, len(entries))}
	for _, a := range entries {
		c.actions[a.Name] = a
	}
	return c
}

// Lookup returns the action with the given name.
func (c *Catalog) Lookup(name string) (*Action, error) {
	if a, ok := c.actions[name]; ok {
		return a, nil
	}

	return nil, ierr.NewErrorf("unknown workflow action %q", name).
		WithHintf("Workflow action %s was not found.", name).
		Mark(ierr.ErrNotFound)
}

// List returns every action ordered by category and name.
func (c *Catalog) List() []*Action {
	out := make([]*Action, 0, len(c.actions))
	for _, a := range c.actions {
		out = append(out, a)
	}

	slices.SortFunc(out, func(a, b *Action) int {
		if d := slices.Index(types.WorkflowActionCategoryValues, a.Category) - slices.Index(types.WorkflowActionCategoryValues, b.Category); d != 0 {
			return d
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
