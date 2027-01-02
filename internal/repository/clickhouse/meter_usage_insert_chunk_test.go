package clickhouse

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBulkInsertMeterUsageEmptyIsNoop(t *testing.T) {
	r := &MeterUsageRepository{}
	require.NoError(t, r.BulkInsertMeterUsage(context.Background(), nil, 0))
	require.NoError(t, r.BulkInsertMeterUsage(context.Background(), nil, 5000))
}

func TestChunkMeterUsage(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rowsOnDays := func(days ...int) []*events.MeterUsage {
		records := make([]*events.MeterUsage, 0, len(days))
		for _, day := range days {
			records = append(records, &events.MeterUsage{Event: events.Event{Timestamp: base.AddDate(0, 0, day)}})
		}
		return records
	}

	tests := []struct {
		name     string
		records  []*events.MeterUsage
		maxRows  int
		maxDays  int
		wantLens []int
	}{
		{"same day splits on rows", rowsOnDays(0, 0, 0, 0, 0), 2, 50, []int{2, 2, 1}},
		{"new day past limit starts chunk", rowsOnDays(0, 1, 2, 0, 3), 100, 2, []int{2, 2, 1}},
		{"repeat day stays in chunk", rowsOnDays(0, 1, 0, 1, 0), 100, 2, []int{5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks := chunkMeterUsage(tt.records, tt.maxRows, tt.maxDays)

			lens := make([]int, 0, len(chunks))
			for _, chunk := range chunks {
				lens = append(lens, len(chunk))
			}
			assert.Equal(t, tt.wantLens, lens)
		})
	}
}
