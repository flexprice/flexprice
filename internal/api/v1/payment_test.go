package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubPaymentUpdateService struct {
	service.PaymentService
	calls  int
	gotID  string
	gotReq dto.UpdatePaymentRequest
}

func (s *stubPaymentUpdateService) UpdatePayment(_ context.Context, id string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	s.calls++
	s.gotID = id
	s.gotReq = req
	return &dto.PaymentResponse{ID: id}, nil
}

func doUpdatePayment(t *testing.T, svc *stubPaymentUpdateService, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	log, err := logger.NewLogger(&config.Configuration{})
	require.NoError(t, err)

	router := gin.New()
	router.Use(middleware.ErrorHandler())
	router.PUT("/v1/payments/:id", NewPaymentHandler(svc, nil, log).UpdatePayment)

	req := httptest.NewRequest(http.MethodPut, "/v1/payments/pay_1", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestPaymentHandler_UpdatePaymentRejectsLifecycleFields(t *testing.T) {
	bodies := map[string]string{
		"forged success":  `{"payment_status":"SUCCEEDED","succeeded_at":"2026-01-02T03:04:05Z"}`,
		"forged refund":   `{"payment_status":"REFUNDED","refunded_at":"2025-01-01T00:00:00Z","voided_at":"2024-01-01T00:00:00Z"}`,
		"gateway ids":     `{"gateway_payment_id":"forged","gateway_tracking_id":"forged","payment_gateway":"stripe"}`,
		"payment method":  `{"payment_method_id":"pm_injected"}`,
		"error message":   `{"error_message":"injected error"}`,
		"failed at":       `{"failed_at":"2026-01-02T03:04:05Z"}`,
		"with metadata":   `{"metadata":{"ref":"x"},"payment_status":"SUCCEEDED"}`,
		"empty body":      ``,
		"no metadata set": `{}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			svc := &stubPaymentUpdateService{}
			w := doUpdatePayment(t, svc, body)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Zero(t, svc.calls)
		})
	}
}

func TestPaymentHandler_UpdatePaymentPassesOnlyMetadata(t *testing.T) {
	svc := &stubPaymentUpdateService{}
	w := doUpdatePayment(t, svc, `{"metadata":{"ref":"inv-42"}}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, 1, svc.calls)
	require.Equal(t, "pay_1", svc.gotID)
	require.Equal(t, dto.UpdatePaymentRequest{Metadata: &types.Metadata{"ref": "inv-42"}}, svc.gotReq)
}
