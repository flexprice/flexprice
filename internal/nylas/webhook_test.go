package nylas

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

func signed(body, secret string) http.Header {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))

	return http.Header{"X-Nylas-Signature": []string{hex.EncodeToString(mac.Sum(nil))}}
}

func TestReadWebhook_RefusesABodyNotSignedWithTheSecret(t *testing.T) {
	body := `{"type":"grant.expired"}`

	_, err := ReadWebhook([]byte(body), signed(body, "other"), "secret")
	require.True(t, ierr.IsPermissionDenied(err), "got %v", err)

	event, err := ReadWebhook([]byte(body), signed(body, "secret"), "secret")
	require.NoError(t, err)
	require.Equal(t, WebhookGrantExpired, event.Type)
}

func TestWebhookType_ClassifiesEachNotification(t *testing.T) {
	for typ, want := range map[WebhookType][4]bool{ // message, grant, updated, truncated
		WebhookMessageCreated:          {true, false, false, false},
		WebhookMessageCreatedTruncated: {true, false, false, true},
		WebhookMessageUpdated:          {true, false, true, false},
		WebhookMessageUpdatedTruncated: {true, false, true, true},
		WebhookGrantExpired:            {false, true, false, false},
		WebhookGrantDeleted:            {false, true, false, false},
		"thread.replied":               {false, false, false, false},
	} {
		require.Equal(t, want, [4]bool{typ.IsMessage(), typ.IsGrant(), typ.Updated(), typ.Truncated()}, typ)
	}
}

func TestDecodeWebhook_ReadsTheBodyIntoItsTypesStruct(t *testing.T) {
	msg, err := DecodeWebhook[MessageWebhook]([]byte(`{"type":"message.created","data":{"object":{"id":"m1","grant_id":"g1","thread_id":"t1"}}}`))
	require.NoError(t, err)
	require.Equal(t, "m1", msg.Data.Object.ID)
	require.Equal(t, "g1", msg.Data.Object.GrantID)
	require.Equal(t, "t1", msg.Data.Object.ThreadID)

	grant, err := DecodeWebhook[GrantWebhook]([]byte(`{"type":"grant.deleted","time":1733000000,"data":{"object":{"grant_id":"g1"}}}`))
	require.NoError(t, err)
	require.Equal(t, "g1", grant.Data.Object.GrantID)
	require.Equal(t, int64(1733000000), grant.Time)

	_, err = DecodeWebhook[GrantWebhook]([]byte(`{"data":`))
	require.True(t, ierr.IsValidation(err), "got %v", err)
}
