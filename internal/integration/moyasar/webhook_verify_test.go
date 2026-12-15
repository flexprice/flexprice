package moyasar

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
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

// scopedConnectionRepo applies the same billing entity scope as the real repository.
type scopedConnectionRepo struct {
	connection.Repository
	conns []*connection.Connection
}

func (s *scopedConnectionRepo) GetByProvider(ctx context.Context, provider types.SecretProvider) (*connection.Connection, error) {
	c, ok := lo.Find(connection.InScope(ctx, s.conns), func(c *connection.Connection) bool { return c.ProviderType == provider })
	if !ok {
		return nil, ierr.NewError("connection not found").Mark(ierr.ErrNotFound)
	}
	return c, nil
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
	assert.Contains(t, errors.FlattenHints(err), "webhook_verification_expired")
}

// With billing entities on, each entity owns its Moyasar connection. The webhook route
// scopes ctx to the entity named in the URL, and verification must use that entity's key.
func TestVerifyWebhook_UsesScopedEntityConnection(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_1")
	ctx = types.SetEnvironmentID(ctx, "env_1")

	store := &scopedConnectionRepo{}
	for _, owner := range []struct{ id, entity, key string }{
		{"conn_a", "be_a", "sk_test_a"},
		{"conn_b", "be_b", "sk_test_b"},
	} {
		conn := &connection.Connection{
			ID:                  owner.id,
			ProviderType:        types.SecretProviderMoyasar,
			EnvironmentID:       "env_1",
			BillingEntityID:     lo.ToPtr(owner.entity),
			EncryptedSecretData: types.ConnectionMetadata{Moyasar: &types.MoyasarConnectionMetadata{SecretKey: owner.key}},
			BaseModel:           types.GetDefaultBaseModel(ctx),
		}
		conn.TenantID = "tenant_1"
		store.conns = append(store.conns, conn)
	}

	var gotKeys []string
	client := &Client{
		connectionRepo:    store,
		encryptionService: plainEncryption{},
		logger:            mustTestLogger(t),
		httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			user, _, _ := r.BasicAuth()
			gotKeys = append(gotKeys, user)
			return jsonResponse(http.StatusOK, `{"id":"wh_1","verified":true}`), nil
		})},
	}

	_, err := client.VerifyWebhook(types.SetBillingEntityID(ctx, "be_b"), "wh_1", "482913")
	require.NoError(t, err)
	assert.Equal(t, []string{"sk_test_b"}, gotKeys)

	// No entity in ctx with owned connections present: fail closed, nothing is sent.
	_, err = client.VerifyWebhook(ctx, "wh_1", "482913")
	require.Error(t, err)
	assert.Equal(t, []string{"sk_test_b"}, gotKeys)
}

func TestVerifyWebhook_Failures(t *testing.T) {
	tests := []struct {
		name string
		rt   roundTripFunc
	}{
		{
			name: "network error",
			rt: func(r *http.Request) (*http.Response, error) {
				return nil, errors.New("connection reset")
			},
		},
		{
			name: "non-JSON error response",
			rt: func(r *http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusBadGateway, `<html>bad gateway</html>`), nil
			},
		},
		{
			name: "unparseable success response",
			rt: func(r *http.Request) (*http.Response, error) {
				return jsonResponse(http.StatusOK, `not json`), nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := newVerifyTestClient(t, tt.rt).VerifyWebhook(context.Background(), "wh_1", "482913")
			require.Error(t, err)
		})
	}
}
