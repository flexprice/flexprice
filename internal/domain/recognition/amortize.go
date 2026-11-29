package recognition

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/shopspring/decimal"
)

// Earned is the part of amount, spread over its service period [start, end), earned before asOf's local day.
func Earned(amount decimal.Decimal, start, end time.Time, recognition types.RecognitionMethod, amortization types.AmortizationMethod, asOf time.Time, loc *time.Location) decimal.Decimal {
	return newAmortizedAmount(amount, start, end, recognition, amortization, loc).earnedBefore(utils.LocalDay(asOf, loc))
}

type amortizedAmount struct {
	amount       decimal.Decimal
	term         DayRange
	amortization types.AmortizationMethod
	termWeight   decimal.Decimal
}

func newAmortizedAmount(amount decimal.Decimal, start, end time.Time, recognition types.RecognitionMethod, amortization types.AmortizationMethod, loc *time.Location) amortizedAmount {
	term := NewDayRange(utils.LocalDay(start, loc), utils.LocalDay(end, loc))

	if recognition == types.RecognitionMethodPointInTime || term.days() == 0 {
		term.end = term.start.AddDate(0, 0, 1)
	} else if amortization == types.AmortizationPeriodEven {
		term = wholeMonths(term)
	}

	a := amortizedAmount{amount: amount, term: term, amortization: amortization}
	a.termWeight = a.weightBefore(term.end)

	return a
}

func (a amortizedAmount) earnedBefore(day time.Time) decimal.Decimal {
	return a.amount.Mul(a.weightBefore(day)).Div(a.termWeight)
}

func (a amortizedAmount) weightBefore(day time.Time) decimal.Decimal {
	elapsed := a.term.overlap(DayRange{start: a.term.start, end: day})

	total := decimal.Zero
	for month := monthContaining(elapsed.start); month.start.Before(elapsed.end); month = month.next() {
		elapsedInMonth := decimal.NewFromInt(elapsed.overlap(month).days())

		switch a.amortization {
		case types.AmortizationDaily:
			total = total.Add(elapsedInMonth)
		case types.AmortizationPeriodEven:
			total = total.Add(elapsedInMonth.Div(decimal.NewFromInt(a.term.overlap(month).days())))
		default:
			total = total.Add(elapsedInMonth.Div(decimal.NewFromInt(month.days())))
		}
	}

	return total
}

// wholeMonths snaps a term to N whole calendar months from its start month (at least 1).
// A start on a month's last day is matched by an end on a month's last day.
func wholeMonths(term DayRange) DayRange {
	months := (term.end.Year()-term.start.Year())*12 + int(term.end.Month()-term.start.Month())
	startDay := term.start.Day()
	if term.start.AddDate(0, 0, 1).Day() == 1 {
		startDay = int(monthContaining(term.end).days())
	}
	if term.end.Day() > startDay {
		months++
	}
	start := monthContaining(term.start).start
	return DayRange{start: start, end: start.AddDate(0, max(months, 1), 0)}
}

// DayRange is the local days [start, end), each stamped as UTC midnight by utils.LocalDay.
type DayRange struct {
	start time.Time
	end   time.Time
}

func NewDayRange(start, end time.Time) DayRange {
	return DayRange{start: start, end: end}
}

func (r DayRange) Start() time.Time {
	return r.start
}

func (r DayRange) End() time.Time {
	return r.end
}

func (r DayRange) Contains(day time.Time) bool {
	return !day.Before(r.start) && day.Before(r.end)
}

func (r DayRange) days() int64 {
	if !r.end.After(r.start) {
		return 0
	}

	return int64(r.end.Sub(r.start).Hours() / 24)
}

func (r DayRange) overlap(other DayRange) DayRange {
	return DayRange{start: laterOf(r.start, other.start), end: earlierOf(r.end, other.end)}
}

func (r DayRange) next() DayRange {
	return DayRange{start: r.end, end: r.end.AddDate(0, 1, 0)}
}

func monthContaining(day time.Time) DayRange {
	start := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)

	return DayRange{start: start, end: start.AddDate(0, 1, 0)}
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}

func earlierOf(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}

	return b
}
