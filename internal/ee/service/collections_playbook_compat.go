package service

import (
	"context"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"strconv"
	"strings"
	"time"
)

// RunPlaybooks rejects the retired scheduler rather than running a second engine.
func (s *playbookService) RunPlaybooks(context.Context) error {
	return ierr.NewError("legacy playbook execution is retired; use central automations").Mark(ierr.ErrInvalidOperation)
}

// advanceLegacyRun updates compatibility metadata; it never dispatches an action.
func (s *playbookService) advanceLegacyRun(ctx context.Context, run *collections.PlaybookRun) error {
	steps, err := s.PlaybookRunRepo.ListStepRuns(ctx, []string{run.ID})
	if err != nil {
		return err
	}
	cur, err := s.PlaybookRunRepo.GetRun(ctx, run.ID)
	if err != nil {
		return err
	}
	if !cur.IsLive() {
		return nil
	}
	next := *cur
	if step := collections.NextStepByRun(steps)[run.ID]; step != nil {
		if next.NextStepAt != nil && next.NextStepAt.Equal(step.DueAt) {
			return nil
		}
		next.NextStepAt = lo.ToPtr(step.DueAt)
	} else {
		now := clock.Now()
		if failed := collections.NextVisibleStepByRun(steps)[run.ID]; failed != nil {
			next.NextStepAt = nil
		} else {
			next.State, next.NextStepAt, next.EndedAt = types.PlaybookRunCompleted, nil, &now
		}
	}
	err = s.PlaybookRunRepo.UpdateRun(ctx, &next)
	if ierr.IsVersionConflict(err) {
		return nil
	}
	return err
}

// RunEnvironment preserves the legacy service contract without executing legacy rules.
func (s *playbookService) RunEnvironment(context.Context) (*dto.RunPlaybooksResponse, error) {
	return nil, ierr.NewError("legacy playbook execution is retired; use central automations").Mark(ierr.ErrInvalidOperation)
}

func (s *playbookService) emailGuardrail(ctx context.Context, p *collections.Playbook, run *collections.PlaybookRun, now time.Time) (time.Time, bool, error) {
	today := types.PlaybooksConfigFromContext(ctx).Day(now)
	if p.SkipWeekends {
		switch today.Weekday() {
		case time.Saturday:
			return types.PlaybooksConfigFromContext(ctx).DueAt(now, 2), false, nil
		case time.Sunday:
			return types.PlaybooksConfigFromContext(ctx).DueAt(now, 1), false, nil
		}
	}
	if p.MinGapDays > 0 {
		last, err := s.PlaybookRunRepo.LastCustomerEmailAt(ctx, run.CustomerID)
		if err != nil {
			return time.Time{}, false, err
		}
		if last != nil {
			earliest := types.PlaybooksConfigFromContext(ctx).Day(*last).AddDate(0, 0, p.MinGapDays)
			if today.Before(earliest) {
				return types.PlaybooksConfigFromContext(ctx).DueAt(earliest, 0), false, nil
			}
		}
	}
	return today, true, nil
}

func (s *playbookService) playbookVariables(ctx context.Context, inv *invoice.Invoice, c *customer.Customer, now time.Time) map[string]string {
	days := 0
	if inv.DueDate != nil {
		days = max(0, types.PlaybooksConfigFromContext(ctx).DaysBetween(*inv.DueDate, now))
	}
	due := ""
	if inv.DueDate != nil {
		due = inv.DueDate.In(types.PlaybooksConfigFromContext(ctx).Location()).Format("Jan 2, 2006")
	}
	link := ""
	if urls, err := NewHostedInvoiceTokenService(s.ServiceParams).HostedInvoiceURLs(ctx, []*invoice.Invoice{inv}); err != nil {
		// The email layout still links the invoice; only the inline link is left out.
		s.Logger.Info(ctx, "playbook: no hosted invoice link", "invoice_id", inv.ID, "reason", err.Error())
	} else {
		link = urls[inv.ID]
	}
	name := ""
	if c != nil {
		name = strings.TrimSpace(c.Name)
	}
	return map[string]string{
		types.PlaybookVarCustomer:    name,
		types.PlaybookVarInvoice:     lo.CoalesceOrEmpty(lo.FromPtr(inv.InvoiceNumber), inv.ID),
		types.PlaybookVarAmount:      reminderMoney(inv.AmountRemaining, inv.Currency),
		types.PlaybookVarDueDate:     due,
		types.PlaybookVarDaysOverdue: strconv.Itoa(days),
		types.PlaybookVarPayLink:     link,
	}
}

func fillPlaybookText(text string, vars map[string]string) string {
	pairs := make([]string, 0, len(vars)*2)
	for _, token := range types.PlaybookVariables {
		pairs = append(pairs, token, vars[token])
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

func (s *playbookService) takenByHigher(ctx context.Context, candidates []collections.PlaybookCandidate, higher []*collections.Playbook, now time.Time) (map[string]bool, error) {
	taken := map[string]bool{}
	if len(candidates) == 0 {
		return taken, nil
	}
	ids := lo.Map(candidates, func(c collections.PlaybookCandidate, _ int) string { return c.InvoiceID })
	for _, p := range higher {
		matches, err := s.PlaybookRunRepo.ListCandidates(ctx, p, now, len(ids), collections.PlaybookCandidateFilter{InvoiceIDs: ids})
		if err != nil {
			return nil, err
		}
		for _, c := range matches {
			taken[c.InvoiceID] = true
		}
	}
	return taken, nil
}
