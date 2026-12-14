package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubCustomerDeletionService struct {
	created    bool
	err        error
	gotID      string
	gotRequest *dto.CreateCustomerDeletionRequest
}

func (s *stubCustomerDeletionService) CreateDeletionRequest(_ context.Context, customerID string, req *dto.CreateCustomerDeletionRequest) (*dto.CustomerDeletionRequestResponse, bool, error) {
	s.gotID = customerID
	s.gotRequest = req
	if s.err != nil {
		return nil, false, s.err
	}
	return &dto.CustomerDeletionRequestResponse{
		ID:         "cdr_1",
		CustomerID: customerID,
		State:      types.CustomerDeletionStateSuppressed,
	}, s.created, nil
}

func (s *stubCustomerDeletionService) GetDeletionRequestByCustomerID(_ context.Context, customerID string) (*dto.CustomerDeletionRequestResponse, error) {
	s.gotID = customerID
	if s.err != nil {
		return nil, s.err
	}
	return &dto.CustomerDeletionRequestResponse{ID: "cdr_1", CustomerID: customerID}, nil
}

func (s *stubCustomerDeletionService) GetDeletionRequestByExternalID(_ context.Context, externalID string) (*dto.CustomerDeletionRequestResponse, error) {
	s.gotID = externalID
	if s.err != nil {
		return nil, s.err
	}
	return &dto.CustomerDeletionRequestResponse{ID: "cdr_1", SubjectRef: externalID}, nil
}

func (s *stubCustomerDeletionService) ListDeletionRequests(_ context.Context, _ *types.CustomerDeletionFilter) (*dto.ListCustomerDeletionRequestsResponse, error) {
	if s.err != nil {
		return nil, s.err
	}
	resp := types.NewListResponse([]*dto.CustomerDeletionRequestResponse{}, 0, 50, 0)
	return &resp, nil
}

func newCustomerDeletionRouter(t *testing.T, svc *stubCustomerDeletionService) *gin.Engine {
	t.Helper()

	gin.SetMode(gin.TestMode)
	log, err := logger.NewLogger(&config.Configuration{})
	require.NoError(t, err)

	h := NewCustomerHandler(nil, svc, nil, nil, nil, log)
	router := gin.New()
	router.Use(middleware.ErrorHandler())
	router.POST("/v1/customers/:id/deletion-request", h.CreateCustomerDeletionRequest)
	router.GET("/v1/customers/:id/deletion-request", h.GetCustomerDeletionRequest)
	router.GET("/v1/customers/external/:external_id/deletion-request", h.GetCustomerDeletionRequestByExternalID)
	return router
}

func TestCustomerDeletionHandler(t *testing.T) {
	tests := []struct {
		name    string
		created bool
		svcErr  error
		method  string
		path    string
		body    string
		want    int
		wantID  string
	}{
		{"create returns 201", true, nil, http.MethodPost, "/v1/customers/cus_1/deletion-request", `{"requested_via":"api"}`, http.StatusCreated, "cus_1"},
		{"repeat create returns 200", false, nil, http.MethodPost, "/v1/customers/cus_1/deletion-request", `{"requested_via":"api"}`, http.StatusOK, "cus_1"},
		{"create tolerates empty body", true, nil, http.MethodPost, "/v1/customers/cus_2/deletion-request", ``, http.StatusCreated, "cus_2"},
		{"create rejects bad json", false, nil, http.MethodPost, "/v1/customers/cus_1/deletion-request", `{`, http.StatusBadRequest, ""},
		{"create unknown customer 404", false, ierr.NewError("missing").Mark(ierr.ErrNotFound), http.MethodPost, "/v1/customers/cus_x/deletion-request", `{}`, http.StatusNotFound, "cus_x"},
		{"get by customer 200", false, nil, http.MethodGet, "/v1/customers/cus_1/deletion-request", ``, http.StatusOK, "cus_1"},
		{"get by customer 404", false, ierr.NewError("missing").Mark(ierr.ErrNotFound), http.MethodGet, "/v1/customers/cus_1/deletion-request", ``, http.StatusNotFound, "cus_1"},
		{"get by external id 200", false, nil, http.MethodGet, "/v1/customers/external/acct-42/deletion-request", ``, http.StatusOK, "acct-42"},
		{"get by external id 404", false, ierr.NewError("missing").Mark(ierr.ErrNotFound), http.MethodGet, "/v1/customers/external/acct-42/deletion-request", ``, http.StatusNotFound, "acct-42"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &stubCustomerDeletionService{created: tt.created, err: tt.svcErr}
			router := newCustomerDeletionRouter(t, svc)

			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, tt.want, w.Code, "body: %s", w.Body.String())
			if tt.wantID != "" {
				require.Equal(t, tt.wantID, svc.gotID)
			}
		})
	}
}

func TestCustomerDeletionHandlerResponseHidesCompletion(t *testing.T) {
	svc := &stubCustomerDeletionService{created: true}
	router := newCustomerDeletionRouter(t, svc)

	req := httptest.NewRequest(http.MethodPost, "/v1/customers/cus_1/deletion-request", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code)
	for _, field := range []string{"external_id", "completed_at", "redacted_at", "cooldown_until", "irreversible_started_at", "failure_reason", "retention_policy"} {
		require.NotContains(t, w.Body.String(), field)
	}
}

func TestCustomerDeletionHandlerDefaultsRequestedVia(t *testing.T) {
	svc := &stubCustomerDeletionService{created: true}
	router := newCustomerDeletionRouter(t, svc)

	req := httptest.NewRequest(http.MethodPost, "/v1/customers/cus_1/deletion-request", strings.NewReader(``))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code)
	require.NotNil(t, svc.gotRequest)
}
