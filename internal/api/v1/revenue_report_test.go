package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubARRReportService struct {
	service.ARRService
	lastReq *dto.ArrWaterfallRequest
	resp    *dto.ArrWaterfallResponse
	err     error
}

func (s *stubARRReportService) GetARRWaterfall(_ context.Context, req *dto.ArrWaterfallRequest) (*dto.ArrWaterfallResponse, error) {
	s.lastReq = req
	return s.resp, s.err
}

func TestRevenueReportHandler_GetArrWaterfall(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name           string
		body           string
		resp           *dto.ArrWaterfallResponse
		svcErr         error
		wantStatus     int
		wantValidation bool
		wantBodySubstr string
		checkReq       func(t *testing.T, req *dto.ArrWaterfallRequest)
	}{
		{
			name: "valid request",
			body: `{"start_date":"2026-01-01","granularity":"month","include_items":true}`,
			resp: &dto.ArrWaterfallResponse{
				Status: types.ARRWaterfallStatusPreparing,
				Totals: []dto.ArrWaterfallPeriodTotal{},
				Items:  []dto.ArrWaterfallItem{},
			},
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"status":"preparing"`,
			checkReq: func(t *testing.T, req *dto.ArrWaterfallRequest) {
				require.NotNil(t, req)
				assert.Equal(t, "2026-01-01", req.StartDate)
				assert.Equal(t, types.ARRWaterfallGranularityMonth, req.Granularity)
				assert.True(t, req.IncludeItems)
			},
		},
		{
			name: "empty body defaults cleanly",
			body: ``,
			resp: &dto.ArrWaterfallResponse{
				Status: types.ARRWaterfallStatusDisabled,
				Totals: []dto.ArrWaterfallPeriodTotal{},
				Items:  []dto.ArrWaterfallItem{},
			},
			wantStatus:     http.StatusOK,
			wantBodySubstr: `"status":"disabled"`,
		},
		{
			name:           "invalid json returns validation error",
			body:           `{"start_date":`,
			wantValidation: true,
		},
		{
			name:           "service error propagated",
			body:           `{}`,
			svcErr:         ierr.NewError("bad range").Mark(ierr.ErrValidation),
			wantValidation: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &stubARRReportService{resp: tc.resp, err: tc.svcErr}
			h := NewRevenueReportHandler(nil, svc, nil)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/revenue_reports/arr_waterfall", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")

			h.GetArrWaterfall(c)

			if tc.wantValidation {
				require.NotEmpty(t, c.Errors)
				assert.True(t, ierr.IsValidation(c.Errors.Last().Err))
				return
			}
			require.Empty(t, c.Errors)
			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.wantBodySubstr)
			if tc.checkReq != nil {
				tc.checkReq(t, svc.lastReq)
			}
		})
	}
}
