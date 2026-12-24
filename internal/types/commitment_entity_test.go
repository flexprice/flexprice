package types

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestActiveWindows_Validate(t *testing.T) {
	window := func(sh, sm, eh, em int) ActiveWindow {
		return ActiveWindow{
			Start: Bucket{Hour: sh, Minute: sm},
			End:   Bucket{Hour: eh, Minute: em},
		}
	}

	tests := []struct {
		name    string
		windows ActiveWindows
		wantErr bool
	}{
		{"empty is all day", nil, false},
		{"single range", ActiveWindows{window(9, 0, 21, 0)}, false},
		{"midnight wrap", ActiveWindows{window(22, 0, 6, 0)}, false},
		{"whole day via end of day", ActiveWindows{window(0, 0, 24, 0)}, false},
		{"two disjoint ranges", ActiveWindows{window(9, 0, 12, 0), window(14, 0, 18, 0)}, false},
		{"negative hour", ActiveWindows{window(-1, 0, 9, 0)}, true},
		{"negative minute", ActiveWindows{window(0, -1, 9, 0)}, true},
		{"hour 25", ActiveWindows{window(25, 0, 10, 0)}, true},
		{"hour 24 with minutes", ActiveWindows{window(9, 0, 24, 30)}, true},
		{"minute 60", ActiveWindows{window(9, 60, 10, 0)}, true},
		{"start equals end", ActiveWindows{window(9, 0, 9, 0)}, true},
		{"end of day to midnight", ActiveWindows{window(24, 0, 0, 0)}, true},
		{"overlapping ranges", ActiveWindows{window(9, 0, 12, 0), window(11, 0, 13, 0)}, true},
		{"wrap overlaps morning range", ActiveWindows{window(22, 0, 6, 0), window(5, 0, 7, 0)}, true},
		{"whole day overlaps any range", ActiveWindows{window(0, 0, 24, 0), window(5, 0, 7, 0)}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.windows.Validate()
			if tc.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestActiveWindows_Contains(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 8, 25, h, m, 0, 0, time.UTC)
	}

	w := ActiveWindows{
		{
			Start: Bucket{Hour: 9},
			End:   Bucket{Hour: 21},
		},
	}
	require.True(t, w.Contains(at(9, 0)))
	require.True(t, w.Contains(at(20, 59)))
	require.False(t, w.Contains(at(21, 0)))
	require.False(t, w.Contains(at(8, 59)))
	require.True(t, ActiveWindows(nil).Contains(at(3, 0)))

	// Windows are UTC: 09:00 in Kolkata is 03:30 UTC.
	ist, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	require.False(t, w.Contains(time.Date(2026, 8, 25, 9, 0, 0, 0, ist)))

	wrap := ActiveWindows{
		{
			Start: Bucket{Hour: 22},
			End:   Bucket{Hour: 6},
		},
	}
	require.True(t, wrap.Contains(at(23, 30)))
	require.True(t, wrap.Contains(at(5, 59)))
	require.False(t, wrap.Contains(at(6, 0)))

	evening := ActiveWindows{
		{
			Start: Bucket{Hour: 18},
			End:   Bucket{Hour: 24},
		},
	}
	require.True(t, evening.Contains(at(23, 59)))
	require.False(t, evening.Contains(at(0, 0)))
}

func TestCommitmentEnums_Validate(t *testing.T) {
	require.NoError(t, CommitmentScopeGroup.Validate())
	require.Error(t, CommitmentScopeType("feature").Validate())
	require.NoError(t, CommitmentMeasurementWindow.Validate())
	require.Error(t, CommitmentMeasurement("term").Validate())
	require.NoError(t, CommitmentCollectionPerPeriod.Validate())
	require.Error(t, CommitmentCollectionMethod("x").Validate())
	require.NoError(t, CommitmentTerminationBillRemaining.Validate())
	require.Error(t, CommitmentEarlyTermination("refund").Validate())
}

func TestActiveWindows_CoveredMinutes(t *testing.T) {
	window := func(sh, sm, eh, em int) ActiveWindow {
		return ActiveWindow{
			Start: Bucket{Hour: sh, Minute: sm},
			End:   Bucket{Hour: eh, Minute: em},
		}
	}

	tests := []struct {
		name    string
		windows ActiveWindows
		want    int
	}{
		{"empty means full day", nil, 1440},
		{"8h daytime window", ActiveWindows{window(9, 0, 17, 0)}, 480},
		{"8h midnight wrap", ActiveWindows{window(22, 0, 6, 0)}, 480},
		{"full day explicit", ActiveWindows{window(0, 0, 24, 0)}, 1440},
		{"disjoint ranges", ActiveWindows{window(9, 0, 12, 0), window(14, 0, 18, 0)}, 420},
		{"half hour window", ActiveWindows{window(9, 0, 9, 30)}, 30},
		{"invalid entry skipped", ActiveWindows{window(9, 0, 9, 0), window(10, 0, 12, 0)}, 120},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.windows.CoveredMinutes())
		})
	}
}

func TestWindowSize_WindowsPerYear(t *testing.T) {
	eightHours := ActiveWindows{{Start: Bucket{Hour: 9}, End: Bucket{Hour: 17}}}
	midnightWrapEightHours := ActiveWindows{{Start: Bucket{Hour: 22}, End: Bucket{Hour: 6}}}

	tests := []struct {
		name   string
		size   WindowSize
		active ActiveWindows
		want   string
	}{
		{"hour 8h/day (ERD example)", WindowSizeHour, eightHours, "2920"},
		{"hour 8h/day midnight wrap", WindowSizeHour, midnightWrapEightHours, "2920"},
		{"hour all day", WindowSizeHour, nil, "8760"},
		{"minute all day", WindowSizeMinute, nil, "525600"},
		{"15min 8h/day", WindowSize15Min, eightHours, "11680"},
		{"30min 8h/day", WindowSize30Min, eightHours, "5840"},
		{"3hour all day", WindowSize3Hour, nil, "2920"},
		{"6hour all day", WindowSize6Hour, nil, "1460"},
		{"12hour all day", WindowSize12Hour, nil, "730"},
		{"day ignores active windows", WindowSizeDay, eightHours, "365"},
		{"week ignores active windows", WindowSizeWeek, eightHours, "52"},
		{"month ignores active windows", WindowSizeMonth, eightHours, "12"},
		{"empty returns zero", WindowSize(""), nil, "0"},
		{"unknown returns zero", WindowSize("QUARTER"), nil, "0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.size.WindowsPerYear(tc.active)
			require.True(t, got.Equal(decimal.RequireFromString(tc.want)), "got %s, want %s", got, tc.want)
		})
	}
}
