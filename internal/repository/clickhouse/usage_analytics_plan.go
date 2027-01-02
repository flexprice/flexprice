package clickhouse

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	"github.com/flexprice/flexprice/internal/types"
)

type usageRead struct {
	table  string
	slices []lineSlice
}

const dailyUsageTable = "analytics_rollup_daily"

// Each slice already has a single price and primary-count owner. A daily row
// is usable only when the whole local day also fits the requested calendar.
func (b *breakdownSQLBuilder) usageReads() []usageRead {
	slices := lineSlices(b.query, b.params.Lines)
	if b.params.Rollup == nil {
		return []usageRead{{table: "meter_usage", slices: slices}}
	}

	// Daily aggregates have already discarded event IDs. Only expanded rows can
	// apply FINAL to redeliveries, including those inside complete days.
	if b.query.Deduplicate {
		return []usageRead{{table: "meter_usage_expanded", slices: slices}}
	}

	daily := usageRead{table: dailyUsageTable}
	expanded := usageRead{table: "meter_usage_expanded"}
	month := false
	for _, k := range b.keys {
		if k.Kind == usageanalytics.KeyMonth {
			month = true
		}
	}

	for _, sl := range slices {
		zone := b.params.Rollup.Zones[sl.customer]
		b.splitDays(sl, zone, month, &daily, &expanded)
	}

	var reads []usageRead
	for _, read := range []usageRead{daily, expanded} {
		if len(read.slices) > 0 {
			reads = append(reads, read)
		}
	}
	return reads
}

func (b *breakdownSQLBuilder) splitDays(sl lineSlice, zone *time.Location, month bool, daily, expanded *usageRead) {
	start := time.Unix(sl.start, 0)
	end := time.Unix(sl.end, 0)
	var previous *usageRead
	for start.Before(end) {
		local := start.In(zone)
		midnight := usageanalytics.DateStart(local.Year(), local.Month(), local.Day(), zone)
		next := usageanalytics.DateStart(local.Year(), local.Month(), local.Day()+1, zone)
		until := next
		if end.Before(until) {
			until = end
		}

		dest := expanded
		if start.Equal(midnight) && until.Equal(next) && b.fitsWindow(start, until, month) {
			dest = daily
		}
		piece := sl
		piece.start, piece.end = start.Unix(), until.Unix()

		// Merge adjacent days only within this line slice. Preserve coincident lines.
		n := len(dest.slices)
		if previous == dest {
			dest.slices[n-1].end = piece.end
		} else {
			dest.slices = append(dest.slices, piece)
		}
		previous = dest
		start = until
	}
}

func (b *breakdownSQLBuilder) fitsWindow(start, end time.Time, month bool) bool {
	last := end.Add(-time.Second)
	same := func(size types.WindowSize) bool {
		return usageanalytics.WindowStart(start, size, b.query.Timezone).Equal(usageanalytics.WindowStart(last, size, b.query.Timezone))
	}
	return (!month || same(types.WindowSizeMonth)) && (b.query.WindowSize == "" || same(b.query.WindowSize))
}
