package v1

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type automationLifecycleService struct {
	service.AutomationService
	id, state, revision string
	version             int
}

func (s *automationLifecycleService) Lifecycle(_ context.Context, id string, version int, state, revision string) (*automation.Definition, error) {
	s.id, s.version, s.state, s.revision = id, version, state, revision
	return &automation.Definition{ID: id, State: state}, nil
}

func TestAutomationLifecycleRequests(t *testing.T) {
	for _, tc := range []struct{ name, method, path, body, state string }{
		{"resume", "POST", "/automations/auto/resume", `{"expected_version":4}`, "resume"},
		{"archive", "POST", "/automations/auto/archive", `{"expected_version":4}`, "archived"},
		{"legacy archive", "DELETE", "/automations/auto?expected_version=4", "", "archived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &automationLifecycleService{}
			h := NewAutomationHandler(svc)
			router := gin.New()
			router.POST("/automations/:id/resume", h.Resume)
			router.POST("/automations/:id/archive", h.ArchiveVersion)
			router.DELETE("/automations/:id", h.Archive)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, 200, response.Code)
			require.Equal(t, "auto", svc.id)
			require.Equal(t, 4, svc.version)
			require.Equal(t, tc.state, svc.state)
			require.Empty(t, svc.revision)
		})
	}
}
