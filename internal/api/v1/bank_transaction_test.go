package v1

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
			c.Request = httptest.NewRequest(http.MethodPost, "/transactions/imports/preview", &body)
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

// A confirm, ignore or reopen body over the cap, and a confirm with no lines or more than 100, are refused before the
// service is called.
func TestBankTransactionActionRefusals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	confirm := func(lines int) string {
		items := make([]string, lines)
		for i := range items {
			items[i] = `{"invoice_id":"inv_` + strconv.Itoa(i) + `","amount":"1"}`
		}
		return `{"customer_id":"cust_1","lines":[` + strings.Join(items, ",") + `]}`
	}
	h := &BankTransactionHandler{}
	tests := []struct {
		name    string
		handler gin.HandlerFunc
		body    string
	}{
		{"confirm with no lines", h.ConfirmBankTransaction, confirm(0)},
		{"confirm with 101 lines", h.ConfirmBankTransaction, confirm(101)},
		{"confirm over the body cap", h.ConfirmBankTransaction, confirm(1) + strings.Repeat(" ", int(middleware.MaxBankTransactionActionBodyBytes))},
		{"ignore over the body cap", h.IgnoreBankTransaction, `{"reason":"payout"}` + strings.Repeat(" ", int(middleware.MaxBankTransactionActionBodyBytes))},
		{"reopen over the body cap", h.ReopenBankTransaction, `{"reason":"mistake"}` + strings.Repeat(" ", int(middleware.MaxBankTransactionActionBodyBytes))},
		{"retry body that is not JSON", h.RetryMatching, `{"all_pending":`},
		{"retry with all_pending not a boolean", h.RetryMatching, `{"all_pending":"yes"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/transactions/btxn_1/confirm", strings.NewReader(tt.body))
			c.Request.Header.Set("Content-Type", "application/json")
			middleware.BodyLimitMiddleware(middleware.MaxBankTransactionActionBodyBytes)(c)

			tt.handler(c) // a nil service: reaching it panics
			require.Len(t, c.Errors, 1)
			require.True(t, ierr.IsValidation(c.Errors[0].Err), "%v", c.Errors[0].Err)
		})
	}
}
