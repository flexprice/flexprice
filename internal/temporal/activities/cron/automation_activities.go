package cron

import (
	"context"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/ee/service"
)

// AutomationActivities delegates scoped orchestration to the shared engine.
type AutomationActivities struct{ engine service.AutomationService }

// NewAutomationActivities adapts the shared engine for Temporal.
func NewAutomationActivities(engine service.AutomationService) *AutomationActivities {
	return &AutomationActivities{engine: engine}
}

// ScanAutomationsActivity evaluates configured conditions and reconciles pending starts.
func (a *AutomationActivities) ScanAutomationsActivity(ctx context.Context, in automation.WorkflowInput) error {
	return a.engine.Scan(ctx, in)
}

// TickAutomationActivity executes or inspects the next due action.
func (a *AutomationActivities) TickAutomationActivity(ctx context.Context, in automation.WorkflowInput) (automation.TickResult, error) {
	return a.engine.Tick(ctx, in)
}
