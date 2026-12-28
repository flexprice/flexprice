package types

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

func TestTimeOfDayBucket_ContainsTime(t *testing.T) {
	// Helper: build a time at a specific UTC hour/minute.
	at := func(hour, minute int) time.Time {
		return time.Date(2026, time.June, 2, hour, minute, 0, 0, time.UTC)
	}

	tests := []struct {
		name   string
		bucket TimeOfDayBucket
		t      time.Time
		want   bool
	}{
		// Normal range [09:00, 17:00)
		{
			name:   "09:00-17:00: contains 09:00 (inclusive start)",
			bucket: TimeOfDayBucket{Start: Bucket{9, 0}, End: Bucket{17, 0}},
			t:      at(9, 0),
			want:   true,
		},
		{
			name:   "09:00-17:00: excludes 17:00 (exclusive end)",
			bucket: TimeOfDayBucket{Start: Bucket{9, 0}, End: Bucket{17, 0}},
			t:      at(17, 0),
			want:   false,
		},
		{
			name:   "09:00-17:00: excludes 08:59",
			bucket: TimeOfDayBucket{Start: Bucket{9, 0}, End: Bucket{17, 0}},
			t:      at(8, 59),
			want:   false,
		},
		{
			name:   "00:00-24:00: contains 23:59",
			bucket: TimeOfDayBucket{Start: Bucket{0, 0}, End: Bucket{24, 0}},
			t:      at(23, 59),
			want:   true,
		},
		// Midnight-wrapping range [22:00, 06:00) covers 22:00..23:59 and 00:00..05:59
		{
			name:   "22:00-06:00: contains 22:00 (inclusive start)",
			bucket: TimeOfDayBucket{Start: Bucket{22, 0}, End: Bucket{6, 0}},
			t:      at(22, 0),
			want:   true,
		},
		{
			name:   "22:00-06:00: contains 05:59",
			bucket: TimeOfDayBucket{Start: Bucket{22, 0}, End: Bucket{6, 0}},
			t:      at(5, 59),
			want:   true,
		},
		{
			name:   "22:00-06:00: excludes 06:00 (exclusive end)",
			bucket: TimeOfDayBucket{Start: Bucket{22, 0}, End: Bucket{6, 0}},
			t:      at(6, 0),
			want:   false,
		},
		{
			name:   "22:00-06:00: excludes 12:00",
			bucket: TimeOfDayBucket{Start: Bucket{22, 0}, End: Bucket{6, 0}},
			t:      at(12, 0),
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.bucket.ContainsTime(tt.t))
		})
	}
}

// ContainsTime must use the UTC hour/minute even when the input time is in a
// different zone. A 13:00 local time in IST is 07:30 UTC, which falls outside
// the [09:00, 17:00) UTC window.
func TestTimeOfDayBucket_ContainsTime_UsesUTC(t *testing.T) {
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Skip("Asia/Kolkata zone unavailable in test env")
	}

	bucket := TimeOfDayBucket{Start: Bucket{9, 0}, End: Bucket{17, 0}}

	// 13:00 IST == 07:30 UTC → outside [09:00, 17:00) UTC
	localAfternoon := time.Date(2026, time.June, 2, 13, 0, 0, 0, ist)
	assert.False(t, bucket.ContainsTime(localAfternoon),
		"13:00 IST is 07:30 UTC and should fall outside [09:00, 17:00) UTC")

	// 15:00 IST == 09:30 UTC → inside [09:00, 17:00) UTC
	localBusinessHours := time.Date(2026, time.June, 2, 15, 0, 0, 0, ist)
	assert.True(t, bucket.ContainsTime(localBusinessHours),
		"15:00 IST is 09:30 UTC and should fall inside [09:00, 17:00) UTC")
}

func TestTimeOfDayBuckets_ContainsTime(t *testing.T) {
	at := func(hour, minute int) time.Time {
		return time.Date(2026, time.June, 2, hour, minute, 0, 0, time.UTC)
	}

	// Two-window setup: business hours and late evening.
	buckets := TimeOfDayBuckets{
		{Start: Bucket{9, 0}, End: Bucket{17, 0}},
		{Start: Bucket{20, 0}, End: Bucket{22, 0}},
	}

	tests := []struct {
		name string
		t    time.Time
		want bool
	}{
		{"inside second bucket", at(21, 0), true},
		{"between buckets", at(18, 0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, buckets.ContainsTime(tt.t))
		})
	}
}

func TestTimeOfDayBucket_Validate(t *testing.T) {
	overageOK := decimal.NewFromFloat(1.5)
	one := decimal.NewFromInt(1)
	negOne := decimal.NewFromInt(-1)
	tests := []struct {
		name    string
		bucket  TimeOfDayBucket
		wantErr bool
		errSub  string
	}{
		{
			name: "valid amount commitment",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentType: COMMITMENT_TYPE_AMOUNT, CommitmentValue: decimal.NewFromInt(100),
				OverageFactor: &overageOK,
			},
			wantErr: false,
		},
		{
			name: "start equals end",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{9, 0},
				CommitmentType: COMMITMENT_TYPE_AMOUNT, CommitmentValue: decimal.NewFromInt(1),
				OverageFactor: &overageOK,
			},
			wantErr: true, errSub: "start must differ from end",
		},
		{
			name: "invalid commitment type",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentType: CommitmentType("bogus"), CommitmentValue: decimal.NewFromInt(1),
				OverageFactor: &overageOK,
			},
			wantErr: true, errSub: "commitment_type",
		},
		{
			name: "missing commitment type (filter-only bucket rejected)",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentValue: decimal.NewFromInt(1),
				OverageFactor:   &overageOK,
			},
			wantErr: true, errSub: "commitment_type is required",
		},
		{
			name: "zero commitment value",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentType: COMMITMENT_TYPE_AMOUNT, CommitmentValue: decimal.Zero,
				OverageFactor: &overageOK,
			},
			wantErr: true, errSub: "commitment_value must be > 0",
		},
		{
			name: "missing overage factor",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentType: COMMITMENT_TYPE_AMOUNT, CommitmentValue: decimal.NewFromInt(1),
			},
			wantErr: true, errSub: "overage_factor is required",
		},
		{
			// Exactly 1.0 is valid: overage bills at base rate (no premium).
			name: "overage factor equals 1.0 accepted",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentType: COMMITMENT_TYPE_AMOUNT, CommitmentValue: decimal.NewFromInt(1),
				OverageFactor: &one,
			},
			wantErr: false,
		},
		{
			name: "negative overage factor",
			bucket: TimeOfDayBucket{
				Start: Bucket{9, 0}, End: Bucket{10, 0},
				CommitmentType: COMMITMENT_TYPE_AMOUNT, CommitmentValue: decimal.NewFromInt(1),
				OverageFactor: &negOne,
			},
			wantErr: true, errSub: "overage_factor",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.bucket.Validate()
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errSub)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
