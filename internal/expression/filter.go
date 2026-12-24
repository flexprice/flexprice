package expression

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"

	"github.com/flexprice/flexprice/internal/domain/events"
)

// eventIdent is the identifier that prefixes the event fields a filter can read.
const eventIdent = "event"

// filterKey keys cached filter programs apart from quantity programs of the same text.
type filterKey string

// eventFields are the fields a filter can read as event.<field>.
var eventFields = map[string]*cel.Type{
	"timestamp":            cel.TimestampType,
	"source":               cel.StringType,
	"external_customer_id": cel.StringType,
	"properties":           cel.MapType(cel.StringType, cel.DynType),
}

// EvaluateFilter reports whether the event satisfies the filter expression. Besides the event
// fields, property names can be used directly, and one the event lacks is null.
func (e *CELEvaluator) EvaluateFilter(expr string, event *events.Event) (bool, error) {
	entry, err := e.getOrCompile(filterKey(expr), func() (*cacheEntry, error) { return e.compileFilter(expr) })
	if err != nil {
		return false, err
	}

	activation := map[string]any{
		"event.timestamp":            event.Timestamp,
		"event.source":               event.Source,
		"event.external_customer_id": event.ExternalCustomerID,
		"event.properties":           event.Properties,
	}
	for _, id := range entry.identifiers {
		activation[id] = event.Properties[id]
	}

	out, _, err := entry.prg.Eval(activation)
	if err != nil && strings.HasPrefix(err.Error(), "no such overload") {
		return false, fmt.Errorf("a property is missing or is not the type the expression needs: %w", err)
	}
	if err != nil {
		return false, err
	}
	return out == types.True, nil
}

// ValidateFilter reports what is wrong with a filter expression before it is saved.
func (e *CELEvaluator) ValidateFilter(expr string) error {
	return validate(expr, e.compileFilter)
}

func (e *CELEvaluator) compileFilter(expr string) (*cacheEntry, error) {
	parsed, errs := e.parser.Parse(common.NewStringSource(expr, "meterFilterExpression"))
	if errs != nil && len(errs.GetErrors()) > 0 {
		return nil, compileError("syntax error", errs.GetErrors()[0])
	}
	if err := checkEventReads(parsed.Expr()); err != nil {
		return nil, err
	}

	opts := []cel.EnvOption{cel.ClearMacros()}
	for field, fieldType := range eventFields {
		opts = append(opts, cel.Variable(eventIdent+"."+field, fieldType))
	}
	identifiers := slices.DeleteFunc(extractIdentifiers(parsed.Expr()), func(id string) bool { return id == eventIdent })
	for _, id := range identifiers {
		opts = append(opts, cel.Variable(id, cel.DynType))
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, fmt.Errorf("env: %w", err)
	}

	ast, iss := env.Parse(expr)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("parse: %w", iss.Err())
	}
	promoteIntLiteralsBesideProperties(ast.NativeRep().Expr())

	checked, iss := env.Check(ast)
	if iss != nil && iss.Err() != nil {
		first := iss.Errors()[0]
		return nil, compileError(strings.TrimSuffix(first.Message, " (in container '')"), first)
	}
	if checked.OutputType() != cel.BoolType {
		return nil, fmt.Errorf("expression must be true or false, got %s", checked.OutputType())
	}

	return newCacheEntry(env, checked, identifiers)
}

// promoteIntLiteralsBesideProperties turns the 60 of `minutes * 60 > 300` into a double, because JSON
// numbers are doubles and CEL cannot multiply a double by an int. Hours and other ints keep int literals.
func promoteIntLiteralsBesideProperties(root celast.Expr) {
	doubles := make(map[int64]bool)
	celast.PostOrderVisit(root, celast.NewExprVisitor(func(e celast.Expr) {
		switch e.Kind() {
		case celast.IdentKind, celast.SelectKind:
			doubles[e.ID()] = true

		case celast.CallKind:
			call := e.AsCall()
			_, isOperator := operators.FindReverse(call.FunctionName())
			readsDouble := slices.ContainsFunc(call.Args(), func(arg celast.Expr) bool { return doubles[arg.ID()] })
			doubles[e.ID()] = call.FunctionName() == "double" || isOperator && readsDouble
			if !doubles[e.ID()] || call.FunctionName() == operators.Index {
				return
			}
			for _, arg := range call.Args() {
				if arg.Kind() == celast.LiteralKind {
					promoteIntLiteralsToDouble(arg)
				}
			}
		}
	}))
}

func compileError(message string, at *common.Error) error {
	return fmt.Errorf("%s at line %d, character %d", message, at.Location.Line(), at.Location.Column()+1)
}

// checkEventReads refuses an unknown event field, which CEL reports as an unknown event, and a
// misspelled timezone, which it reports only when the call runs.
func checkEventReads(root celast.Expr) error {
	var invalid error
	celast.PostOrderVisit(root, celast.NewExprVisitor(func(e celast.Expr) {
		switch e.Kind() {
		case celast.SelectKind:
			selected := e.AsSelect()
			isEvent := selected.Operand().Kind() == celast.IdentKind && selected.Operand().AsIdent() == eventIdent
			if _, known := eventFields[selected.FieldName()]; isEvent && !known {
				invalid = fmt.Errorf("event has no field %s", selected.FieldName())
			}

		case celast.CallKind:
			call := e.AsCall()
			if len(call.Args()) != 1 || call.Args()[0].Kind() != celast.LiteralKind {
				return
			}
			timezone := call.Args()[0].AsLiteral()
			if readsTimezone(call.FunctionName(), types.String("UTC")) && !readsTimezone(call.FunctionName(), timezone) {
				invalid = fmt.Errorf("%s has an unknown timezone: %v", call.FunctionName(), timezone)
			}
		}
	}))
	return invalid
}

// readsTimezone reports whether function is a timestamp function, such as getHours, that accepts the timezone.
func readsTimezone(function string, timezone ref.Val) bool {
	return !types.IsError(types.Timestamp{}.Receive(function, "", []ref.Val{timezone}))
}
