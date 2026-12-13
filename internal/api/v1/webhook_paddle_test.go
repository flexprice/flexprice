package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type connectionRepoGetByProviderErr struct {
	*testutil.InMemoryConnectionStore
	err error
}

func (s *connectionRepoGetByProviderErr) GetByProvider(_ context.Context, _ types.SecretProvider) (*connection.Connection, error) {
	return nil, s.err
}

func setupPaddleWebhookHandler(t *testing.T, connRepo connection.Repository) *WebhookHandler {
	t.Helper()

	cfg := &config.Configuration{
		Logging: config.LoggingConfig{Level: types.LogLevelInfo},
		Secrets: config.SecretsConfig{EncryptionKey: testutil.NewEncryptionKey()},
	}
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)

	encryptionSvc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	if connRepo == nil {
		connRepo = testutil.NewInMemoryConnectionStore()
	}

	factory := integration.NewFactory(
		cfg,
		log,
		connRepo,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		encryptionSvc,
		nil,
		testutil.NewInMemoryRedisLocker(nil),
		nil,
		nil,
	)

	return NewWebhookHandler(
		cfg,
		nil,
		log,
		factory,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		service.NewBillingEntityService(service.ServiceParams{SettingsRepo: testutil.NewInMemorySettingsStore()}),
		nil,
		nil,
	)
}

func paddleWebhookRequest(t *testing.T, handler *WebhookHandler) *httptest.ResponseRecorder {
	t.Helper()

	router := gin.New()
	router.POST("/v1/webhooks/paddle/:tenant_id/:environment_id", handler.HandlePaddleWebhook)

	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/paddle/tenant_test/env_test",
		strings.NewReader(`{"event_type":"transaction.completed"}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestHandlePaddleWebhook_NoConnection_Returns404(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := paddleWebhookRequest(t, setupPaddleWebhookHandler(t, nil))

	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestWebhookConnectionLookupFailure_Returns500(t *testing.T) {
	gin.SetMode(gin.TestMode)

	repo := &connectionRepoGetByProviderErr{
		InMemoryConnectionStore: testutil.NewInMemoryConnectionStore(),
		err: ierr.NewError("connection to database lost").
			WithHint("Transient database failure").
			Mark(ierr.ErrDatabase),
	}
	handler := setupPaddleWebhookHandler(t, repo)

	tests := []struct {
		provider string
		handle   gin.HandlerFunc
		headers  map[string]string
	}{
		{"paddle", handler.HandlePaddleWebhook, nil},
		{"hubspot", handler.HandleHubSpotWebhook, map[string]string{
			"X-HubSpot-Signature-v3":      "sig",
			"X-HubSpot-Request-Timestamp": "1",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			router := gin.New()
			router.POST("/v1/webhooks/"+tt.provider+"/:tenant_id/:environment_id", tt.handle)
			req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/"+tt.provider+"/tenant_test/env_test", strings.NewReader(`{}`))
			for key, value := range tt.headers {
				req.Header.Set(key, value)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusInternalServerError, w.Code)
		})
	}
}
