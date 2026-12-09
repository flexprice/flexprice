package flow

import (
	"fmt"
	"strings"

	"github.com/flexprice/flexprice/internal/expression"
	"github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
)

const (
	maxConditionLength = expression.MaxExpressionLength
	conditionCostLimit = 100000
)

// conditionEnv declares input and steps, the only variables a condition can read.
var conditionEnv = mustConditionEnv()

func mustConditionEnv() *cel.Env {
	env, err := cel.NewEnv(
		cel.Variable("input", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("steps", cel.MapType(cel.StringType, cel.DynType)),
	)
	if err != nil {
		panic(err)
	}
	return env
}

// CompileCondition type-checks a condition; its result must be bool or dyn.
func CompileCondition(expr string) (*cel.Ast, error) {
	if len(expr) > maxConditionLength {
		return nil, fmt.Errorf("is longer than %d characters", maxConditionLength)
	}

	ast, issues := conditionEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("doesn't compile: %s", issues.Errors()[0].Message)
	}

	out := ast.OutputType()
	if !out.IsExactType(cel.BoolType) && !out.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("must be true or false, not %s", out)
	}

	return ast, nil
}

// conditionRefs returns the references a condition reads, and the input or steps chains that aren't full references.
func conditionRefs(ast *cel.Ast) (refs []Ref, invalid []string) {
	var walk func(e celast.Expr)
	walk = func(e celast.Expr) {
		switch e.Kind() {
		case celast.SelectKind:
			if chain, ok := selectChain(e); ok {
				if ref, err := ParseRef(chainRef(chain)); err == nil {
					refs = append(refs, ref)
				} else {
					invalid = append(invalid, strings.Join(chain, "."))
				}
				return
			}
			walk(e.AsSelect().Operand())
		case celast.IdentKind:
			if name := e.AsIdent(); name == "input" || name == "steps" {
				invalid = append(invalid, name)
			}
		case celast.CallKind:
			call := e.AsCall()
			if call.IsMemberFunction() {
				walk(call.Target())
			}
			for _, arg := range call.Args() {
				walk(arg)
			}
		case celast.ListKind:
			for _, el := range e.AsList().Elements() {
				walk(el)
			}
		case celast.MapKind:
			for _, entry := range e.AsMap().Entries() {
				walk(entry.AsMapEntry().Key())
				walk(entry.AsMapEntry().Value())
			}
		case celast.StructKind:
			for _, field := range e.AsStruct().Fields() {
				walk(field.AsStructField().Value())
			}
		case celast.ComprehensionKind:
			comp := e.AsComprehension()
			walk(comp.IterRange())
			walk(comp.AccuInit())
			walk(comp.LoopCondition())
			walk(comp.LoopStep())
			walk(comp.Result())
		}
	}

	walk(ast.NativeRep().Expr())
	return refs, invalid
}

// selectChain flattens a.b.c into [a b c] when it is rooted at input or steps.
func selectChain(e celast.Expr) ([]string, bool) {
	var fields []string
	for e.Kind() == celast.SelectKind {
		sel := e.AsSelect()
		fields = append([]string{sel.FieldName()}, fields...)
		e = sel.Operand()
	}

	if e.Kind() != celast.IdentKind {
		return nil, false
	}
	root := e.AsIdent()
	if root != "input" && root != "steps" {
		return nil, false
	}
	return append([]string{root}, fields...), true
}

// chainRef keeps the part of a chain that forms a reference; steps.a.output.b.c reads steps.a.output.b.
func chainRef(chain []string) string {
	if chain[0] == "input" && len(chain) > 2 {
		chain = chain[:2]
	}
	if chain[0] == "steps" && len(chain) > 4 {
		chain = chain[:4]
	}
	return strings.Join(chain, ".")
}
