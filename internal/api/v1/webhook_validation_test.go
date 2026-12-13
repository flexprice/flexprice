package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWebhookRetryable(t *testing.T) {
	validation := ierr.NewError("bad payment").Mark(ierr.ErrValidation)
	invalidOp := ierr.NewError("already paid").Mark(ierr.ErrInvalidOperation)
	exists := ierr.NewError("dup").Mark(ierr.ErrAlreadyExists)
	denied := ierr.NewError("denied").Mark(ierr.ErrPermissionDenied)
	notFound := ierr.NewError("invoice missing").Mark(ierr.ErrNotFound)
	db := ierr.NewError("db").Mark(ierr.ErrDatabase)
	unmarked := errors.New("db timeout")

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"validation", validation, false},
		{"invalid operation", invalidOp, false},
		{"already exists", exists, true},
		{"permission denied", denied, false},
		{"not found", notFound, true},
		{"database", db, true},
		{"unmarked", unmarked, true},
		{"all terminal joined", errors.Join(validation, invalidOp), false},
		{"mixed joined", errors.Join(validation, notFound), true},
		{"nested mixed", errors.Join(validation, errors.Join(exists, db)), true},
		{"database re-marked as validation", ierr.WithError(db).Mark(ierr.ErrValidation), true},
		{"wrapped mixed join", fmt.Errorf("dispatch: %w", errors.Join(invalidOp, notFound)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, webhookRetryable(tt.err))
		})
	}
}

func TestFinishWebhook(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := setupPaddleWebhookHandler(t, nil)

	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, http.StatusOK},
		{"validation", ierr.NewError("x").Mark(ierr.ErrValidation), http.StatusOK},
		{"not found", ierr.NewError("x").Mark(ierr.ErrNotFound), http.StatusInternalServerError},
		{"unmarked", errors.New("x"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/webhooks/paddle/tenant_test/env_test", nil)

			handler.finishWebhook(c, types.SecretProviderPaddle, tt.err, "", "")

			require.Equal(t, tt.want, w.Code)
		})
	}
}

func TestRejectWebhookConnection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := setupPaddleWebhookHandler(t, nil)
	db := ierr.NewError("x").Mark(ierr.ErrDatabase)

	tests := []struct {
		name string
		err  error
		want int
	}{
		{"not found", ierr.NewError("x").Mark(ierr.ErrNotFound), http.StatusNotFound},
		{"unusable credentials", ierr.NewError("x").Mark(ierr.ErrValidation), http.StatusUnauthorized},
		{"database", db, http.StatusInternalServerError},
		{"database re-marked as validation", ierr.WithError(db).Mark(ierr.ErrValidation), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe/tenant_test/env_test", nil)

			handler.rejectWebhookConnection(c, types.SecretProviderStripe, tt.err)

			require.Equal(t, tt.want, w.Code)
		})
	}
}

func TestHandleMoyasarWebhook_RejectsWhenSecretCannotBeDecrypted(t *testing.T) {
	gin.SetMode(gin.TestMode)

	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_test"), "env_test")
	connRepo := testutil.NewInMemoryConnectionStore()
	require.NoError(t, connRepo.Create(ctx, &connection.Connection{
		ID:           types.GenerateUUIDWithPrefix("conn"),
		Name:         "test-moyasar-connection",
		ProviderType: types.SecretProviderMoyasar,
		EncryptedSecretData: types.ConnectionMetadata{
			Moyasar: &types.MoyasarConnectionMetadata{SecretKey: "not-valid-ciphertext", WebhookSecret: "not-valid-ciphertext"},
		},
		EnvironmentID: "env_test",
		BaseModel:     types.BaseModel{TenantID: "tenant_test", Status: types.StatusPublished},
	}))
	handler := setupPaddleWebhookHandler(t, connRepo)

	router := gin.New()
	router.POST("/v1/webhooks/moyasar/:tenant_id/:environment_id", handler.HandleMoyasarWebhook)
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/moyasar/tenant_test/env_test",
		strings.NewReader(`{"id":"ev_1","type":"payment_paid","secret_token":"x","data":{}}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusUnauthorized, w.Code)
}
