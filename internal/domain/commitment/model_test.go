package commitment

import (
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestCommitment_IsActiveAt(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	termAt := start.AddDate(0, 6, 0)
	base := &Commitment{StartDate: start, EndDate: lo.ToPtr(end)}
	terminated := &Commitment{StartDate: start, EndDate: lo.ToPtr(end), TerminatedAt: &termAt}
	openEnded := &Commitment{StartDate: start}

	tests := []struct {
		name string
		c    *Commitment
		at   time.Time
		want bool
	}{
		{"open-ended decades on", openEnded, start.AddDate(50, 0, 0), true},
		{"before start", base, start.Add(-time.Nanosecond), false},
		{"at start", base, start, true},
		{"one instant before end", base, end.Add(-time.Nanosecond), true},
		{"at end", base, end, false},
		{"before terminated_at", terminated, termAt.Add(-time.Nanosecond), true},
		{"at terminated_at", terminated, termAt, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.c.IsActiveAt(tt.at))
		})
	}
}

func TestCommitment_EffectiveEnd(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	early := start.AddDate(0, 6, 0)
	late := end.AddDate(0, 1, 0)

	require.Equal(t, &end, (&Commitment{StartDate: start, EndDate: lo.ToPtr(end)}).EffectiveEnd())
	require.Equal(t, &early, (&Commitment{StartDate: start, EndDate: lo.ToPtr(end), TerminatedAt: &early}).EffectiveEnd())
	require.Equal(t, &end, (&Commitment{StartDate: start, EndDate: lo.ToPtr(end), TerminatedAt: &late}).EffectiveEnd())
	require.Nil(t, (&Commitment{StartDate: start}).EffectiveEnd())
	require.Equal(t, &early, (&Commitment{StartDate: start, TerminatedAt: &early}).EffectiveEnd())
}

func TestCommitment_Until(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	termAt := start.AddDate(0, 6, 0)
	base := &Commitment{StartDate: start, EndDate: lo.ToPtr(end)}

	tests := []struct {
		name    string
		c       *Commitment
		horizon time.Time
		want    time.Time
	}{
		{"horizon before end", base, termAt, termAt},
		{"horizon after end", base, end.AddDate(0, 1, 0), end},
		{"open-ended runs to horizon", &Commitment{StartDate: start}, end.AddDate(30, 0, 0), end.AddDate(30, 0, 0)},
		{"open-ended terminated", &Commitment{StartDate: start, TerminatedAt: &termAt}, end, termAt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.c.Until(tt.horizon))
		})
	}
}

func TestCommitment_OpenEnded(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)

	require.True(t, (&Commitment{StartDate: start}).OpenEnded())
	require.False(t, (&Commitment{StartDate: start, TerminatedAt: &end}).OpenEnded())
	require.False(t, (&Commitment{StartDate: start, EndDate: &end}).OpenEnded())
}

func TestCommitment_EndedBy(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	termAt := start.AddDate(0, 6, 0)
	beforeStart := start.AddDate(0, -1, 0)
	base := &Commitment{StartDate: start, EndDate: lo.ToPtr(end)}
	terminated := &Commitment{StartDate: start, EndDate: lo.ToPtr(end), TerminatedAt: &termAt}
	neverStarted := &Commitment{StartDate: start, EndDate: lo.ToPtr(end), TerminatedAt: &beforeStart}

	tests := []struct {
		name string
		c    *Commitment
		at   time.Time
		want bool
	}{
		{"before start", base, beforeStart, false},
		{"one instant before end", base, end.Add(-time.Nanosecond), false},
		{"at end", base, end, true},
		{"before terminated_at", terminated, termAt.Add(-time.Nanosecond), false},
		{"at terminated_at", terminated, termAt, true},
		{"terminated before start", neverStarted, beforeStart.Add(-time.Hour), true},
		{"open-ended decades on", &Commitment{StartDate: start}, start.AddDate(50, 0, 0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.c.EndedBy(tt.at))
		})
	}
}
