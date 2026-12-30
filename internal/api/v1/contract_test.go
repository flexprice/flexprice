package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type documentIngest struct {
	contractsvc.ContractIngestService
}

func (documentIngest) DownloadDocument(_ context.Context, contractID string) (*types.ContractDocument, []byte, error) {
	return &types.ContractDocument{FileName: contractID + " señal.png", MediaType: "image/png"}, []byte("\x89PNG\xff\x00"), nil
}

func TestGetContractDocument(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/contracts/:id/document", NewContractHandler(nil, documentIngest{}, logger.NewNoopLogger()).GetContractDocument)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/contracts/contract_1/document", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.Equal(t, "inline; filename*=utf-8''contract_1%20se%C3%B1al.png", rec.Header().Get("Content-Disposition"))
	require.Equal(t, []byte("\x89PNG\xff\x00"), rec.Body.Bytes())
}

func (documentIngest) CompleteDraft(_ context.Context, contractID string, req *dto.CompleteDraftRequest) (*dto.ContractResponse, error) {
	if req == nil {
		return &dto.ContractResponse{ID: contractID + " from its review"}, nil
	}
	return &dto.ContractResponse{ID: contractID + " in " + req.Currency}, nil
}

func TestCompleteDraft(t *testing.T) {
	tests := []struct {
		name, body, want string
		status           int
	}{
		{"no body", "", "contract_1 from its review", http.StatusOK},
		{"a body", `{"currency":"USD"}`, "contract_1 in USD", http.StatusOK},
		{"an empty object is a body", `{}`, "contract_1 in ", http.StatusOK},
		{"a broken body", `{"currency":`, "", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(middleware.ErrorHandler())
			router.POST("/contracts/:id/complete-draft", NewContractHandler(nil, documentIngest{}, logger.NewNoopLogger()).CompleteDraft)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/contracts/contract_1/complete-draft", strings.NewReader(tt.body)))

			require.Equal(t, tt.status, rec.Code)
			require.Contains(t, rec.Body.String(), tt.want)
		})
	}
}
