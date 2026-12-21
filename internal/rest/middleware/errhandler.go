package middleware

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ErrorHandler middleware handles error responses
func ErrorHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()

		if len(c.Errors) > 0 {
			err := c.Errors.Last().Err

			// Single call resolves both HTTP status and machine-readable code
			status, code := ierr.ResolveError(err)

			trace.SpanFromContext(c.Request.Context()).SetAttributes(attribute.String("app.error_code", string(code)))

			response := ierr.ErrorResponse{
				Code:           code,
				Message:        getDisplayMessage(err),
				HTTPStatusCode: status,
				Details:        ierr.ReportableDetails(err),
			}

			c.JSON(status, response)
		}
	}
}

func getDisplayMessage(err error) string {
	if hint := ierr.Hint(err); hint != "" {
		return hint
	}
	return "An unexpected error occurred"
}
