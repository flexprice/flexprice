package v1

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A reply body over the route's cap is cut off while it is read, before the service sees it.
func TestReplyToReminderThread_RejectsAnOversizedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var bindErr error

	r := gin.New()
	r.POST("/reply", middleware.BodyLimitMiddleware(middleware.MaxEmailReplyBodyBytes), func(c *gin.Context) {
		(&ReminderHandler{}).ReplyToReminderThread(c)

		if len(c.Errors) > 0 {
			bindErr = c.Errors.Last().Err
		}
	})
	// A small valid object followed by padding: only reading past the value trips the cap.
	body := `{"body_text":"hello","idempotency_key":"k"}` + strings.Repeat(" ", int(middleware.MaxEmailReplyBodyBytes))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/reply", strings.NewReader(body)))

	var tooLarge *http.MaxBytesError
	require.True(t, errors.As(bindErr, &tooLarge), "refused for its size: %v", bindErr)
}
