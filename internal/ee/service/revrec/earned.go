package revrec

import (
	"context"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	domainPOB "github.com/flexprice/flexprice/internal/domain/pob"
	domainRevrec "github.com/flexprice/flexprice/internal/domain/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pobRepo "github.com/flexprice/flexprice/internal/repository/pob"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// earnedToDate earns every POB of the contract for each asOf, keyed by POB ID: a straight-line or point-in-time POB its
// allocation over its service dates, an as-consumed POB what its invoices bill, both less credit notes.
func (r *contractRecognizer) earnedToDate(ctx context.Context, req dto.EarnedToDateRequest) ([]map[string]decimal.Decimal, error) {
	pobs, err := r.pobService.List(ctx, &pobRepo.Filter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		ContractIDs: []string{req.ContractID},
	})
	if err != nil {
		return nil, err
	}

	earned := make([]map[string]decimal.Decimal, len(req.AsOfs))
	for i := range earned {
		earned[i] = lo.SliceToMap(pobs, func(p *domainPOB.PerformanceObligation) (string, decimal.Decimal) { return p.ID(), decimal.Zero })
	}
	if len(pobs) == 0 || len(req.AsOfs) == 0 {
		return earned, nil
	}

	// The contract's months are its first subscription's local months; an invoice's lines earn by its own timezone's days.
	sources, err := r.contractRepo.ListAssociations(ctx, req.ContractID)
	if err != nil {
		return nil, err
	}
	loc := time.UTC
	for _, source := range sources {
		if source.EntityType() != types.RevRecEntityTypeSubscription {
			continue
		}
		sub, err := r.timezones.subRepo.Get(ctx, source.EntityID())
		// An archived subscription is not found, and billing leaves its invoices out.
		if ierr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		loc = types.LoadTimezone(sub.Timezone)
		break
	}

	invoices, creditNotes, err := r.billing.RevenueDocuments(ctx, domainJournal.Scope{ContractID: req.ContractID})
	if err != nil {
		return nil, err
	}

	allocated, billed := lo.FilterReject(pobs, func(p *domainPOB.PerformanceObligation, _ int) bool {
		return p.RecognitionMethod() != types.RecognitionMethodAsConsumed
	})
	// A credit note for a billing error, a duplicate or fraud corrects the bill, so a fixed charge keeps its revenue.
	lowersRevenue := lo.Reject(creditNotes, func(cn domainAccounting.CreditNote, _ int) bool { return cn.Reason.CorrectsBill() })

	for i, asOf := range req.AsOfs {
		for _, p := range allocated {
			end := lo.FromPtrOr(p.ServiceEnd(), p.ServiceStart())
			earned[i][p.ID()] = domainRevrec.Earned(p.AllocatedAmount(), p.ServiceStart(), end, p.RecognitionMethod(), p.AmortizationMethod(), asOf, loc)
		}
		for pobID, amount := range usageEarned(billed, invoices, asOf) {
			earned[i][pobID] = amount
		}

		asOfDay := utils.LocalDay(asOf, loc)
		subtractCredits(earned[i], billed, creditNotes, asOfDay, req.Today)
		subtractCredits(earned[i], allocated, lowersRevenue, asOfDay, req.Today)
	}
	return earned, nil
}

// usageEarned is what each as-consumed POB earned before asOf's local day: each invoice line earns over the days it
// covers, and a voided invoice earns nothing.
// e.g. a $90 April line and a −$30 and a +$40 proration line over [Apr 21, May 1): by May 1 → 100.
func usageEarned(pobs []*domainPOB.PerformanceObligation, invoices []domainAccounting.Invoice, asOf time.Time) map[string]decimal.Decimal {
	methodByPOB := map[string]types.RecognitionMethod{}
	for _, p := range pobs {
		methodByPOB[p.ID()] = p.RecognitionMethod()
	}

	earned := map[string]decimal.Decimal{}
	for _, inv := range invoices {
		if !inv.VoidedOn.IsZero() {
			continue
		}
		for _, line := range inv.EarnedOverTimeLines {
			method, found := methodByPOB[line.POBID]
			if !found {
				continue
			}
			amount := domainRevrec.Earned(line.Amount, line.PeriodStart, line.PeriodEnd, method, types.AmortizationDaily, asOf, inv.Timezone)
			earned[line.POBID] = earned[line.POBID].Add(amount)
		}
	}
	return earned
}

// e.g. 120 a year with 50 credited has earned 11.67 by end of February, not 20; an as-consumed POB loses the 50 itself.
func subtractCredits(earned map[string]decimal.Decimal, pobs []*domainPOB.PerformanceObligation, creditNotes []domainAccounting.CreditNote, asOfDay, today time.Time) {
	// A credit note of the asOf day counts only in today's preview. e.g. one posted on the 1st belongs to the new month.
	countsAsOfDay := asOfDay.Equal(today) && asOfDay.Day() != 1
	counts := func(day time.Time) bool {
		return day.Before(asOfDay) || (day.Equal(asOfDay) && countsAsOfDay)
	}

	// Each POB's credits are netted first and floored once, so a void and its credit note cancel in any order.
	credited := map[string]decimal.Decimal{}
	for _, cn := range creditNotes {
		for _, line := range cn.EarnedOverTimeLines {
			if line.Amount.IsZero() {
				continue
			}
			if counts(cn.FinalizedOn) {
				credited[line.POBID] = credited[line.POBID].Sub(line.Amount)
			}
			if !cn.VoidedOn.IsZero() && counts(cn.VoidedOn) {
				credited[line.POBID] = credited[line.POBID].Add(line.Amount)
			}
		}
	}

	for _, p := range pobs {
		net, isCredited := credited[p.ID()]
		switch {
		case !isCredited:
		case p.RecognitionMethod() == types.RecognitionMethodAsConsumed:
			earned[p.ID()] = decimal.Max(earned[p.ID()].Add(net), decimal.Zero)
		case p.AllocatedAmount().IsPositive():
			left := decimal.Max(p.AllocatedAmount().Add(net), decimal.Zero)
			earned[p.ID()] = earned[p.ID()].Mul(left).Div(p.AllocatedAmount())
		}
	}
}
