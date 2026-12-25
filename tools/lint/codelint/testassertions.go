package codelint

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	codeDecimalEqual = "CL015"
	codeCallCount    = "CL016"
	codeWallClock    = "CL017"
)

const testifyPath = "github.com/stretchr/testify/"

var (
	// structuralEqual compare how a value is stored, not what it is worth.
	structuralEqual = map[string]bool{"Equal": true, "EqualValues": true, "Exactly": true, "NotEqual": true}

	mockCallAssertion = regexp.MustCompile(`^Assert(Activity|Workflow)?(Called|NumberOfCalls)$`)
	callCounter       = regexp.MustCompile(`(?i)calls?(count)?$`)

	// calendarParts give a different answer near midnight, a month end or a year end.
	calendarParts = map[string]bool{"Date": true, "Day": true, "Month": true, "Weekday": true, "Year": true, "YearDay": true}
)

// checkTestAssertions looks for assertions that pass or fail for a reason other than the behaviour under test.
func (c *checker) checkTestAssertions() {
	for _, file := range c.pass.Files {
		if !c.isTestFile(file) {
			continue
		}
		// A synctest bubble has its own clock, which its helpers share.
		realClock := !importsPackage(file, "testing/synctest")
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			c.checkAssertionArguments(fn.Body)
			if realClock {
				c.checkWallClockCalendar(fn.Body)
			}
		}
	}
}

func importsPackage(file *ast.File, path string) bool {
	return slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
		return spec.Path.Value == strconv.Quote(path)
	})
}

func (c *checker) checkAssertionArguments(body *ast.BlockStmt) {
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		name := sel.Sel.Name
		if mockCallAssertion.MatchString(name) && !expectsNone(call) {
			c.report(sel.Sel.Pos(), codeCallCount, "assert what the call left behind (the row, the amount, the message sent), not that it was made")
			return true
		}
		if !c.isTestify(sel) {
			return true
		}
		if structuralEqual[name] && c.hasDecimalArgument(call) {
			c.report(sel.Sel.Pos(), codeDecimalEqual, "compare amounts by value with want.Equal(got); two decimals worth the same can be stored differently")
		}
		if c.countsCalls(strings.TrimSuffix(name, "f"), call) {
			c.report(sel.Sel.Pos(), codeCallCount, "assert what the calls left behind (the row, the amount, the message sent), not how many were made")
		}
		return true
	})
}

// isTestify reports whether the selected function or method belongs to testify, called directly or through a suite.
func (c *checker) isTestify(sel *ast.SelectorExpr) bool {
	fn, ok := c.pass.TypesInfo.ObjectOf(sel.Sel).(*types.Func)
	return ok && fn.Pkg() != nil && strings.HasPrefix(fn.Pkg().Path(), testifyPath)
}

func (c *checker) hasDecimalArgument(call *ast.CallExpr) bool {
	for _, arg := range call.Args {
		typ := c.pass.TypesInfo.TypeOf(arg)
		if pointer, ok := typ.(*types.Pointer); ok {
			typ = pointer.Elem()
		}
		if typ != nil && typ.String() == "github.com/shopspring/decimal.Decimal" {
			return true
		}
	}
	return false
}

// countsCalls matches a number compared with a counter such as spy.calls, and the length of a call log. Comparing the
// contents of a log is fine: for a payment provider, the requests it received are the outcome.
func (c *checker) countsCalls(assertion string, call *ast.CallExpr) bool {
	switch assertion {
	case "Equal", "EqualValues", "Len":
	default:
		return false
	}
	if expectsNone(call) {
		return false
	}
	for _, arg := range call.Args {
		if !callCounter.MatchString(counterName(arg)) {
			continue
		}
		basic, ok := c.pass.TypesInfo.TypeOf(arg).Underlying().(*types.Basic)
		if assertion == "Len" || ok && basic.Info()&types.IsInteger != 0 {
			return true
		}
	}
	return false
}

// expectsNone reports a literal 0 among the compared values, which come before any message. That nothing was charged
// or sent is an outcome of its own.
func expectsNone(call *ast.CallExpr) bool {
	compared := call.Args[:min(len(call.Args), 3)]
	return slices.ContainsFunc(compared, isZero)
}

// counterName is the name behind spy.calls, len(spy.calls), calls.Load() and atomic.LoadInt32(&calls).
func counterName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	case *ast.UnaryExpr:
		return counterName(e.X)
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok && len(e.Args) == 0 && sel.Sel.Name == "Load" {
			return counterName(sel.X)
		}
		if len(e.Args) == 1 {
			return counterName(e.Args[0])
		}
	}
	return ""
}

// checkWallClockCalendar flags calendar arithmetic on the real date.
func (c *checker) checkWallClockCalendar(body *ast.BlockStmt) {
	realNow := map[types.Object]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range node.Rhs {
				if len(node.Lhs) != len(node.Rhs) {
					break
				}
				if name, ok := node.Lhs[i].(*ast.Ident); ok {
					realNow[c.pass.TypesInfo.ObjectOf(name)] = c.readsRealNow(rhs, realNow)
				}
			}
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if c.isCalendarCall(sel, node) && c.readsRealNow(sel.X, realNow) {
				c.report(sel.Sel.Pos(), codeWallClock, "this gives another answer near midnight or a month end; use a fixed date, or run the test in a synctest bubble")
			}
		}
		return true
	})
}

// isCalendarCall matches reading a part of the date, moving by months or years, and cutting to a day. Moving by days or
// hours is safe.
func (c *checker) isCalendarCall(sel *ast.SelectorExpr, call *ast.CallExpr) bool {
	switch {
	case calendarParts[sel.Sel.Name]:
		return true
	case sel.Sel.Name == "AddDate" && len(call.Args) == 3:
		return !isZero(call.Args[0]) || !isZero(call.Args[1])
	case sel.Sel.Name == "Truncate" && len(call.Args) == 1:
		cut := c.pass.TypesInfo.Types[call.Args[0]].Value
		return cut != nil && constant.Compare(cut, token.GEQ, constant.MakeInt64(int64(24*time.Hour)))
	}
	return false
}

func isZero(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	return ok && lit.Value == "0"
}

// readsRealNow follows a chain such as time.Now().UTC().Add(d), or a variable holding one, back to its source.
func (c *checker) readsRealNow(expr ast.Expr, realNow map[types.Object]bool) bool {
	switch e := expr.(type) {
	case *ast.Ident:
		return realNow[c.pass.TypesInfo.ObjectOf(e)]
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if sel.Sel.Name == "Now" {
			return c.isPackage(sel.X, "time") || c.isPackage(sel.X, "github.com/flexprice/flexprice/internal/clock")
		}
		return c.readsRealNow(sel.X, realNow)
	}
	return false
}
