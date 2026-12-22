package v1

import (
	"context"
	"net/http"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubConnectionService struct {
	service.ConnectionService
	created bool
}

func (s *stubConnectionService) CreateConnection(_ context.Context, req dto.CreateConnectionRequest) (*dto.ConnectionResponse, error) {
	s.created = true
	return &dto.ConnectionResponse{Name: req.Name, ProviderType: req.ProviderType}, nil
}

// A mailbox is connected only through Settings > Email senders, which proves the address, so the generic create
// refuses it before the service runs.
func TestCreateConnectionHandlerRefusesMailboxes(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantCode    int
		wantCreated bool
	}{
		{name: "mailbox refused", body: `{"name":"AR mailbox","provider_type":"nylas"}`, wantCode: http.StatusBadRequest},
		{name: "other provider passes through", body: `{"name":"Stripe","provider_type":"stripe"}`, wantCode: http.StatusCreated, wantCreated: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log, err := logger.NewLogger(&config.Configuration{})
			require.NoError(t, err)
			svc := &stubConnectionService{}
			router := gin.New()
			router.Use(middleware.ErrorHandler())
			router.POST("/v1/connections", NewConnectionHandler(svc, log).CreateConnection)

			rec := doPasswordRequest(router, http.MethodPost, "/v1/connections", tc.body)

			require.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
			require.Equal(t, tc.wantCreated, svc.created)
		})
	}
}
