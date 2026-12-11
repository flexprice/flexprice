package v1

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	ierr "github.com/flexprice/flexprice/internal/errors"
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
