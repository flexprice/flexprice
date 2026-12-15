package contract

import (
	"strings"

	"github.com/flexprice/flexprice/internal/ee/agents/services/extraction"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

const DefaultReviewThreshold = 90

const (
	CustomerMatchPending     = "pending"
	CustomerMatchExisting    = "existing"
	CustomerMatchPossible    = "possible"
	CustomerMatchNew         = "new"
	CustomerMatchUnavailable = "unavailable"
)

const (
	DefaultExistingThreshold = 85
	DefaultPossibleThreshold = 70
	// minStoredConfidence is the lowest candidate score kept in the stored match; responses show only those at
	// the possible threshold or above.
	minStoredConfidence = 50
)

const maxConfidence = 100

// enrich adds the derived dates and review counts to an extracted result.
func (c *contractIngestService) enrich(result *extraction.Result) error {
	if result == nil {
		return ierr.NewError("result is required").Mark(ierr.ErrValidation)
	}
	// Every contract has a name from the start: "Customer · Contract type · Start month".
	if strings.TrimSpace(result.ContractName.Value) == "" {
		result.ContractName = extraction.Term{Value: suggestedContractName(result), Confidence: 100}
	}
	result.Derived = c.derive(result)
	result.ToCheck = c.countToCheck(result, c.reviewThreshold, nil)
	return nil
}
