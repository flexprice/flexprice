package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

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
}

func (s *stubEventDeletionService) Retry(_ context.Context, requestID string) (*dto.DeleteEventsResponse, error) {
	s.gotRetry = requestID
	if s.err != nil {
		return nil, s.err
	}

	return &dto.DeleteEventsResponse{RequestID: requestID, Status: types.EventDeletionStatusDeleting}, nil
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
				require.JSONEq(t, `{"request_id":"evdrun_1","status":"DELETING"}`, recorder.Body.String())
			}
		})
	}
}

func TestEventsHandler_HasNoResumeEndpoint(t *testing.T) {
	_, found := reflect.TypeOf(&EventsHandler{}).MethodByName("ResumeEventDeletion")

	require.False(t, found, "the resume endpoint is replaced by retry")
}
