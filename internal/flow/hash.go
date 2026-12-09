package flow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// RequestHash hashes the flow id and the input as canonical JSON, so key order and 1 vs 1.0 don't matter.
func RequestHash(flowID string, input map[string]any) (string, error) {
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

	canonical, err := json.Marshal(map[string]any{"flow_id": flowID, "input": normalized})
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("The input must be a JSON object.").
			Mark(ierr.ErrValidation)
	}

	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// WorkflowID is fixed per flow and concurrency value, so Temporal allows one open run per value.
func WorkflowID(flowID, runID, concurrencyValue string) string {
	if concurrencyValue == "" {
		return "wf_flow_run_" + runID
	}

	sum := sha256.Sum256([]byte(concurrencyValue))
	return "wf_flow_run_" + flowID + "_" + hex.EncodeToString(sum[:16])
}
