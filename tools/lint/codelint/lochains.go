package codelint

import (
	"go/ast"
)

const codeLoChain = "CL009"

const loPackagePath = "github.com/samber/lo"

// loValueAdapters wrap or unwrap one value. They carry no logic, so one inside
// another, or inside a collection call's function literal, is not a chain.
var loValueAdapters = map[string]bool{
	"ToPtr": true, "FromPtr": true, "FromPtrOr": true, "EmptyableToPtr": true,
	"CoalesceOrEmpty": true, "ValueOr": true, "Must": true, "Contains": true,
}

// loReshapers take no function literal and only reshape a collection, so
// `lo.Uniq(lo.Map(items, idOf))` reads as one step and is judged by its inner
// call alone.
var loReshapers = map[string]bool{
	"Uniq": true, "Compact": true, "Keys": true, "Values": true, "Flatten": true, "Keyify": true,
}

// checkLoChains keeps lo calls to one step each: a function literal with one
// statement and no control flow, and no lo call feeding another. Anything
// bigger is a loop written sideways, and AGENTS.md asks for the loop.
func (c *checker) checkLoChains() {
	for _, file := range c.pass.Files {
		if isGenerated(file) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name, isLo := c.loCallName(call)
			if !isLo || loValueAdapters[name] || loReshapers[name] {
				return true
			}
			c.checkLoCall(call, name)
			return true
		})
	}
}

func (c *checker) checkLoCall(call *ast.CallExpr, name string) {
	for _, arg := range call.Args {
		if literal, ok := arg.(*ast.FuncLit); ok {
			if statements, branches := bodyShape(literal.Body); statements > 1 || branches {
				c.reportRange(call.Pos(), call.End()-1, codeLoChain, "`lo.%s` hides %s in its function literal; write the loop so each step is its own line", name, describeBody(statements, branches))
				return
			}
		}
		if nested := c.nestedLoCall(arg); nested != "" {
			if _, isLiteral := arg.(*ast.FuncLit); isLiteral {
				c.reportRange(call.Pos(), call.End()-1, codeLoChain, "`lo.%s` calls `lo.%s` inside its function literal; write the loop so each step is its own line", name, nested)
			} else {
				c.reportRange(call.Pos(), call.End()-1, codeLoChain, "`lo.%s` is fed by `lo.%s`; name the intermediate result, or write one loop", name, nested)
			}
			return
		}
	}
}

// loCallName returns the lo function a call invokes, looking through an
// explicit type argument such as lo.Map[Item, string].
func (c *checker) loCallName(call *ast.CallExpr) (string, bool) {
	fun := call.Fun
	switch indexed := fun.(type) {
	case *ast.IndexExpr:
		fun = indexed.X
	case *ast.IndexListExpr:
		fun = indexed.X
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok || !c.isPackage(sel.X, loPackagePath) {
		return "", false
	}
	return sel.Sel.Name, true
}

// bodyShape counts top-level statements and reports whether any control flow
// (if, for, range, switch, select) appears anywhere in the body.
func bodyShape(body *ast.BlockStmt) (statements int, branches bool) {
	statements = len(body.List)
	ast.Inspect(body, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			branches = true
		case *ast.FuncLit:
			// A nested closure is judged when its own call is visited.
			return false
		}
		return !branches
	})
	return statements, branches
}

// nestedLoCall returns the first non-adapter lo function called anywhere in
// the argument, including inside a function literal's body.
func (c *checker) nestedLoCall(arg ast.Expr) string {
	found := ""
	ast.Inspect(arg, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if name, isLo := c.loCallName(call); isLo && !loValueAdapters[name] && !loReshapers[name] {
			found = name
			return false
		}
		return true
	})
	return found
}

func describeBody(statements int, branches bool) string {
	switch {
	case branches && statements > 1:
		return "several statements and a branch"
	case branches:
		return "a branch"
	default:
		return "several statements"
	}
}
