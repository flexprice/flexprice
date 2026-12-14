package repository

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/ent"
)

// A test may exercise the raw bulk write on purpose; CL004 leaves tests alone.
func TestRawBulkWriteIsAllowedInTests(t *testing.T) {
	client := &ent.Client{}
	if _, err := client.UpdateCustomers().Save(context.Background()); err != nil {
		t.Fatal(err)
	}
}
