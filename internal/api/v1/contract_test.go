package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	"github.com/flexprice/flexprice/internal/logger"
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
