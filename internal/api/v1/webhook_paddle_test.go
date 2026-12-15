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

func TestWebhookConnectionLookup_Status(t *testing.T) {
	gin.SetMode(gin.TestMode)

	failingRepo := &connectionRepoGetByProviderErr{
		InMemoryConnectionStore: testutil.NewInMemoryConnectionStore(),
		err: ierr.NewError("connection to database lost").
			WithHint("Transient database failure").
			Mark(ierr.ErrDatabase),
	}
	handlers := []struct {
		outcome string
		handler *WebhookHandler
		want    int
	}{
		{"no connection", setupPaddleWebhookHandler(t, nil), http.StatusNotFound},
		{"lookup failure", setupPaddleWebhookHandler(t, failingRepo), http.StatusInternalServerError},
	}

	providers := []struct {
		provider string
		handle   func(*WebhookHandler) gin.HandlerFunc
		headers  map[string]string
		body     string
	}{
		{"paddle", func(h *WebhookHandler) gin.HandlerFunc { return h.HandlePaddleWebhook }, nil, `{}`},
		{"hubspot", func(h *WebhookHandler) gin.HandlerFunc { return h.HandleHubSpotWebhook }, map[string]string{
			"X-HubSpot-Signature-v3":      "sig",
			"X-HubSpot-Request-Timestamp": "1",
		}, `{}`},
		{"razorpay", func(h *WebhookHandler) gin.HandlerFunc { return h.HandleRazorpayWebhook }, map[string]string{
			"X-Razorpay-Signature": "sig",
		}, `{"event":"payment.captured"}`},
	}

	for _, h := range handlers {
		for _, tt := range providers {
			t.Run(tt.provider+"/"+h.outcome, func(t *testing.T) {
				router := gin.New()
				router.POST("/v1/webhooks/"+tt.provider+"/:tenant_id/:environment_id", tt.handle(h.handler))
				req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/"+tt.provider+"/tenant_test/env_test", strings.NewReader(tt.body))
				for key, value := range tt.headers {
					req.Header.Set(key, value)
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)

				require.Equal(t, h.want, w.Code)
			})
		}
	}
}
