package collections

import (
	"context"
	"sort"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/workflow"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
)

// recoveredWindow is how far back the recovered metric counts payments, and how long before a payment a step must
// have gone out for the Playbook to get credit.
const recoveredWindow = 30 * 24 * time.Hour

// withStats fills each Playbook's in-progress count and 30-day recovered amounts.
func (s *playbookService) withStats(ctx context.Context, items []*dto.PlaybookResponse) error {
	if len(items) == 0 {
		return nil
	}
	ids := lo.Map(items, func(p *dto.PlaybookResponse, _ int) string { return p.ID })

	running := types.NewWorkflowRunFilter()
	running.QueryFilter = types.NewNoLimitQueryFilter()
	running.WorkflowDefinitionIDs = ids
	running.RunStatus = []types.WorkflowRunStatus{types.WorkflowRunStatusRunning}
	inProgress, err := s.WorkflowRunRepo.CountByDefinition(ctx, running)
	if err != nil {
		return err
	}

	recovered, err := s.recovered(ctx, ids, clock.Now())
	if err != nil {
		return err
	}
	for _, p := range items {
		p.Stats = dto.PlaybookStats{
			InProgress:   inProgress[p.ID],
			Recovered30d: recovered[p.ID],
		}
		if p.Stats.Recovered30d == nil {
			p.Stats.Recovered30d = []dto.PlaybookRecoveredAmount{}
		}
	}
	return nil
}

// recovered sums, per Playbook and currency, what invoices paid in the last 30 days paid when the Playbook's run
// for them sent a step in the 30 days before the payment.
func (s *playbookService) recovered(ctx context.Context, ids []string, now time.Time) (map[string][]dto.PlaybookRecoveredAmount, error) {
	filter := types.NewWorkflowRunFilter()
	filter.QueryFilter = types.NewNoLimitQueryFilter()
	filter.WorkflowDefinitionIDs = ids
	filter.RunStatus = []types.WorkflowRunStatus{types.WorkflowRunStatusCompleted}
	filter.CompletedAfter = lo.ToPtr(now.Add(-recoveredWindow))
	runs, err := s.WorkflowRunRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	sums := map[string]map[string]decimal.Decimal{}
	for _, run := range runs {
		currency, amount, ok := recoveredByRun(run)
		if !ok {
			continue
		}
		if sums[run.WorkflowDefinitionID] == nil {
			sums[run.WorkflowDefinitionID] = map[string]decimal.Decimal{}
		}
		sums[run.WorkflowDefinitionID][currency] = sums[run.WorkflowDefinitionID][currency].Add(amount)
	}

	out := make(map[string][]dto.PlaybookRecoveredAmount, len(sums))
	for id, byCurrency := range sums {
		amounts := make([]dto.PlaybookRecoveredAmount, 0, len(byCurrency))
		for currency, amount := range byCurrency {
			amounts = append(amounts, dto.PlaybookRecoveredAmount{
				Currency: currency,
				Amount:   amount,
			})
		}
		sort.Slice(amounts, func(i, j int) bool { return amounts[i].Currency < amounts[j].Currency })
		out[id] = amounts
	}
	return out, nil
}

// recoveredByRun is what a completed run recovered: the amount paid when the invoice was paid and the run sent a
// step in the 30 days before.
func recoveredByRun(run *workflow.WorkflowRun) (string, decimal.Decimal, bool) {
	summary := run.Output[dunningRunOutputKey].Output
	if run.CompletedAt == nil || summary["outcome"] != string(playbook.OutcomePaid) {
		return "", decimal.Zero, false
	}
	currency, ok := summary["currency"].(string)
	if !ok || currency == "" {
		return "", decimal.Zero, false
	}

	paid, ok := summary["amount_paid"].(string)
	if !ok {
		return "", decimal.Zero, false
	}

	amount, err := decimal.NewFromString(paid)
	if err != nil || !amount.IsPositive() {
		return "", decimal.Zero, false
	}

	since := run.CompletedAt.Add(-recoveredWindow)
	for stepID, step := range run.Output {
		if stepID == dunningRunOutputKey {
			continue
		}
		status, ok := step.Output["status"].(string)
		if !ok || (status != string(models.DunningStepSent) && status != string(models.DunningStepApproved)) {
			continue
		}
		if at, ok := stepTime(step.Output["at"]); ok && !at.Before(since) {
			return currency, amount, true
		}
	}
	return "", decimal.Zero, false
}

// stepTime reads a step's time from its stored output, a time before it is stored and RFC 3339 text after.
func stepTime(v interface{}) (time.Time, bool) {
	switch at := v.(type) {
	case time.Time:
		return at, true
	case string:
		t, err := time.Parse(time.RFC3339Nano, at)
		return t, err == nil
	}
	return time.Time{}, false
}
