package moyasar

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (brokenBody) Close() error             { return nil }

func TestClient_InvoiceRequests(t *testing.T) {
	tests := []struct {
		name         string
		cancel       bool
		status       int
		body         string
		brokenBody   bool
		transportErr error
		wantMethod   string
		wantPath     string
		wantStatus   string
		wantErr      func(error) bool
		wantErrText  string
	}{
		{name: "get", status: 200, body: `{"id":"minv_1","status":"paid","payments":[{"id":"mpay_1","status":"paid"}]}`, wantMethod: http.MethodGet, wantPath: "/v1/invoices/minv_1", wantStatus: "paid"},
		{name: "cancel", cancel: true, status: 200, body: `{"id":"minv_1","status":"canceled"}`, wantMethod: http.MethodPut, wantPath: "/v1/invoices/minv_1/cancel", wantStatus: "canceled"},
		{name: "not_found", status: 404, body: `{}`, wantErr: ierr.IsNotFound},
		{name: "moyasar_error_message_is_kept", cancel: true, status: 400, body: `{"type":"invalid_request_error","message":"Invoice is already paid"}`, wantErr: ierr.IsHTTPClient, wantErrText: "Invoice is already paid"},
		{name: "error_without_json", status: 502, body: `<html>bad gateway</html>`, wantErr: ierr.IsHTTPClient},
		{name: "unreadable_success", status: 200, body: `not json`, wantErr: isInternal},
		{name: "connection_dropped_mid_response", status: 200, brokenBody: true, wantErr: isInternal},
		{name: "moyasar_unreachable", transportErr: errors.New("connection refused"), wantErr: isInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *http.Request
			client := newVerifyTestClient(t, func(r *http.Request) (*http.Response, error) {
				got = r
				if tt.transportErr != nil {
					return nil, tt.transportErr
				}
				resp := jsonResponse(tt.status, tt.body)
				if tt.brokenBody {
					resp.Body = brokenBody{}
				}
				return resp, nil
			})

			call := client.GetInvoice
			if tt.cancel {
				call = client.CancelInvoice
			}
			inv, err := call(context.Background(), "minv_1")

			user, _, _ := got.BasicAuth()
			assert.Equal(t, "sk_test_key", user)
			if tt.wantErr != nil {
				require.Error(t, err)
				assert.True(t, tt.wantErr(err), "got %v", err)
				assert.Contains(t, err.Error(), tt.wantErrText)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantMethod, got.Method)
			assert.Equal(t, tt.wantPath, got.URL.Path)
			assert.Equal(t, tt.wantStatus, inv.Status)
		})
	}
}

func TestClient_InvoiceRequest_NoConnection(t *testing.T) {
	client := newVerifyTestClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("Moyasar must not be called without a connection")
		return nil, nil
	})
	client.connectionRepo = &scopedConnectionRepo{}

	_, err := client.GetInvoice(context.Background(), "minv_1")
	assert.True(t, ierr.IsNotFound(err), "got %v", err)
}

func isInternal(err error) bool { return errors.Is(err, ierr.ErrInternal) }
