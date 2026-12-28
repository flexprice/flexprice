package types

import (
	"context"
	"testing"
)

func TestWriterPinning_DefaultUnpinned(t *testing.T) {
	ctx := context.Background()

	// Without a pin installed, nothing is pinned and PinWriter is a no-op
	if IsWriterPinned(ctx) {
		t.Fatal("expected unpinned context without pin holder")
	}
	PinWriter(ctx) // must not panic
	if IsWriterPinned(ctx) {
		t.Fatal("PinWriter without a pin holder must be a no-op")
	}
}

func TestWriterPinning_IdempotentInstall(t *testing.T) {
	root := WithWriterPinning(context.Background())
	// Re-installing on a context that already has a pin must reuse the holder,
	// so a pin set through the re-installed context is visible on the original.
	reinstalled := WithWriterPinning(SetTenantID(root, "tenant-1"))
	PinWriter(reinstalled)
	if !IsWriterPinned(root) {
		t.Fatal("expected re-install to reuse the existing pin holder")
	}
}
