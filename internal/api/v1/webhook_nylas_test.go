package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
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

// fakeMailboxWebhooks records what the handler hands to the email thread service.
type fakeMailboxWebhooks struct {
	service.EmailThreadService
	body      []byte
	signature string
	err       error
}

func (f *fakeMailboxWebhooks) HandleNylasWebhook(_ context.Context, body []byte, header http.Header) error {
	f.body = body
	f.signature = header.Get("X-Nylas-Signature")

	return f.err
}

// The event route hands the raw body and headers to the mailbox webhook service, and a refusal from it is not answered with 200.
func TestHandleNylasWebhookPassesTheSignedRequestToTheMailboxService(t *testing.T) {
	gin.SetMode(gin.TestMode)

	post := func(svc *fakeMailboxWebhooks) (*httptest.ResponseRecorder, *gin.Context) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/webhooks/email/nylas", strings.NewReader(`{"type":"message.created"}`))
		c.Request.Header.Set("X-Nylas-Signature", "sig")
		NewWebhookHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, svc).HandleNylasWebhook(c)

		return w, c
	}

	svc := &fakeMailboxWebhooks{}
	w, c := post(svc)
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, c.Errors)
	require.JSONEq(t, `{"type":"message.created"}`, string(svc.body))
	require.Equal(t, "sig", svc.signature)

	refused := &fakeMailboxWebhooks{err: ierr.NewError("bad signature").Mark(ierr.ErrPermissionDenied)}
	_, c = post(refused)
	require.False(t, c.Writer.Written())
	require.Len(t, c.Errors, 1)
	require.True(t, ierr.IsPermissionDenied(c.Errors.Last().Err))
}
