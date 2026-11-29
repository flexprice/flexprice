package moyasar

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubConnectionRepo returns a fixed connection; VerifyWebhook only calls GetByProvider.
type stubConnectionRepo struct {
	connection.Repository
	conn *connection.Connection
}

func (s *stubConnectionRepo) GetByProvider(ctx context.Context, provider types.SecretProvider) (*connection.Connection, error) {
	return s.conn, nil
}

// plainEncryption treats stored values as already decrypted.
type plainEncryption struct {
	security.EncryptionService
}

func (plainEncryption) Decrypt(ciphertext string) (string, error) { return ciphertext, nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newVerifyTestClient(t *testing.T, rt roundTripFunc) *Client {
	t.Helper()
	return &Client{
		connectionRepo: &stubConnectionRepo{conn: &connection.Connection{
			EncryptedSecretData: types.ConnectionMetadata{
				Moyasar: &types.MoyasarConnectionMetadata{SecretKey: "sk_test_key"},
			},
		}},
		encryptionService: plainEncryption{},
		logger:            mustTestLogger(t),
		httpClient:        &http.Client{Transport: rt},
	}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
}

func TestVerifyWebhook_PostsCodeWithSecretKey(t *testing.T) {
	var gotReq *http.Request
	var gotBody map[string]string
	client := newVerifyTestClient(t, func(r *http.Request) (*http.Response, error) {
		gotReq = r
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		return jsonResponse(http.StatusOK, `{"id":"wh_1","url":"https://example.com/hook","verified":true,"verified_at":"2026-11-29T10:00:00Z"}`), nil
	})

	webhook, err := client.VerifyWebhook(context.Background(), "wh_1", "482913")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, gotReq.Method)
	assert.Equal(t, BaseURL+"/webhooks/wh_1/verify", gotReq.URL.String())
	user, pass, ok := gotReq.BasicAuth()
	assert.True(t, ok)
	assert.Equal(t, "sk_test_key", user)
	assert.Empty(t, pass)
	assert.Equal(t, map[string]string{"code": "482913"}, gotBody)
	assert.True(t, webhook.Verified)
	assert.Equal(t, "wh_1", webhook.ID)
}

func TestVerifyWebhook_EscapesWebhookID(t *testing.T) {
	var gotPath string
	client := newVerifyTestClient(t, func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.EscapedPath()
		return jsonResponse(http.StatusOK, `{"id":"x","verified":true}`), nil
	})

	_, err := client.VerifyWebhook(context.Background(), "../payments/pay_1", "1")
	require.NoError(t, err)
	assert.Equal(t, "/v1/webhooks/..%2Fpayments%2Fpay_1/verify", gotPath)
}

func TestVerifyWebhook_SurfacesMoyasarErrorType(t *testing.T) {
	client := newVerifyTestClient(t, func(r *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusBadRequest, `{"type":"webhook_verification_expired","message":"Verification code has expired"}`), nil
	})

	_, err := client.VerifyWebhook(context.Background(), "wh_1", "482913")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Verification code has expired")
}
