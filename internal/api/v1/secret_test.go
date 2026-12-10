package v1

import (
	"context"
	"net/http"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/secret"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubSecretService struct {
	service.SecretService
	called bool
	cidrs  []string
}

func (s *stubSecretService) UpdateAPIKey(_ context.Context, id string, req *dto.UpdateAPIKeyRequest) (*secret.Secret, error) {
	s.called, s.cidrs = true, req.AllowedCIDRs
	return &secret.Secret{ID: id, AllowedCIDRs: req.AllowedCIDRs}, nil
}

func TestUpdateAPIKeyHandlerBinding(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantCode int
	}{
		{name: "empty body rejected", body: `{}`, wantCode: http.StatusBadRequest},
		{name: "null list rejected", body: `{"allowed_cidrs":null}`, wantCode: http.StatusBadRequest},
		{name: "empty list clears", body: `{"allowed_cidrs":[]}`, wantCode: http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log, err := logger.NewLogger(&config.Configuration{})
			require.NoError(t, err)
			svc := &stubSecretService{}
			router := gin.New()
			router.Use(middleware.ErrorHandler())
			router.PATCH("/v1/secrets/api/keys/:id", NewSecretHandler(svc, log).UpdateAPIKey)

			rec := doPasswordRequest(router, http.MethodPatch, "/v1/secrets/api/keys/secret_1", tc.body)

			require.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
			require.Equal(t, tc.wantCode == http.StatusOK, svc.called)
			if svc.called {
				require.NotNil(t, svc.cidrs)
				require.Empty(t, svc.cidrs)
			}
		})
	}
}
