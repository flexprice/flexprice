package scheduledtask

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// IsReportSource is true for report-backed exports.
func IsReportSource(entity types.ScheduledTaskEntityType) bool {
	return entity == types.ScheduledTaskEntityTypeReport || entity == types.ScheduledTaskEntityTypeAnalyticsView
}

// ValidateSourceConfig checks config fits entity.
func ValidateSourceConfig(entity types.ScheduledTaskEntityType, c *types.ExportSourceConfig) error {
	if !IsReportSource(entity) {
		if c != nil {
			return ierr.NewError("source_config not allowed").
				WithHint("source_config is only for report and analytics_view exports").
				Mark(ierr.ErrValidation)
		}
		return nil
	}
	if c == nil {
		return ierr.NewError("source_config is required").
			WithHint("Provide source_config for report and analytics_view exports").
			Mark(ierr.ErrValidation)
	}
	if entity == types.ScheduledTaskEntityTypeAnalyticsView {
		if c.ViewID == "" || c.ReportKey != "" || c.ReportParams != nil {
			return ierr.NewError("invalid source_config").
				WithHint("analytics_view exports require only view_id").
				Mark(ierr.ErrValidation)
		}
		return nil
	}
	if c.ReportKey == "" || c.ViewID != "" {
		return ierr.NewError("invalid source_config").
			WithHint("report exports require report_key and no view_id").
			Mark(ierr.ErrValidation)
	}
	if c.ReportParams == nil || c.ReportParams.Shape == "" {
		return ierr.NewError("report_params.shape is required").
			WithHint("Provide report_params with a shape").
			Mark(ierr.ErrValidation)
	}
	return nil
}
