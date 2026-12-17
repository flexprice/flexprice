package codelint

import (
	"go/ast"
	"go/types"
	"strings"
)

const (
	entPackage        = "github.com/flexprice/flexprice/ent"
	codeEntConversion = "CL013"
)

func (c *checker) checkEntConversions() {
	pkg := c.packagePath()
	if !strings.HasPrefix(pkg, "internal/domain/") && !strings.HasPrefix(pkg, "internal/repository/") {
		return
	}
	c.insp.WithStack([]ast.Node{(*ast.FuncDecl)(nil)}, func(node ast.Node, push bool, stack []ast.Node) bool {
		fn := node.(*ast.FuncDecl)
		if !push || fn.Body == nil || !strings.HasSuffix(fn.Name.Name, "FromEnt") {
			return false
		}
		file := stack[0].(*ast.File)
		if c.isTestFile(file) || isGenerated(file) {
			return false
		}
		for node := range ast.Preorder(fn.Body) {
			if call, ok := node.(*ast.CallExpr); ok {
				c.checkEntConversion(call)
			}
		}
		return false
	})
}

func (c *checker) checkEntConversion(call *ast.CallExpr) {
	info := c.pass.TypesInfo
	if len(call.Args) != 1 || !info.Types[call.Fun].IsType() {
		return
	}
	field, ok := ast.Unparen(call.Args[0]).(*ast.SelectorExpr)
	if !ok || !types.Identical(info.TypeOf(field), types.Typ[types.String]) {
		return
	}
	selection := info.Selections[field]
	if selection == nil || selection.Kind() != types.FieldVal {
		return
	}
	owner := types.Unalias(selection.Recv())
	if ptr, ok := owner.(*types.Pointer); ok {
		owner = types.Unalias(ptr.Elem())
	}
	entity, ok := owner.(*types.Named)
	if !ok || entity.Obj().Pkg() == nil || entity.Obj().Pkg().Path() != entPackage {
		return
	}

	enum := enumType(info.TypeOf(call))
	if enum == nil || !types.Identical(enum.Underlying(), types.Typ[types.String]) {
		return
	}
	// The shared BaseMixin defines status once for every entity.
	if field.Sel.Name == "Status" && enum.Obj().Name() == "Status" {
		return
	}
	if hasEnumConstants(enum) {
		c.reportRange(call.Pos(), call.End()-1, codeEntConversion,
			"ent.%s.%s is a string. Use GoType(%s(\"\")) in ent/schema and regenerate Ent", entity.Obj().Name(), field.Sel.Name, enumName(enum))
	}
}
