package v1

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// An optional body is read whatever Content-Length says: a chunked request reports -1.
func TestBindOptionalJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name          string
		body          string
		contentLength int64
		wantCustomer  string
		wantErr       bool
	}{
		{name: "chunked body", body: `{"customer_id":"cust_1"}`, contentLength: -1, wantCustomer: "cust_1"},
		{name: "sized body", body: `{"customer_id":"cust_2"}`, contentLength: 24, wantCustomer: "cust_2"},
		{name: "no body", body: "", contentLength: 0},
		{name: "chunked empty body", body: "  \n", contentLength: -1},
		{name: "malformed body", body: `{"customer_id":`, contentLength: -1, wantErr: true},
		{name: "oversized body", body: `{"customer_id":"` + strings.Repeat("x", maxOptionalJSONBodyBytes) + `"}`, contentLength: -1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/bank-transactions/btxn_1/confirm", strings.NewReader(tt.body))
			c.Request.ContentLength = tt.contentLength

			var req dto.ConfirmBankTransactionRequest
			err := bindOptionalJSON(c, &req)
			if tt.wantErr {
				require.True(t, ierr.IsValidation(err), "%v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCustomer, lo.FromPtr(req.CustomerID))
		})
	}
}

// A statement over the upload cap is refused for its size, not as if no file were attached.
func TestPaymentImportUploadNamesTheSize(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name     string
		size     int
		wantHint string
	}{
		{name: "over the cap", size: int(middleware.MaxPaymentImportBodyBytes) + 1, wantHint: "The file is over 10 MB; split the statement or export a shorter period"},
		{name: "no file field", size: -1, wantHint: "Attach the statement as the file field, up to 10 MB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			if tt.size >= 0 {
				part, err := form.CreateFormFile("file", "big.csv")
				require.NoError(t, err)
				_, err = part.Write(bytes.Repeat([]byte("x"), tt.size))
				require.NoError(t, err)
			}
			require.NoError(t, form.Close())

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest("POST", "/bank-transactions/imports/preview", &body)
			c.Request.Header.Set("Content-Type", form.FormDataContentType())
			c.Request.Body = http.MaxBytesReader(recorder, c.Request.Body, middleware.MaxPaymentImportBodyBytes)

			_, err := paymentImportUpload(c)
			require.True(t, ierr.IsValidation(err), "%v", err)
			require.Equal(t, tt.wantHint, cerrors.GetAllHints(err)[0])
		})
	}
}
