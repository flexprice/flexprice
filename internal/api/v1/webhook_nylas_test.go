package v1

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Nylas verifies the webhook URL by its challenge, which is echoed as sent; anything else is refused.
func TestVerifyNylasWebhookEchoesOnlyAChallenge(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := &WebhookHandler{}
	verify := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/webhooks/email/nylas"+query, nil)
		h.VerifyNylasWebhook(c)

		return w
	}
	w := verify("?challenge=abc123")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "abc123", w.Body.String())
	require.Equal(t, http.StatusBadRequest, verify("").Code)
	require.Equal(t, http.StatusBadRequest, verify("?challenge="+strings.Repeat("a", nylasChallengeMaxLen+1)).Code)
}
