package types

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
)

func TestParseYYYYMMDDToDate(t *testing.T) {
	tests := []struct {
		name           string
		input          *int
		expectedYear   int
		expectedMonth  time.Month
		expectedDay    int
		expectedHour   int
		expectedMinute int
		expectedSecond int
		expectedNano   int
		expectedZone   string
	}{
		{
			name:           "Valid date - middle of month",
			input:          lo.ToPtr(20250715),
			expectedYear:   2025,
			expectedMonth:  time.July,
			expectedDay:    15,
			expectedHour:   0,
			expectedMinute: 0,
			expectedSecond: 0,
			expectedNano:   0,
			expectedZone:   "UTC",
		},
		{
			name:  "Nil input",
			input: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ParseYYYYMMDDToDate(tt.input)

			if tt.input == nil {
				assert.Nil(t, result)
				return
			}

			assert.NotNil(t, result)

			year, month, day := result.Date()
			hour, min, sec := result.Clock()
			zone, _ := result.Zone()

			assert.Equal(t, tt.expectedYear, year, "Year mismatch")
			assert.Equal(t, tt.expectedMonth, month, "Month mismatch")
			assert.Equal(t, tt.expectedDay, day, "Day mismatch")
			assert.Equal(t, tt.expectedHour, hour, "Hour mismatch")
			assert.Equal(t, tt.expectedMinute, min, "Minute mismatch")
			assert.Equal(t, tt.expectedSecond, sec, "Second mismatch")
			assert.Equal(t, tt.expectedNano, result.Nanosecond(), "Nanosecond mismatch")
			assert.Equal(t, tt.expectedZone, zone, "Timezone mismatch")
		})
	}
}

func TestEarliestOfAndLatestOf(t *testing.T) {
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		a, b         time.Time
		wantEarliest time.Time
		wantLatest   time.Time
	}{
		{"a before b", early, late, early, late},
		{"b before a", late, early, early, late},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EarliestOf(tt.a, tt.b); !got.Equal(tt.wantEarliest) {
				t.Errorf("EarliestOf(%v, %v) = %v, want %v", tt.a, tt.b, got, tt.wantEarliest)
			}
			if got := LatestOf(tt.a, tt.b); !got.Equal(tt.wantLatest) {
				t.Errorf("LatestOf(%v, %v) = %v, want %v", tt.a, tt.b, got, tt.wantLatest)
			}
		})
	}
}

func TestEarliestOfPtrAndLatestOfPtr(t *testing.T) {
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		a, b         *time.Time
		wantEarliest *time.Time
		wantLatest   *time.Time
	}{
		{"both set", &early, &late, &early, &late},
		{"a nil falls back to b", nil, &late, &late, &late},
		{"both nil", nil, nil, nil, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotEarliest := EarliestOfPtr(tt.a, tt.b)
			if (gotEarliest == nil) != (tt.wantEarliest == nil) {
				t.Fatalf("EarliestOfPtr nil-ness = %v, want %v", gotEarliest, tt.wantEarliest)
			}
			if gotEarliest != nil && !gotEarliest.Equal(*tt.wantEarliest) {
				t.Errorf("EarliestOfPtr = %v, want %v", gotEarliest, tt.wantEarliest)
			}

			gotLatest := LatestOfPtr(tt.a, tt.b)
			if (gotLatest == nil) != (tt.wantLatest == nil) {
				t.Fatalf("LatestOfPtr nil-ness = %v, want %v", gotLatest, tt.wantLatest)
			}
			if gotLatest != nil && !gotLatest.Equal(*tt.wantLatest) {
				t.Errorf("LatestOfPtr = %v, want %v", gotLatest, tt.wantLatest)
			}
		})
	}
}
