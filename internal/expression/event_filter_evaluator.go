package expression

import (
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/ext"
	goCache "github.com/patrickmn/go-cache"

	"github.com/flexprice/flexprice/internal/domain/events"
)

const filterProgramTTL = time.Hour

// filterEvent is what a filter expression reads as event. Properties are read with event.property(name).
type filterEvent struct {
	Timestamp          time.Time `cel:"timestamp"`
	Hour               int       `cel:"hour"`
	Minute             int       `cel:"minute"`
	Source             string    `cel:"source"`
	ExternalCustomerID string    `cel:"external_customer_id"`
	Properties         map[string]any
}

// EventFilterEvaluator decides with a CEL expression whether an event counts.
type EventFilterEvaluator struct {
	env      *cel.Env
	programs *goCache.Cache
}

// NewEventFilterEvaluator returns the shared evaluator, so that every caller reuses the compiled programs.
var NewEventFilterEvaluator = sync.OnceValue(func() *EventFilterEvaluator {
	eventType := cel.ObjectType("expression.filterEvent")
	env, err := cel.NewEnv(
		ext.NativeTypes(reflect.TypeFor[filterEvent](), ext.ParseStructTags(true)),
		cel.Variable("event", eventType),
		cel.Function("property", cel.MemberOverload("event_property",
			[]*cel.Type{eventType, cel.StringType}, cel.DynType, cel.BinaryBinding(eventProperty))),
	)
	if err != nil {
		panic(fmt.Sprintf("filter expression env: %v", err))
	}
	return &EventFilterEvaluator{env: env, programs: goCache.New(filterProgramTTL, filterProgramTTL)}
})

// eventProperty reads a property of the event, or null when the event lacks it.
func eventProperty(event, name ref.Val) ref.Val {
	properties := event.Value().(filterEvent).Properties
	return types.DefaultTypeAdapter.NativeToValue(properties[string(name.(types.String))])
}

// Evaluate reports whether the event satisfies the expression.
func (f *EventFilterEvaluator) Evaluate(expr string, event *events.Event) (bool, error) {
	program, cached := f.programs.Get(expr)
	if !cached {
		compiled, err := f.compile(expr)
		if err != nil {
			return false, err
		}
		f.programs.SetDefault(expr, compiled)
		program = compiled
	}

	timestamp := event.Timestamp.UTC()
	out, _, err := program.(cel.Program).Eval(map[string]any{"event": filterEvent{
		Timestamp:          timestamp,
		Hour:               timestamp.Hour(),
		Minute:             timestamp.Minute(),
		Source:             event.Source,
		ExternalCustomerID: event.ExternalCustomerID,
		Properties:         event.Properties,
	}})
	if err != nil {
		return false, err
	}
	return out == types.True, nil
}

// Validate reports what is wrong with an expression before it is saved.
func (f *EventFilterEvaluator) Validate(expr string) error {
	if len(expr) > MaxExpressionLength {
		return fmt.Errorf("expression exceeds maximum length of %d characters", MaxExpressionLength)
	}
	_, err := f.compile(expr)
	return err
}

func (f *EventFilterEvaluator) compile(expr string) (cel.Program, error) {
	ast, issues := f.env.Compile(expr)
	if issues.Err() != nil {
		first := issues.Errors()[0]
		return nil, fmt.Errorf("%s at character %d", first.Message, first.Location.Column()+1)
	}
	if ast.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("expression must be true or false, got %s", ast.OutputType())
	}
	return f.env.Program(ast, cel.CostLimit(evalCostLimit), cel.InterruptCheckFrequency(evalInterruptCheckFreq))
}
