package codelint

import (
	"go/ast"
	"go/types"
	"strings"
)

const codeTimePrecision = "CL005"

// precisionBoundaries are the four places AGENTS.md "Time precision" lets hold
// the microsecond contract. Everything else, including every repository and
// service, receives already-truncated instants.
var precisionBoundaries = []string{
	"internal/clock/",
	"internal/rest/middleware/binding.go",
	"internal/temporal/interceptor/time_precision_interceptor.go",
	"internal/postgres/ent_hooks.go",
}

// checkTimePrecision keeps microsecond truncation at the boundaries. Tests
// are exempt: they truncate expected values to compare with stored rows.
func (c *checker) checkTimePrecision() {
	c.insp.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if isPrecisionBoundary(c.filename(call.Pos())) {
			return
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Truncate" || len(call.Args) != 1 {
			return
		}
		arg, ok := call.Args[0].(*ast.SelectorExpr)
		if !ok || arg.Sel.Name != "Microsecond" || !c.isPackage(arg.X, "time") {
			return
		}
		// Duration.Truncate rounds an elapsed span; only Time.Truncate touches an instant.
		if !c.isTimeTruncate(sel) {
			return
		}
		c.reportRange(call.Pos(), call.End()-1, codeTimePrecision, "business code never truncates instants; clock.Now(), the bindings, the Temporal interceptor and the ent hook already hold the precision contract")
	})
}

// isTimeTruncate resolves the selected method, so a value, pointer or
// embedded time.Time all count and time.Duration does not.
func (c *checker) isTimeTruncate(sel *ast.SelectorExpr) bool {
	method, ok := c.pass.TypesInfo.ObjectOf(sel.Sel).(*types.Func)
	if !ok || method.Pkg() == nil || method.Pkg().Path() != "time" {
		return false
	}
	recv := method.Signature().Recv()
	if recv == nil {
		return false
	}
	named, ok := types.Unalias(recv.Type()).(*types.Named)
	return ok && named.Obj().Name() == "Time"
}

// isPrecisionBoundary matches a directory boundary anywhere in the path and a
// file boundary only as the whole file name, so ent_hooks.go_extra.go is not one.
func isPrecisionBoundary(filename string) bool {
	if strings.HasSuffix(filename, "_test.go") {
		return true
	}
	slashed := "/" + filename
	for _, boundary := range precisionBoundaries {
		if strings.HasSuffix(boundary, "/") {
			if strings.Contains(slashed, "/"+boundary) {
				return true
			}
			continue
		}
		if strings.HasSuffix(slashed, "/"+boundary) {
			return true
		}
	}
	return false
}
