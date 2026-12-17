package render

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExportRunEmail(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	tests := []struct {
		name        string
		run         ExportRun
		subject     string
		contains    []string
		notContains []string
	}{
		{
			name:     "completed whole days",
			run:      ExportRun{Merchant: "Flexprice", Name: "Monthly <revenue>", State: "completed", WindowStart: day(11, 9), WindowEnd: day(12, 9), Rows: 4, ViewURL: "https://app/exports/st/runs/t"},
			subject:  "Flexprice export completed",
			contains: []string{"Completed", "Nov 9, 2026 – Dec 8, 2026 (UTC)", "Rows", ">4<", "Monthly &lt;revenue&gt;", `href="https://app/exports/st/runs/t"`},
		},
		{
			name:        "failed hides rows",
			run:         ExportRun{Merchant: "Flexprice", Name: "Daily", State: "failed", WindowStart: day(12, 8), WindowEnd: day(12, 9), ViewURL: "https://app/r"},
			subject:     "Flexprice export failed",
			contains:    []string{"Failed", "Dec 8, 2026 (UTC)"},
			notContains: []string{"Rows"},
		},
		{
			name:     "delivered partial hours",
			run:      ExportRun{Merchant: "Flexprice", Name: "Hourly", State: "delivered", WindowStart: day(12, 9).Add(3 * time.Hour), WindowEnd: day(12, 9).Add(4 * time.Hour), Rows: 2, ViewURL: "https://app/r"},
			subject:  "Flexprice export delivered",
			contains: []string{"Delivered", "Dec 9, 2026 03:00 – Dec 9, 2026 04:00 (UTC)", "could not be saved"},
		},
		{
			name:        "partial names failed targets",
			run:         ExportRun{Merchant: "Flexprice", Name: "Daily", State: "partial", WindowStart: day(12, 8), WindowEnd: day(12, 9), Rows: 3, Summary: "Delivered to 1 of 2 destinations. Failed: b/p", ViewURL: "https://app/r"},
			subject:     "Flexprice export partially delivered",
			contains:    []string{"Partially delivered", "background:#fff4e0", "Failed: b/p", ">3<"},
			notContains: []string{"background:#e8f7ef"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExportRunEmail(tc.run)
			require.NoError(t, err)
			require.Equal(t, tc.subject, got.Subject)
			for _, s := range tc.contains {
				require.Contains(t, got.HTML, s)
			}
			for _, s := range tc.notContains {
				require.NotContains(t, got.HTML, s)
				require.NotContains(t, got.Text, s)
			}
			require.Contains(t, got.Text, tc.run.ViewURL)
		})
	}
}
