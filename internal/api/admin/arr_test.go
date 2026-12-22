package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	adminv1 "github.com/flexprice/flexprice/internal/api/admin/v1"
	admindto "github.com/flexprice/flexprice/internal/api/dto/admin"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

type fakeAdminARRService struct {
	req   admindto.StartARRBackfillRequest
	err   error
	wfID  string
	runID string
}

func (f *fakeAdminARRService) StartBackfill(_ context.Context, req admindto.StartARRBackfillRequest) (*admindto.StartARRBackfillResponse, error) {
	f.req = req
	if f.err != nil {
		return nil, f.err
	}
	return &admindto.StartARRBackfillResponse{Started: 1}, nil
}

func (f *fakeAdminARRService) GetWorkflowStatus(_ context.Context, workflowID, runID string) (*admindto.WorkflowStatusResponse, error) {
	f.wfID, f.runID = workflowID, runID
	if f.err != nil {
		return nil, f.err
	}
	return &admindto.WorkflowStatusResponse{WorkflowID: workflowID, RunID: runID, Status: "Completed"}, nil
}

func TestAdminARRRoutes(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		method string
		path   string
		body   string
		err    error
		status int
		want   string
	}{
		{name: "missing secret", method: http.MethodPost, path: "/v1/arr/backfill", status: http.StatusUnauthorized},
		{name: "empty body starts all-envs backfill", secret: "test-secret", method: http.MethodPost, path: "/v1/arr/backfill", status: http.StatusAccepted, want: `"started":1`},
		{name: "single env with force", secret: "test-secret", method: http.MethodPost, path: "/v1/arr/backfill", body: `{"tenant_id":"t1","environment_id":"e1","force":true}`, status: http.StatusAccepted, want: `"started":1`},
		{name: "invalid JSON", secret: "test-secret", method: http.MethodPost, path: "/v1/arr/backfill", body: `{`, status: http.StatusBadRequest},
		{name: "conflict when running", secret: "test-secret", method: http.MethodPost, path: "/v1/arr/backfill", body: `{"tenant_id":"t1","environment_id":"e1","force":true}`, err: ierr.NewError("running").Mark(ierr.ErrAlreadyExists), status: http.StatusConflict},
		{name: "workflow status found", secret: "test-secret", method: http.MethodGet, path: "/v1/workflows/arr-backfill-e1-v1?run_id=r1", status: http.StatusOK, want: `"status":"Completed"`},
		{name: "workflow status not found", secret: "test-secret", method: http.MethodGet, path: "/v1/workflows/missing", err: ierr.NewError("not found").Mark(ierr.ErrNotFound), status: http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeAdminARRService{err: tc.err}
			server := NewRouter(Handlers{Health: adminv1.NewHealthHandler(), ARR: adminv1.NewARRHandler(svc)}, nil, "test-secret")
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.secret != "" {
				req.Header.Set("X-Admin-Secret", tc.secret)
			}
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			if tc.want != "" {
				require.Contains(t, rec.Body.String(), tc.want)
			}
		})
	}
}
