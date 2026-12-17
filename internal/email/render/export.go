package render

import (
	"fmt"
	"time"
)

// ExportRun is the email sent when a scheduled export run finishes.
type ExportRun struct {
	Merchant     string
	ContactEmail string
	Name         string
	// State is completed, partial, delivered or failed.
	State       string
	WindowStart time.Time
	WindowEnd   time.Time
	// Rows is shown only when the file was delivered.
	Rows int
	// Summary covers multi-destination runs.
	Summary string
	ViewURL string
}

// Badge is the short status shown beside the export name.
func (v ExportRun) Badge() string {
	switch v.State {
	case "completed":
		return "Completed"
	case "partial":
		return "Partially delivered"
	case "delivered":
		return "Delivered"
	default:
		return "Failed"
	}
}

// Warning reports a run that needs attention.
func (v ExportRun) Warning() bool {
	return v.State == "partial"
}

// Delivered reports whether the file reached its destination.
func (v ExportRun) Delivered() bool {
	return v.State != "failed"
}

// Note explains a delivered file whose run status was not saved.
func (v ExportRun) Note() string {
	if v.State == "delivered" {
		return "The file was delivered, but the run status could not be saved."
	}
	return ""
}

// Window is the data range; whole-day windows show the last day included.
func (v ExportRun) Window() string {
	start, end := v.WindowStart.UTC(), v.WindowEnd.UTC()
	if start.Equal(start.Truncate(24*time.Hour)) && end.Equal(end.Truncate(24*time.Hour)) && end.After(start) {
		last := end.AddDate(0, 0, -1)
		if last.Equal(start) {
			return start.Format("Jan 2, 2006") + " (UTC)"
		}
		return fmt.Sprintf("%s – %s (UTC)", start.Format("Jan 2, 2006"), last.Format("Jan 2, 2006"))
	}
	const layout = "Jan 2, 2006 15:04"
	return fmt.Sprintf("%s – %s (UTC)", start.Format(layout), end.Format(layout))
}

var exportRunPage = newPage("export_run")

// ExportRunEmail renders the export run email.
func ExportRunEmail(v ExportRun) (Content, error) {
	subject := "Flexprice export " + v.State
	if v.Warning() {
		subject = "Flexprice export partially delivered"
	}
	return exportRunPage.render(subject, v)
}
