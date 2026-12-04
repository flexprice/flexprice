package v1

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/email/render"
	"github.com/flexprice/flexprice/internal/rest/middleware"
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

type automationEmailPreviewService struct {
	service.AutomationService
	id, subject, body string
}

func (s *automationEmailPreviewService) EmailPreview(_ context.Context, id, subject, body string) (render.Content, error) {
	s.id, s.subject, s.body = id, subject, body
	return render.Content{Subject: subject, HTML: "<p>Delivery template</p>", Text: body}, nil
}
func TestAutomationEmailPreviewRequest(t *testing.T) {
	svc := &automationEmailPreviewService{}
	h := NewAutomationHandler(svc)
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	r.POST("/automations/:id/email-preview", h.EmailPreview)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/automations/mine/email-preview", strings.NewReader(`{"subject":"Unsaved subject","body":"Unsaved body"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, 200, w.Code)
	require.Equal(t, "mine", svc.id)
	require.Equal(t, "Unsaved subject", svc.subject)
	require.Contains(t, w.Body.String(), `"html":"`)
	svc.id = ""
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/automations/mine/email-preview", strings.NewReader(`{"body":"`+strings.Repeat("x", 129*1024)+`"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.NotEqual(t, 200, w.Code)
	require.Empty(t, svc.id)
}
