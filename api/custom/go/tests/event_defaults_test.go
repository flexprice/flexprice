package tests

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/flexprice/go-sdk/v2/internal/hooks"
)

func newReq(t *testing.T, method, url, body string) *http.Request {
	req, err := http.NewRequest(method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func body(t *testing.T, req *http.Request) []byte {
	rc, _ := req.GetBody()
	b, _ := io.ReadAll(rc)
	return b
}

func TestEventDefaults(t *testing.T) {
	h := hooks.New()
	ctx := hooks.BeforeRequestContext{}

	orig := newReq(t, "POST", "https://api.test/v1/events?x=1", `{"event_name":"a"}`)
	first, _ := h.BeforeRequest(ctx, orig)
	var ev map[string]any
	if err := json.Unmarshal(body(t, first), &ev); err != nil {
		t.Fatal(err)
	}
	if ev["event_id"] == "" || ev["event_id"] == nil || ev["timestamp"] == nil || ev["event_name"] != "a" {
		t.Fatalf("not filled: %v", ev)
	}
	if first.ContentLength != int64(len(body(t, first))) {
		t.Fatal("content length mismatch")
	}

	rc, _ := first.GetBody()
	first.Body = rc
	second, _ := h.BeforeRequest(ctx, first)
	if !bytes.Equal(body(t, first), body(t, second)) {
		t.Fatal("retry changed values")
	}

	kept := newReq(t, "POST", "https://api.test/v1/events", `{"event_id":"mine","timestamp":"2020-01-01T00:00:00Z"}`)
	out, _ := h.BeforeRequest(ctx, kept)
	if out != kept {
		t.Fatal("caller values rewritten")
	}

	bulk := newReq(t, "POST", "https://api.test/v1/events/bulk", `{"events":[{"event_id":"mine"},{"event_name":"b"}]}`)
	out, _ = h.BeforeRequest(ctx, bulk)
	var bb struct {
		Events []map[string]any `json:"events"`
	}
	_ = json.Unmarshal(body(t, out), &bb)
	if bb.Events[0]["event_id"] != "mine" || bb.Events[0]["timestamp"] == nil || bb.Events[1]["event_id"] == nil {
		t.Fatalf("bulk wrong: %v", bb.Events)
	}

	other := newReq(t, "POST", "https://api.test/v1/customers", `{"name":"x"}`)
	if out, _ = h.BeforeRequest(ctx, other); out != other {
		t.Fatal("non-event endpoint touched")
	}
	bad := newReq(t, "POST", "https://api.test/v1/events", `not json`)
	if out, _ = h.BeforeRequest(ctx, bad); out != bad {
		t.Fatal("invalid body touched")
	}
}
