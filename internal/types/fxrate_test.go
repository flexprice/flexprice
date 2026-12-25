package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFXRateWindowsOverlap(t *testing.T) {
	at := func(day int) *time.Time {
		v := time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC)
		return &v
	}
	cases := []struct {
		name                   string
		aFrom, aTo, bFrom, bTo *time.Time
		want                   bool
	}{
		{"both open", nil, nil, nil, nil, true},
		{"disjoint", at(1), at(5), at(6), at(9), false},
		{"touching end is exclusive", at(1), at(5), at(5), at(9), false},
		{"partial overlap", at(1), at(5), at(4), at(9), true},
		{"open start before closed", nil, at(3), at(3), nil, false},
		{"open start overlaps", nil, at(4), at(3), nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, FXRateWindowsOverlap(tc.aFrom, tc.aTo, tc.bFrom, tc.bTo))
			assert.Equal(t, tc.want, FXRateWindowsOverlap(tc.bFrom, tc.bTo, tc.aFrom, tc.aTo), "symmetric")
		})
	}
}
