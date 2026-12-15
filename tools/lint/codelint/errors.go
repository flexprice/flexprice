package codelint

import (
	"go/ast"
	"go/types"
	"strings"
)

const codeErrors = "CL011"

// checkErrors keeps errors mappable across layers. In the business layers an
// exported function or method returns errors built with ierr, so the caller
// matches a sentinel rather than a string. An unexported helper may return a
// plain error for its exported caller to wrap, and a package-level sentinel
// declared with errors.New is a declaration, not a return. In the API layer
// the text of an error never reaches a response: the error handler renders
// the ierr hint.
func (c *checker) checkErrors() {
	pkg := c.packagePath()
	if !isBusinessLayer(pkg) {
		return
	}
	apiLayer := strings.HasPrefix(pkg, "internal/api/")
	c.insp.WithStack([]ast.Node{(*ast.ReturnStmt)(nil), (*ast.CallExpr)(nil)}, func(n ast.Node, push bool, stack []ast.Node) bool {
		if !push {
			return true
		}
		file := stack[0].(*ast.File)
		if c.isTestFile(file) || isGenerated(file) {
			return false
		}
		switch n := n.(type) {
		case *ast.ReturnStmt:
			if !inExportedFunc(stack) {
				return true
			}
			for _, result := range n.Results {
				if constructor := c.plainErrorConstructor(result); constructor != "" {
					c.reportRange(result.Pos(), result.End()-1, codeErrors, "`%s` returned across a layer; build it with ierr.WithError(err).WithHint(...).Mark(ierr.Err…) so the caller can map it", constructor)
				}
			}
		case *ast.CallExpr:
			if apiLayer && c.isErrorText(n) {
				c.report(n.Pos(), codeErrors, "err.Error() in the API layer puts internal error text in a response; return the ierr error and let the error handler render its hint")
			}
		}
		return true
	})
}

// inExportedFunc reports whether the innermost enclosing declaration is an
// exported function or method; a literal inside one counts as inside it.
func inExportedFunc(stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		if fn, ok := stack[i].(*ast.FuncDecl); ok {
			return fn.Name.IsExported()
		}
	}
	return false
}

// plainErrorConstructor names fmt.Errorf or errors.New when expr is a direct
// call to one of them, and "" for anything else, including a wrapped call.
func (c *checker) plainErrorConstructor(expr ast.Expr) string {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	switch {
	case sel.Sel.Name == "Errorf" && c.isPackage(sel.X, "fmt"):
		return "fmt.Errorf"
	case sel.Sel.Name == "New" && c.isPackage(sel.X, "errors"):
		return "errors.New"
	}
	return ""
}

// isErrorText reports a zero-argument .Error() call on a value of the
// predeclared error type.
func (c *checker) isErrorText(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Error" || len(call.Args) != 0 {
		return false
	}
	named, ok := c.pass.TypesInfo.TypeOf(sel.X).(*types.Named)
	return ok && named.Obj().Pkg() == nil && named.Obj().Name() == "error"
}
