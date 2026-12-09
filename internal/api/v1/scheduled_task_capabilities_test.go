package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
)

type capabilitiesStub struct{ service.ScheduledTaskService }

func (capabilitiesStub) GetCapabilities(context.Context) *dto.ScheduledTaskCapabilitiesResponse {
	return &dto.ScheduledTaskCapabilitiesResponse{Email: dto.ExportEmailCapability{MaxRecipients: types.MaxExportEmailRecipients}}
}

func TestGetCapabilities_UnavailableByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewScheduledTaskHandler(capabilitiesStub{}, nil)
	r := gin.New()
	r.GET("/tasks/scheduled/capabilities", h.GetCapabilities)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tasks/scheduled/capabilities", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	var resp dto.ScheduledTaskCapabilitiesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Email.Available || resp.Email.MaxRecipients != 10 {
		t.Errorf("unexpected %+v", resp)
	}
}

type listStub struct {
	service.ScheduledTaskService
	origin, excludeOrigin types.ExportOrigin
	calls                 int
}

func (s *listStub) ListScheduledTasks(_ context.Context, _ *types.QueryFilter, _ string, _ types.ScheduledTaskEntityType, _ types.ScheduledTaskInterval, _ string, origin, excludeOrigin types.ExportOrigin) (*dto.ListScheduledTasksResponse, error) {
	s.calls++
	s.origin, s.excludeOrigin = origin, excludeOrigin
	return &dto.ListScheduledTasksResponse{}, nil
}

func TestListScheduledTasks_OriginFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name        string
		query       string
		wantInvalid bool
		wantOrigin  types.ExportOrigin
		wantExclude types.ExportOrigin
	}{
		{"none", "", false, "", ""},
		{"origin", "?origin=customers_page", false, types.ExportOriginCustomersPage, ""},
		{"exclude origin", "?exclude_origin=customers_page", false, "", types.ExportOriginCustomersPage},
		{"invalid origin", "?origin=bogus", true, "", ""},
		{"invalid exclude origin", "?exclude_origin=bogus", true, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &listStub{}
			h := NewScheduledTaskHandler(stub, nil)
			r := gin.New()
			r.GET("/tasks/scheduled", h.ListScheduledTasks)

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tasks/scheduled"+tt.query, nil))

			if tt.wantInvalid {
				if stub.calls != 0 {
					t.Fatalf("service called for invalid origin")
				}
				return
			}
			if w.Code != http.StatusOK || stub.calls != 1 {
				t.Fatalf("status %d calls %d", w.Code, stub.calls)
			}
			if stub.origin != tt.wantOrigin || stub.excludeOrigin != tt.wantExclude {
				t.Errorf("origin %q exclude %q", stub.origin, stub.excludeOrigin)
			}
		})
	}
}
