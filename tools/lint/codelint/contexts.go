package codelint

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

const codeContext = "CL010"

// businessLayers are the packages whose code runs on a request, workflow or
// consumer path, where the ctx carries the tenant and the error carries the
// sentinel the caller maps. Infrastructure packages (logger, tracing, clients)
// legitimately hold a ctx or build plain errors and are not in the list.
var businessLayers = []string{
	"internal/ee/service",
	"internal/api",
	"internal/repository",
	"internal/domain",
	"internal/temporal",
	"internal/webhook",
	"internal/integration",
}

// isBusinessLayer matches a layer's root package and everything under it.
func isBusinessLayer(pkg string) bool {
	for _, layer := range businessLayers {
		if pkg == layer || strings.HasPrefix(pkg, layer+"/") {
			return true
		}
	}
	return false
}

// checkContexts keeps the request context flowing. A function that was handed
// a ctx never starts a fresh one, anywhere in the repository, because the ctx
// carries tenant, environment and cancellation. In the business layers no
// struct carries a ctx either; methods take it as their first parameter.
func (c *checker) checkContexts() {
	c.insp.WithStack([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node, push bool, stack []ast.Node) bool {
		if !push {
			return true
		}
		file := stack[0].(*ast.File)
		if c.isTestFile(file) || isGenerated(file) {
			return true
		}
		call := n.(*ast.CallExpr)
		constructor, ok := c.contextConstructor(call)
		if !ok {
			return true
		}
		ctxName := c.enclosingContextParam(stack)
		if ctxName == "" || isNilGuard(stack, ctxName) {
			return true
		}
		c.report(call.Pos(), codeContext, "context.%s() inside a function that has `%s`; pass %s on, or context.WithoutCancel(%s) for work that must outlive the request", constructor, ctxName, ctxName, ctxName)
		return true
	})
	if isBusinessLayer(c.packagePath()) {
		c.checkContextFields()
	}
}

// isNilGuard reports whether the call is `ctx = context.Background()` as the
// only statement of `if ctx == nil { ... }`: a default for a missing context,
// which keeps the parameter in use. An unguarded `ctx = context.Background()`
// overwrites a live request context and is reported.
func isNilGuard(stack []ast.Node, ctxName string) bool {
	if len(stack) < 4 {
		return false
	}
	assign, ok := stack[len(stack)-2].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}
	target, ok := assign.Lhs[0].(*ast.Ident)
	if !ok || target.Name != ctxName {
		return false
	}
	block, ok := stack[len(stack)-3].(*ast.BlockStmt)
	if !ok || len(block.List) != 1 {
		return false
	}
	ifStmt, ok := stack[len(stack)-4].(*ast.IfStmt)
	if !ok || ifStmt.Body != block {
		return false
	}
	cond, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.EQL {
		return false
	}
	return isIdent(cond.X, ctxName) && isIdent(cond.Y, "nil") || isIdent(cond.X, "nil") && isIdent(cond.Y, ctxName)
}

func isIdent(expr ast.Expr, name string) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == name
}

// contextConstructor names the context package function a call invokes when it
// is Background or TODO.
func (c *checker) contextConstructor(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) != 0 || !c.isPackage(sel.X, "context") {
		return "", false
	}
	if sel.Sel.Name != "Background" && sel.Sel.Name != "TODO" {
		return "", false
	}
	return sel.Sel.Name, true
}

// enclosingContextParam returns the name of the nearest named context.Context
// parameter on the stack of enclosing functions and literals, or "" when no
// enclosing function was handed one. A blank parameter cannot be passed on
// and does not count.
func (c *checker) enclosingContextParam(stack []ast.Node) string {
	for i := len(stack) - 1; i >= 0; i-- {
		var params *ast.FieldList
		switch fn := stack[i].(type) {
		case *ast.FuncDecl:
			params = fn.Type.Params
		case *ast.FuncLit:
			params = fn.Type.Params
		default:
			continue
		}
		if name := c.contextParamName(params); name != "" {
			return name
		}
	}
	return ""
}

func (c *checker) contextParamName(params *ast.FieldList) string {
	if params == nil {
		return ""
	}
	for _, field := range params.List {
		if !c.isContextType(field.Type) {
			continue
		}
		for _, name := range field.Names {
			if name.Name != "_" {
				return name.Name
			}
		}
	}
	return ""
}

func (c *checker) isContextType(expr ast.Expr) bool {
	named, ok := types.Unalias(c.pass.TypesInfo.TypeOf(expr)).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context"
}

func (c *checker) checkContextFields() {
	for _, file := range c.pass.Files {
		if c.isTestFile(file) || isGenerated(file) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			structType, ok := n.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range structType.Fields.List {
				if c.isContextType(field.Type) {
					c.report(field.Pos(), codeContext, "a struct never carries a ctx; take it as the first parameter of the method that needs it")
				}
			}
			return true
		})
	}
}
