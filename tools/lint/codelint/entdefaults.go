package codelint

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"
)

const codeEntDefault = "CL014"

func (c *checker) checkEntDefaults() {
	var scope *types.Scope
	for _, pkg := range c.pass.Pkg.Imports() {
		if isTypesPackage(pkg.Path()) {
			scope = pkg.Scope()
			break
		}
	}
	if scope == nil {
		return
	}

	c.insp.WithStack([]ast.Node{(*ast.CompositeLit)(nil)}, func(node ast.Node, push bool, stack []ast.Node) bool {
		if !push {
			return true
		}
		fn, ok := stack[1].(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Fields" || fn.Recv == nil {
			return false
		}
		file := stack[0].(*ast.File)
		if c.isTestFile(file) || isGenerated(file) {
			return false
		}
		entity := strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*")
		for _, field := range node.(*ast.CompositeLit).Elts {
			c.checkEntDefault(field, entity, scope)
		}
		return false
	})
}

// Default and GoType can appear in either order in the field builder.
func (c *checker) checkEntDefault(field ast.Expr, entity string, scope *types.Scope) {
	var literal *ast.BasicLit
	var declared types.Type
	for {
		call, ok := field.(*ast.CallExpr)
		if !ok {
			return
		}
		method, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return
		}
		field = method.X
		if len(call.Args) != 1 {
			continue
		}
		arg := call.Args[0]
		switch method.Sel.Name {
		case "Default":
			literal, _ = arg.(*ast.BasicLit)
		case "GoType":
			declared = c.pass.TypesInfo.TypeOf(arg)
		case "String", "Enum":
			if literal == nil || literal.Kind != token.STRING || !c.isPackage(method.X, "entgo.io/ent/schema/field") {
				return
			}
			column := c.pass.TypesInfo.Types[arg].Value
			if column == nil || column.Kind() != constant.String {
				return
			}
			name := constant.StringVal(column)
			value := constant.StringVal(c.pass.TypesInfo.Types[literal].Value)
			if match := enumDefault(scope, declared, entity, name, value); match != "" {
				c.report(literal.Pos(), codeEntDefault, "%s has a literal enum default. Use Default(string(types.%s))", name, match)
			}
			return
		}
	}
}

// Without GoType, require a unique constant matching the literal and the
// enum name. JournalEntry.entry_status corresponds to JournalEntryStatus.
func enumDefault(scope *types.Scope, declared types.Type, entity, column, value string) string {
	if value == "" {
		return ""
	}
	column = strings.ReplaceAll(strings.ToLower(column), "_", "")
	var match string
	for _, name := range scope.Names() {
		candidate, ok := scope.Lookup(name).(*types.Const)
		if !ok || !candidate.Exported() || candidate.Val().Kind() != constant.String {
			continue
		}
		if constant.StringVal(candidate.Val()) != value {
			continue
		}
		enum := enumType(candidate.Type())
		if enum == nil {
			continue
		}
		if declared != nil && !types.Identical(declared, enum) {
			continue
		}
		typeName := enum.Obj().Name()
		if declared == nil && (!strings.HasPrefix(typeName, entity) || !strings.HasSuffix(strings.ToLower(typeName), column)) {
			continue
		}
		if match != "" {
			return ""
		}
		match = name
	}
	return match
}
