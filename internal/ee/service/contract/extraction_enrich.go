package contract

import (
	"strings"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

const DefaultReviewThreshold = 90

const (
	DefaultExistingThreshold = 85
	DefaultPossibleThreshold = 40
)

const maxConfidence = 100

// enrich adds the name and derived dates to an extracted result.
func (c *contractIngestService) enrich(result *extraction.Result) error {
	if result == nil {
		return ierr.NewError("result is required").Mark(ierr.ErrValidation)
	}
	// Every contract has a name from the start: "Customer · Contract type · Start month".
	if strings.TrimSpace(result.ContractName.Value) == "" {
		result.ContractName = extraction.Term{Value: suggestedContractName(result), Confidence: 100}
	}
	result.Derived = c.derive(result)
	return nil
}
