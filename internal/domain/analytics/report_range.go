package analytics

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// Worst-case span per preset.
var reportPresetDays = map[string]int{
	"last_7_days":  7,
	"last_30_days": 30,
	"last_90_days": 90,
	"this_month":   31,
	"last_month":   31,
	"this_quarter": 92,
	"this_year":    366,
}

// ReportRangeMaxDays is the preset's worst-case span.
func ReportRangeMaxDays(rng string) (int, error) {
	if d, ok := reportPresetDays[rng]; ok {
		return d, nil
	}
	if from, to, ok := strings.Cut(rng, rangeSeparator); ok {
		f, ferr := time.Parse(time.DateOnly, from)
		t, terr := time.Parse(time.DateOnly, to)
		if ferr == nil && terr == nil && t.After(f) {
			return int(t.Sub(f).Hours() / 24), nil
		}
	}
	return 0, ierr.NewErrorf("unsupported range %q", rng).
		WithHint("range must be last_7_days, last_30_days, last_90_days, this_month, last_month, this_quarter, this_year or YYYY-MM-DD..YYYY-MM-DD").
		Mark(ierr.ErrValidation)
}

// CheckRangeDays rejects spans over maxDays.
func CheckRangeDays(maxDays, days int) error {
	if maxDays <= 0 || days <= maxDays {
		return nil
	}
	return ierr.NewErrorf("range exceeds %d days for this report", maxDays).
		WithHintf("Choose a range of %d days or less", maxDays).
		Mark(ierr.ErrValidation)
}

// CheckReportRange applies the report's day limit.
func CheckReportRange(key string, days int) error {
	entry, ok := LookupReport(key)
	if !ok {
		return nil
	}
	return CheckRangeDays(entry.MaxRangeDays, days)
}

// ReportGrain defaults to the report's first grain.
func ReportGrain(key string, grain types.Grain) types.Grain {
	if grain != "" {
		return grain
	}
	if entry, ok := LookupReport(key); ok && len(entry.Grains) > 0 {
		return entry.Grains[0]
	}
	return ""
}
