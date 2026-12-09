package errors

import (
	"strings"

	"github.com/cockroachdb/errors"
)

// ErrorResponse represents the standard flat error response structure.
type ErrorResponse struct {
	Code           ErrorCode      `json:"code"`
	Message        string         `json:"message"`
	HTTPStatusCode int            `json:"http_status_code"`
	Details        map[string]any `json:"details,omitempty" swaggerignore:"true"`
}

// DisplayMessage returns the text a client sees for err: its first non-empty hint.
func DisplayMessage(err error) string {
	// GetAllHints is a post-order traversal, so the first non-empty hint is the innermost one.
	for _, hint := range errors.GetAllHints(err) {
		if hint = strings.TrimSpace(hint); hint != "" {
			return hint
		}
	}
	return "An unexpected error occurred"
}
