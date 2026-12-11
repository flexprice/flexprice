package types_test

import (
	"math"
	"testing"

	"github.com/flexprice/flexprice/internal/types"
)

func TestNewListResponsePaginationOffset(t *testing.T) {
	items := []string{"a", "b"}

	resp := types.NewListResponse(items, 10, 2, 4)

	if resp.Pagination.Total != 10 {
		t.Fatalf("expected total 10, got %d", resp.Pagination.Total)
	}
	if resp.Pagination.Limit != 2 {
		t.Fatalf("expected limit 2, got %d", resp.Pagination.Limit)
	}
	// Pagination offset reports the next page's offset (offset + limit),
	// matching NewPaginationResponse, which every other list endpoint uses.
	if resp.Pagination.Offset != 6 {
		t.Fatalf("expected next-page offset 6, got %d", resp.Pagination.Offset)
	}
	if want := types.NewPaginationResponse(10, 2, 4); resp.Pagination != want {
		t.Fatalf("expected pagination %+v to match NewPaginationResponse %+v", resp.Pagination, want)
	}
}

func TestNewPaginationResponseOffsetOverflowSaturates(t *testing.T) {
	resp := types.NewPaginationResponse(10, 2, math.MaxInt)

	if resp.Offset != math.MaxInt {
		t.Fatalf("expected saturated offset %d, got %d", math.MaxInt, resp.Offset)
	}
}
