package e2eprobe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	sdkerrors "github.com/flexprice/go-sdk/v2/models/errors"
	"github.com/flexprice/go-sdk/v2/models/types"
)

func TestErrorf_EnrichesAPIError(t *testing.T) {
	apiErr := sdkerrors.NewAPIError("bad request", 400, `{"detail":"missing field"}`, &http.Response{StatusCode: 400, Header: http.Header{"X-Request-Id": {"req-api"}}})
	err := Errorf(map[string]string{"customer_id": "cust_1"}, "delete customer: %w", apiErr)

	attrs := AttributesFrom(err)
	if attrs == nil {
		t.Fatal("expected CheckError attributes, got nil")
	}
	if attrs["status_code"] != "400" {
		t.Errorf("expected status_code=400, got %q", attrs["status_code"])
	}
	if attrs["request_id"] != "req-api" {
		t.Errorf("the server's X-Request-ID must be recorded, got %q", attrs["request_id"])
	}
	if attrs["error_body"] != `{"detail":"missing field"}` {
		t.Errorf("expected error_body to carry the JSON, got %q", attrs["error_body"])
	}
	if attrs["customer_id"] != "cust_1" {
		t.Errorf("caller attribute lost; got %q", attrs["customer_id"])
	}
}

func TestErrorf_EnrichesErrorResponse(t *testing.T) {
	// Mimic the production case: a typed response with empty fields → Error()
	// marshals to literal "{}". The status code lives on HTTPMeta.
	eer := &sdkerrors.ErrorResponse{
		HTTPMeta: types.HTTPMetadata{
			Response: &http.Response{StatusCode: 500, Header: http.Header{"X-Request-Id": {"req-typed"}}},
		},
	}
	err := Errorf(map[string]string{"event_name": "e2eprobe_latest"}, "analytics for x/y: %w", eer)

	attrs := AttributesFrom(err)
	if attrs == nil {
		t.Fatal("expected attributes, got nil")
	}
	if attrs["status_code"] != "500" {
		t.Errorf("expected status_code=500, got %q", attrs["status_code"])
	}
	if attrs["request_id"] != "req-typed" {
		t.Errorf("the server's X-Request-ID must be recorded, got %q", attrs["request_id"])
	}
	if attrs["error_body"] != "{}" {
		t.Errorf("expected error_body=%q (the bare {} body we've been chasing), got %q",
			"{}", attrs["error_body"])
	}
	if attrs["event_name"] != "e2eprobe_latest" {
		t.Errorf("caller attribute lost; got %q", attrs["event_name"])
	}
}

func TestErrorf_PlainErrorIsUntouched(t *testing.T) {
	// Non-SDK errors should not get spurious status_code attributes.
	err := Errorf(map[string]string{"customer_id": "cust_1"}, "parse %q: %w", "bad", fmt.Errorf("invalid input"))

	attrs := AttributesFrom(err)
	if attrs == nil {
		t.Fatal("expected attributes, got nil")
	}
	if _, ok := attrs["status_code"]; ok {
		t.Errorf("status_code should not be set for non-SDK errors, got %q", attrs["status_code"])
	}
	if _, ok := attrs["error_body"]; ok {
		t.Errorf("error_body should not be set for non-SDK errors, got %q", attrs["error_body"])
	}
}

func TestErrorf_CallerAttributeWinsOnConflict(t *testing.T) {
	// If the caller already set status_code, enrichment must not overwrite it.
	apiErr := sdkerrors.NewAPIError("bad", 400, "{}", nil)
	err := Errorf(map[string]string{"status_code": "caller-set"}, "wrap: %w", apiErr)

	attrs := AttributesFrom(err)
	if attrs["status_code"] != "caller-set" {
		t.Errorf("caller attribute overwritten; got %q, want caller-set", attrs["status_code"])
	}
}

func TestErrorf_NilAttrsIsHandled(t *testing.T) {
	apiErr := sdkerrors.NewAPIError("bad", 400, "{}", nil)
	err := Errorf(nil, "wrap: %w", apiErr)

	attrs := AttributesFrom(err)
	if attrs == nil {
		t.Fatal("expected attributes when caller passed nil, got nil")
	}
	if attrs["status_code"] != "400" {
		t.Errorf("expected status_code=400 from enrichment, got %q", attrs["status_code"])
	}
}

func TestAttributesFrom_NoCheckErrorReturnsNil(t *testing.T) {
	if attrs := AttributesFrom(errors.New("plain")); attrs != nil {
		t.Errorf("expected nil, got %v", attrs)
	}
	if attrs := AttributesFrom(nil); attrs != nil {
		t.Errorf("expected nil for nil err, got %v", attrs)
	}
}

func TestIsInfra(t *testing.T) {
	status502 := int64(502)
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"api 500", sdkerrors.NewAPIError("x", 500, "", nil), true},
		{"response 502", &sdkerrors.ErrorResponse{HTTPStatusCode: &status502}, true},
		{"deadline", context.DeadlineExceeded, true},
		{"wrapped deadline", fmt.Errorf("get: %w", context.DeadlineExceeded), true},
		{"url error", &url.Error{Op: "Post", URL: "http://x", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, true},
		{"api 400", sdkerrors.NewAPIError("x", 400, "", nil), false},
		{"undecodable 500", sdkerrors.NewResponseValidationError("x", 500, "<html>", nil, errors.New("decode")), true},
		{"undecodable 400", sdkerrors.NewResponseValidationError("x", 400, "{}", nil, errors.New("decode")), false},
		{"plain", errors.New("assertion"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		if got := IsInfra(tc.err); got != tc.want {
			t.Errorf("%s: IsInfra = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFail_RecordsTheResponseIdentityOfABareSDKError(t *testing.T) {
	undecodable := sdkerrors.NewResponseValidationError("x", 502, "<html>", &http.Response{StatusCode: 502, Header: http.Header{"X-Request-Id": {"req-raw"}}}, errors.New("decode"))
	r := Fail("analytics", undecodable, map[string]string{"persona": "taxed"})
	if r.Attrs["status_code"] != "502" || r.Attrs["request_id"] != "req-raw" || r.Attrs["persona"] != "taxed" {
		t.Fatalf("a failure must carry the status and request id of the response that caused it: %+v", r.Attrs)
	}
	if !r.Infra {
		t.Fatal("an undecodable 502 is an infrastructure failure")
	}
}

func TestErrorf_ClipsTheResponseBody(t *testing.T) {
	huge := strings.Repeat("x", 5000)
	attrs := AttributesFrom(Errorf(nil, "ingest: %w", sdkerrors.NewAPIError("bad gateway", 502, huge, nil)))
	if got := attrs["error_body"]; len(got) > maxErrorBody+8 || !strings.HasPrefix(got, strings.Repeat("x", maxErrorBody)) {
		t.Fatalf("error_body must be clipped to %d bytes, got %d", maxErrorBody, len(got))
	}
}
