package e2eprobe

import (
	"errors"
	"testing"
)

func TestFail_EnrichesFromCheckError(t *testing.T) {
	inner := Errorf(map[string]string{"subscription_id": "sub_1", "step": "inner"}, "preview: %w", errors.New("boom"))
	r := Fail("preview", inner, map[string]string{"step": "outer"})

	if r.Status != StatusFail {
		t.Fatalf("status = %q, want fail", r.Status)
	}
	if r.Step != "preview" {
		t.Errorf("step = %q, want preview", r.Step)
	}
	if r.Attrs["subscription_id"] != "sub_1" {
		t.Errorf("attrs from the error chain lost: %v", r.Attrs)
	}
	if r.Attrs["step"] != "outer" {
		t.Errorf("caller attr must win, got %q", r.Attrs["step"])
	}
	if r.Reason != Brief(inner) {
		t.Errorf("reason = %q, want %q", r.Reason, Brief(inner))
	}
	if r.Err == nil || !r.Failed() {
		t.Error("Fail must keep the error and report Failed()")
	}
}
