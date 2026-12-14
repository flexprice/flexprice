package workflowdef

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// RequestHash hashes the workflow id and the input as canonical JSON, so key order and 1 vs 1.0 don't matter.
func RequestHash(workflowDefinitionID string, input map[string]any) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("The input must be a JSON object.").
			Mark(ierr.ErrValidation)
	}

	normalized := map[string]any{}
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return "", ierr.WithError(err).
			WithHint("The input must be a JSON object.").
			Mark(ierr.ErrValidation)
	}

	canonical, err := json.Marshal(map[string]any{"workflow_definition_id": workflowDefinitionID, "input": normalized})
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("The input must be a JSON object.").
			Mark(ierr.ErrValidation)
	}

	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}
