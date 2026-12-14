package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stubEventDeletionService struct {
	service.EventDeletionService
	err      error
	gotRetry string
	gotList  *dto.ListEventDeletionsRequest
}

func (s *stubEventDeletionService) List(_ context.Context, req *dto.ListEventDeletionsRequest) (*types.ListResponse[*dto.EventDeletionStatusResponse], error) {
	s.gotList = req
	resp := types.NewListResponse([]*dto.EventDeletionStatusResponse{{RequestID: "evdrun_1"}}, 1, 10, 0)
	return &resp, nil
}

func (s *stubEventDeletionService) Get(_ context.Context, requestID string) (*dto.EventDeletionStatusResponse, error) {
	return &dto.EventDeletionStatusResponse{RequestID: requestID}, nil
}

func (s *stubEventDeletionService) Retry(_ context.Context, requestID string) (*dto.DeleteEventsResponse, error) {
	s.gotRetry = requestID
	if s.err != nil {
		return nil, s.err
	}

	return &dto.DeleteEventsResponse{RequestID: requestID}, nil
}

func TestEventsHandler_RetryEventDeletion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log, err := logger.NewLogger(&config.Configuration{})
	require.NoError(t, err)

	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{name: "failed request is requeued", wantStatus: http.StatusAccepted},
		{name: "already queued", err: ierr.NewError("queued").Mark(ierr.ErrAlreadyExists), wantStatus: http.StatusConflict},
		{name: "completed or failed", err: ierr.NewError("closed").Mark(ierr.ErrInvalidOperation), wantStatus: http.StatusBadRequest},
		{name: "unknown request", err: ierr.NewError("missing").Mark(ierr.ErrNotFound), wantStatus: http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &stubEventDeletionService{err: tt.err}
			handler := NewEventsHandler(nil, nil, nil, nil, svc, &config.Configuration{}, log)
			router := gin.New()
			router.Use(middleware.ErrorHandler())
			router.POST("/v1/events/delete/:request_id/retry", handler.RetryEventDeletion)

			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/events/delete/evdrun_1/retry", nil))

			require.Equal(t, tt.wantStatus, recorder.Code)
			require.Equal(t, "evdrun_1", svc.gotRetry)
			if tt.wantStatus == http.StatusAccepted {
				require.JSONEq(t, `{"request_id":"evdrun_1"}`, recorder.Body.String())
			}
		})
	}
}

func TestEventsHandler_HasNoResumeEndpoint(t *testing.T) {
	_, found := reflect.TypeOf(&EventsHandler{}).MethodByName("ResumeEventDeletion")

	require.False(t, found, "the resume endpoint is replaced by retry")
}

func TestEventsHandler_ListEventDeletions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	log, err := logger.NewLogger(&config.Configuration{})
	require.NoError(t, err)

	svc := &stubEventDeletionService{}
	handler := NewEventsHandler(nil, nil, nil, nil, svc, &config.Configuration{}, log)
	router := gin.New()
	router.Use(middleware.ErrorHandler())
	router.GET("/v1/events/delete", handler.ListEventDeletions)
	router.GET("/v1/events/delete/:request_id", handler.GetEventDeletion)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/events/delete?status=FAILED&limit=10&offset=20&external_customer_id=cus_1&feature_ids=f1&feature_ids=f2&start_time=2026-04-01T00:00:00Z&end_time=2026-04-02T00:00:00Z", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, types.EventDeletionStatusFailed, svc.gotList.Status)
	require.Equal(t, 10, *svc.gotList.Limit)
	require.Equal(t, 20, *svc.gotList.Offset)
	require.Equal(t, "cus_1", svc.gotList.ExternalCustomerID)
	require.Equal(t, []string{"f1", "f2"}, svc.gotList.FeatureIDs)
	require.Equal(t, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), *svc.gotList.StartTime)
	require.Equal(t, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), *svc.gotList.EndTime)
	require.Contains(t, recorder.Body.String(), `"pagination":{"total":1,"limit":10,"offset":0}`)

	byID := httptest.NewRecorder()
	router.ServeHTTP(byID, httptest.NewRequest(http.MethodGet, "/v1/events/delete/evdrun_9", nil))
	require.Equal(t, http.StatusOK, byID.Code)
	require.Contains(t, byID.Body.String(), `"request_id":"evdrun_9"`)
}
