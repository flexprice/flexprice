package sample

import (
	"testing"
	"time"
)

// Tests truncate expected values to compare with stored rows; CL005 leaves them alone.
func TestTruncateInTestIsAllowed(t *testing.T) {
	want := time.Now().Truncate(time.Microsecond)
	if want.IsZero() {
		t.Fatal("zero")
	}
}
