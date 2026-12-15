package v1

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	cerrors "github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A statement over the upload cap is refused for its size, not as if no file were attached; neither reaches the service.
func TestImportStatementUploadRefusals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name     string
		size     int
		mapping  string
		wantHint string
	}{
		{name: "over the cap", size: int(middleware.MaxStatementImportBodyBytes) + 1, wantHint: "The file is over 10 MB; split the statement or export a shorter period"},
		{name: "no file field", size: -1, wantHint: "Attach the statement as the file field, up to 10 MB"},
		{name: "mapping is not JSON", size: 10, mapping: "date=Date", wantHint: "mapping must be a JSON object of field to column name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			if tt.size >= 0 {
				part, err := form.CreateFormFile("file", "statement.csv")
				require.NoError(t, err)
				_, err = part.Write(bytes.Repeat([]byte("x"), tt.size))
				require.NoError(t, err)
			}
			if tt.mapping != "" {
				require.NoError(t, form.WriteField("mapping", tt.mapping))
			}
			require.NoError(t, form.Close())

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/bank-transactions/imports/preview", &body)
			c.Request.Header.Set("Content-Type", form.FormDataContentType())
			c.Request.Body = http.MaxBytesReader(recorder, c.Request.Body, middleware.MaxStatementImportBodyBytes)

			(&BankTransactionHandler{}).importStatement(c, nil) // refused before the service is called
			require.Len(t, c.Errors, 1)
			err := c.Errors[0].Err
			require.True(t, ierr.IsValidation(err), "%v", err)
			require.Equal(t, tt.wantHint, cerrors.GetAllHints(err)[0])
		})
	}
}
