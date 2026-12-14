package codelint_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/flexprice/flexprice/tools/lint/codelint"
)

func TestAnalyzer(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), codelint.Analyzer,
		"sample",
		"internal/api/v1",
		"internal/domain/wallet",
		"internal/ee/service",
		"internal/repository",
		"github.com/flexprice/flexprice/internal/types",
		"github.com/flexprice/flexprice/internal/ee/billing",
	)
}
