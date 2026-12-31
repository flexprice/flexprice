package codelint

import (
	"go/ast"
	"go/types"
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

	typ := c.pass.TypesInfo.TypeOf(lit)
	if typ == nil {
		return
	}

	// The inner literal in []*Item{{...}} has type *Item.
	if ptr, ok := typ.Underlying().(*types.Pointer); ok {
		typ = ptr.Elem()
	}

	switch typ.Underlying().(type) {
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
