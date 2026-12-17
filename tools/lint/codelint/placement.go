package codelint

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

const codePlacement = "CL008"

// isTypesPackage is true for the module's internal/types, where enums live and
// where a predicate or a set about one belongs. Neither the standard library's
// internal/types nor the e2eprobe module's SDK types package has that suffix.
func isTypesPackage(path string) bool {
	return strings.HasSuffix(path, "/internal/types")
}

// checkPlacement finds knowledge about an enum that was declared in the
// package that needed it first instead of on the type: a one-argument
// predicate, a package-level set of its values, or an inline set passed to
// Contains. Each is a method waiting to be written in internal/types.
func (c *checker) checkPlacement() {
	if isTypesPackage(c.pass.Pkg.Path()) {
		return
	}
	for _, file := range c.pass.Files {
		if isGenerated(file) || c.isTestFile(file) {
			continue
		}
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				c.checkEnumPredicate(decl)
			case *ast.GenDecl:
				if decl.Tok == token.VAR {
					c.checkEnumSets(decl)
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				c.checkInlineEnumSet(call)
			}
			return true
		})
	}
}

// checkEnumPredicate flags a free function whose only parameter is an enum
// and whose only result is bool.
func (c *checker) checkEnumPredicate(fn *ast.FuncDecl) {
	if fn.Recv != nil || fn.Type.Params == nil || fn.Type.Results == nil {
		return
	}
	// One parameter and one result, counting names: `(a, b types.X)` and
	// `(editable, terminal bool)` are two of each.
	if len(fn.Type.Params.List) != 1 || len(fn.Type.Params.List[0].Names) > 1 {
		return
	}
	if len(fn.Type.Results.List) != 1 || len(fn.Type.Results.List[0].Names) > 1 {
		return
	}
	if !isBool(c.pass.TypesInfo.TypeOf(fn.Type.Results.List[0].Type)) {
		return
	}
	enum := enumType(c.pass.TypesInfo.TypeOf(fn.Type.Params.List[0].Type))
	if enum == nil {
		return
	}
	c.report(fn.Name.Pos(), codePlacement, "`%s` asks a question of %s; make it a method on the type in internal/types so every layer shares the answer", fn.Name.Name, enumName(enum))
}

// checkEnumSets flags a package-level var holding a slice of enum values or a
// map keyed by an enum whose values are only membership markers.
func (c *checker) checkEnumSets(decl *ast.GenDecl) {
	for _, spec := range decl.Specs {
		value, ok := spec.(*ast.ValueSpec)
		if !ok || len(value.Names) != 1 {
			continue
		}
		for _, expr := range value.Values {
			lit, ok := expr.(*ast.CompositeLit)
			if !ok {
				continue
			}
			enum := enumSetElem(c.pass.TypesInfo.TypeOf(lit))
			if enum == nil {
				continue
			}
			c.reportRange(value.Names[0].Pos(), lit.End()-1, codePlacement, "`%s` is a set of %s values; put it beside the type in internal/types, as a predicate method on the type or an exported var there", value.Names[0].Name, enumName(enum))
		}
	}
}

// checkInlineEnumSet flags `lo.Contains([]types.X{...}, v)` and the slices
// equivalent: the set is spelled out at the call instead of named on the type.
func (c *checker) checkInlineEnumSet(call *ast.CallExpr) {
	fun := call.Fun
	// `lo.Contains[types.X](...)` spells the type argument out; look through it.
	switch indexed := fun.(type) {
	case *ast.IndexExpr:
		fun = indexed.X
	case *ast.IndexListExpr:
		fun = indexed.X
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Contains" || len(call.Args) < 1 {
		return
	}
	if !c.isPackage(sel.X, "github.com/samber/lo") && !c.isPackage(sel.X, "slices") {
		return
	}
	lit, ok := call.Args[0].(*ast.CompositeLit)
	if !ok {
		return
	}
	enum := enumSetElem(c.pass.TypesInfo.TypeOf(lit))
	if enum == nil {
		return
	}
	c.reportRange(lit.Pos(), lit.End()-1, codePlacement, "inline set of %s values; ask the type (`v.IsSomething()`) or name the set beside it in internal/types", enumName(enum))
}

// enumType returns the named type when t is a string or integer type declared
// in internal/types, which is how every Flexprice enum is declared.
func enumType(t types.Type) *types.Named {
	if t == nil {
		return nil
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || !isTypesPackage(named.Obj().Pkg().Path()) {
		return nil
	}
	basic, ok := named.Underlying().(*types.Basic)
	if !ok || basic.Info()&(types.IsString|types.IsInteger) == 0 {
		return nil
	}
	return named
}

func hasEnumConstants(enum *types.Named) bool {
	scope := enum.Obj().Pkg().Scope()
	for _, name := range scope.Names() {
		constant, ok := scope.Lookup(name).(*types.Const)
		if ok && types.Identical(constant.Type(), enum) {
			return true
		}
	}
	return false
}

// enumSetElem returns the enum a slice holds, or the enum a membership map
// (bool or struct{} values) is keyed by.
func enumSetElem(t types.Type) *types.Named {
	if t == nil {
		return nil
	}
	switch container := t.Underlying().(type) {
	case *types.Slice:
		return enumType(container.Elem())
	case *types.Map:
		if isBool(container.Elem()) || isEmptyStruct(container.Elem()) {
			return enumType(container.Key())
		}
	}
	return nil
}

func isBool(t types.Type) bool {
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Bool
}

func isEmptyStruct(t types.Type) bool {
	s, ok := t.Underlying().(*types.Struct)
	return ok && s.NumFields() == 0
}

func enumName(enum *types.Named) string {
	return "types." + enum.Obj().Name()
}
