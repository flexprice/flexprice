package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTimeOfDayBuckets_ValidateNoOverlap(t *testing.T) {
	tests := []struct {
		name    string
		buckets TimeOfDayBuckets
		wantErr bool
		errSub  string
	}{
		{
			name: "adjacent allowed (half-open)",
			buckets: TimeOfDayBuckets{
				{Start: Bucket{9, 0}, End: Bucket{12, 0}},
				{Start: Bucket{12, 0}, End: Bucket{17, 0}},
			},
		},
		{
			name: "midnight-wrap and morning overlap",
			buckets: TimeOfDayBuckets{
				{Start: Bucket{22, 0}, End: Bucket{6, 0}},
				{Start: Bucket{4, 0}, End: Bucket{8, 0}},
			},
			wantErr: true, errSub: "overlap",
		},
		{
			name: "midnight-wrap with non-overlapping morning",
			buckets: TimeOfDayBuckets{
				{Start: Bucket{22, 0}, End: Bucket{6, 0}},
				{Start: Bucket{7, 0}, End: Bucket{20, 0}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.buckets.ValidateNoOverlap()
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errSub)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestTimeOfDayBuckets_ValidateWindowAlignment(t *testing.T) {
	tests := []struct {
		name      string
		buckets   TimeOfDayBuckets
		windowMin int
		wantErr   bool
		errSub    string
	}{
		{
			name:      "1h window, hour-aligned 1h bucket",
			buckets:   TimeOfDayBuckets{{Start: Bucket{9, 0}, End: Bucket{10, 0}}},
			windowMin: 60,
		},
		{
			name:      "1h window, fractional duration",
			buckets:   TimeOfDayBuckets{{Start: Bucket{9, 0}, End: Bucket{9, 30}}},
			windowMin: 60,
			wantErr:   true, errSub: "multiple",
		},
		{
			name:      "day window, whole-day bucket accepted",
			buckets:   TimeOfDayBuckets{{Start: Bucket{0, 0}, End: Bucket{24, 0}}},
			windowMin: 1440,
		},
		{
			name:      "window > 1 day rejected",
			buckets:   TimeOfDayBuckets{{Start: Bucket{0, 0}, End: Bucket{24, 0}}},
			windowMin: 10080,
			wantErr:   true, errSub: "1 day",
		},
		{
			name:      "1h window, misaligned start",
			buckets:   TimeOfDayBuckets{{Start: Bucket{9, 30}, End: Bucket{10, 30}}},
			windowMin: 60,
			wantErr:   true, errSub: "alignment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.buckets.ValidateWindowAlignment(tt.windowMin)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errSub)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
