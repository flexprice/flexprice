// Package codelint enforces the readability and placement rules in AGENTS.md.
// Legacy code predates them, so run it through changedlines, which keeps only
// the findings on lines a branch touched. See tools/lint/README.md for the
// rules and the reasoned //lint:ignore directive that silences one.
package codelint

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

var Analyzer = &analysis.Analyzer{
	Name:     "codelint",
	Doc:      "Enforces Flexprice readability, placement and test rules",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

// checker carries one package's pass and its suppression directives.
type checker struct {
	pass    *analysis.Pass
	insp    *inspector.Inspector
	ignores ignores
}

func run(pass *analysis.Pass) (interface{}, error) {
	c := &checker{
		pass:    pass,
		insp:    pass.ResultOf[inspect.Analyzer].(*inspector.Inspector),
		ignores: collectIgnores(pass),
	}
	// Schemas enter this vet run only for the enum default pilot.
	if pass.Pkg.Path() == entPackage+"/schema" {
		c.checkEntDefaults()
		return nil, nil
	}
	c.checkComments()
	c.checkImports()
	c.checkTests()
	c.checkTestAssertions()
	c.checkNames()
	c.checkPlacement()
	c.checkExpansion()
	c.checkLoChains()
	c.checkEntWrites()
	c.checkEntConversions()
	c.checkTimePrecision()
	c.checkContexts()
	c.checkErrors()
	return nil, nil
}

// report emits a diagnostic unless a reasoned //lint:ignore covers its line.
func (c *checker) report(pos token.Pos, code, format string, args ...interface{}) {
	c.reportRange(pos, pos, code, format, args...)
}

// reportRange is for a finding about a span, such as a whole comment group.
// It is anchored on the first line and names the span as "(lines N-M)", which
// changedlines reads so the finding survives when any line in the span changed.
func (c *checker) reportRange(start, end token.Pos, code, format string, args ...interface{}) {
	from := c.pass.Fset.Position(start)
	to := c.pass.Fset.Position(end)
	if c.ignores.covers(from, to.Line, code) {
		return
	}
	message := fmt.Sprintf(format, args...)
	if to.Line > from.Line {
		message += fmt.Sprintf(" (lines %d-%d)", from.Line, to.Line)
	}
	switch code {
	case codeExpansion, codeEntConversion, codeEntDefault, codeDecimalEqual, codeCallCount, codeWallClock:
		code = "warning: " + code
	}
	c.pass.Reportf(start, "%s: %s", code, message)
}

func (c *checker) filename(pos token.Pos) string {
	return c.pass.Fset.Position(pos).Filename
}

func (c *checker) isTestFile(file *ast.File) bool {
	return strings.HasSuffix(c.filename(file.Pos()), "_test.go")
}

// isGenerated reports files carrying the standard "Code generated ... DO NOT EDIT." header.
func isGenerated(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			return false
		}
		for _, comment := range group.List {
			text := comment.Text
			if strings.HasPrefix(text, "// Code generated ") && strings.HasSuffix(strings.TrimSpace(text), "DO NOT EDIT.") {
				return true
			}
		}
	}
	return false
}

// isPackage reports whether expr names the package with the given path.
func (c *checker) isPackage(expr ast.Expr, path string) bool {
	ident, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	pkgName, ok := c.pass.TypesInfo.Uses[ident].(*types.PkgName)
	return ok && pkgName.Imported().Path() == path
}

// packagePath is the import path with any module prefix removed, so the
// layer rules read the same for real packages and test fixtures.
func (c *checker) packagePath() string {
	path := c.pass.Pkg.Path()
	if i := strings.Index(path, "internal/"); i >= 0 {
		return path[i:]
	}
	return path
}
