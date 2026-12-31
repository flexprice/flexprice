package codelint

import (
	"go/ast"
	"go/types"

	"golang.org/x/exp/typeparams"
)

const codePackedFields = "CL015"

func (c *checker) checkPackedFields() {
	for _, file := range c.pass.Files {
		if isGenerated(file) {
			continue
		}

		for node := range ast.Preorder(file) {
			lit, ok := node.(*ast.CompositeLit)
			if !ok || len(lit.Elts) < 2 {
				continue
			}

			c.checkLiteralLayout(lit)
		}
	}
}

// golines wraps long lines, but leaves short rows of a multiline literal alone.
func (c *checker) checkLiteralLayout(lit *ast.CompositeLit) {
	file := c.pass.Fset.File(lit.Pos())
	if file.Line(lit.Lbrace) == file.Line(lit.Rbrace) {
		return
	}

	if _, keyed := lit.Elts[0].(*ast.KeyValueExpr); !keyed {
		return
	}

	// The inner literal in []*Item{{...}} has type *Item.
	typ := literalType(c.pass.TypesInfo.TypeOf(lit))
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = literalType(ptr.Elem())
	}

	switch typ.(type) {
	case *types.Map, *types.Struct:
	default:
		return
	}

	var previousEnd, reported int
	for _, field := range lit.Elts {
		line := file.Line(field.Pos())
		if line == previousEnd && line != reported {
			c.report(field.Pos(), codePackedFields, "put each struct field or map entry on its own line")
			reported = line
		}

		previousEnd = file.Line(field.End())
	}
}

func literalType(typ types.Type) types.Type {
	if typ == nil {
		return nil
	}

	// For a valid T{...}, all terms in T's constraint share an underlying type.
	if param, ok := types.Unalias(typ).(*types.TypeParam); ok {
		terms, err := typeparams.NormalTerms(param)
		if err != nil || len(terms) == 0 {
			return nil
		}

		typ = terms[0].Type()
	}

	return typ.Underlying()
}
