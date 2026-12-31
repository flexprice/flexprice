// flexlint runs every Flexprice analyzer; its output is meant to be filtered
// to changed lines by changedlines, since legacy code predates the code rules.
package main

import (
	"github.com/bombsimon/wsl/v5"
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/flexprice/flexprice/tools/lint/codelint"
	"github.com/flexprice/flexprice/tools/lint/loglint"
)

func main() {
	// golangci-lint filters on the brace alone. changedlines also checks the next line.
	config := wsl.NewConfig()
	config.Checks = wsl.CheckSet{wsl.CheckAfterBlock: {}}
	multichecker.Main(loglint.Analyzer, codelint.Analyzer, wsl.NewAnalyzer(config))
}
