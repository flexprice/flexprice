package v1

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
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
		{"already exists", exists, false},
		{"permission denied", denied, false},
		{"not found", notFound, true},
		{"database", db, true},
		{"unmarked", unmarked, true},
		{"all terminal joined", errors.Join(validation, invalidOp), false},
		{"mixed joined", errors.Join(validation, notFound), true},
		{"nested mixed", errors.Join(validation, errors.Join(exists, db)), true},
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

			handler.finishWebhook(c, types.SecretProviderPaddle, tt.err)

			require.Equal(t, tt.want, w.Code)
		})
	}
}
