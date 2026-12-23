package errors

// ErrorResponse represents the standard flat error response structure.
type ErrorResponse struct {
	Code           ErrorCode      `json:"code"`
	Message        string         `json:"message"`
	HTTPStatusCode int            `json:"http_status_code"`
	Details        map[string]any `json:"details,omitempty" swaggerignore:"true"`
}

// DisplayMessage returns the text a client sees for err: its first non-empty hint.
func DisplayMessage(err error) string {
	if hint := Hint(err); hint != "" {
		return hint
	}
	return "An unexpected error occurred"
}
