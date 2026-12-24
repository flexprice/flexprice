package types

import (
	"fmt"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

type CommitmentScopeType string

const (
	CommitmentScopeSubscription CommitmentScopeType = "subscription"
	CommitmentScopeGroup        CommitmentScopeType = "group"
	CommitmentScopeMeter        CommitmentScopeType = "meter"
	CommitmentScopePrice        CommitmentScopeType = "price"
)

func (s CommitmentScopeType) Validate() error {
	return validateEnum("scope_entity_type", s, []CommitmentScopeType{
		CommitmentScopeSubscription,
		CommitmentScopeGroup,
		CommitmentScopeMeter,
		CommitmentScopePrice,
	})
}

type CommitmentMeasurement string

const (
	CommitmentMeasurementBillingPeriod CommitmentMeasurement = "billing_period"
	CommitmentMeasurementWindow        CommitmentMeasurement = "window"
)

func (m CommitmentMeasurement) Validate() error {
	return validateEnum("measurement", m, []CommitmentMeasurement{
		CommitmentMeasurementBillingPeriod,
		CommitmentMeasurementWindow,
	})
}

type CommitmentCollectionMethod string

const (
	CommitmentCollectionPerPeriod    CommitmentCollectionMethod = "per_period"
	CommitmentCollectionBillingTerms CommitmentCollectionMethod = "billing_terms"
)

func (c CommitmentCollectionMethod) Validate() error {
	return validateEnum("collection_method", c, []CommitmentCollectionMethod{
		CommitmentCollectionPerPeriod,
		CommitmentCollectionBillingTerms,
	})
}

type CommitmentEarlyTermination string

const (
	CommitmentTerminationForfeit       CommitmentEarlyTermination = "forfeit"
	CommitmentTerminationCreditNote    CommitmentEarlyTermination = "credit_note"
	CommitmentTerminationBillRemaining CommitmentEarlyTermination = "bill_remaining"
)

func (e CommitmentEarlyTermination) Validate() error {
	return validateEnum("on_early_termination", e, []CommitmentEarlyTermination{
		CommitmentTerminationForfeit,
		CommitmentTerminationCreditNote,
		CommitmentTerminationBillRemaining,
	})
}

type CommitmentStatus string

const (
	CommitmentStatusActive     CommitmentStatus = "active"
	CommitmentStatusEnded      CommitmentStatus = "ended"
	CommitmentStatusTerminated CommitmentStatus = "terminated"
)

func (s CommitmentStatus) Validate() error {
	return validateEnum("commitment_status", s, []CommitmentStatus{
		CommitmentStatusActive,
		CommitmentStatusEnded,
		CommitmentStatusTerminated,
	})
}

// CommitmentRate names a commitment's rate price: the committed rate or the overage rate.
type CommitmentRate string

const (
	CommitmentRateCommitted CommitmentRate = "committed"
	CommitmentRateOverage   CommitmentRate = "overage"
)

// CommitmentLineKind tags invoice lines produced for a commitment.
type CommitmentLineKind string

const (
	CommitmentLineUtilized        CommitmentLineKind = "utilized"
	CommitmentLineOverage         CommitmentLineKind = "overage"
	CommitmentLineTrueUp          CommitmentLineKind = "true_up"
	CommitmentLineInstalment      CommitmentLineKind = "instalment"
	CommitmentLineSettlement      CommitmentLineKind = "settlement"
	CommitmentLineCancellationFee CommitmentLineKind = "cancellation_fee"

	// CommitmentLinePlain is usage no commitment covers; its rows carry no commitment metadata.
	CommitmentLinePlain CommitmentLineKind = ""
)

func validateEnum[T ~string](field string, v T, allowed []T) error {
	if v == "" || lo.Contains(allowed, v) {
		return nil
	}

	return ierr.NewErrorf("invalid %s %q", field, v).
		WithHintf("%s must be one of %v", field, allowed).
		Mark(ierr.ErrValidation)
}

const minutesPerDay = 24 * 60

// ActiveWindow is a half-open [Start, End) time-of-day range; End before Start wraps past midnight.
type ActiveWindow struct {
	Start Bucket `json:"start"`
	End   Bucket `json:"end"`
}

type ActiveWindows []ActiveWindow

func (w ActiveWindow) Validate() error {
	if err := w.Start.Validate(); err != nil {
		return err
	}

	if err := w.End.Validate(); err != nil {
		return err
	}

	if w.Start.MinuteOfDay() == w.End.MinuteOfDay() {
		return fmt.Errorf("window start equals end")
	}

	if start, end := w.span(); start == end {
		return fmt.Errorf("window from 24:00 to 00:00 is empty")
	}

	return nil
}

// span returns the window as [start, end) minutes with end > start, extended past 1440 when it wraps.
func (w ActiveWindow) span() (int, int) {
	start := w.Start.MinuteOfDay()
	end := w.End.MinuteOfDay()
	if end <= start {
		end += minutesPerDay
	}

	return start, end
}

func (ws ActiveWindows) Validate() error {
	covered := make([]bool, minutesPerDay)
	for _, w := range ws {
		if err := w.Validate(); err != nil {
			return ierr.WithError(err).
				WithHint("Each time window needs a valid start and end, with start different from end").
				Mark(ierr.ErrValidation)
		}

		start, end := w.span()
		for m := start; m < end; m++ {
			slot := m % minutesPerDay
			if covered[slot] {
				return ierr.NewError("time windows overlap").
					WithHint("Time windows must not overlap").
					Mark(ierr.ErrValidation)
			}

			covered[slot] = true
		}
	}

	return nil
}

// Contains reports whether t, read in UTC, falls in any window. Empty windows mean all day.
func (ws ActiveWindows) Contains(t time.Time) bool {
	return ws.ContainsIn(t, time.UTC)
}

// ContainsIn is Contains with t read in location.
func (ws ActiveWindows) ContainsIn(t time.Time, location *time.Location) bool {
	if len(ws) == 0 {
		return true
	}

	local := t.In(location)
	cur := Bucket{Hour: local.Hour(), Minute: local.Minute()}.MinuteOfDay()
	for _, w := range ws {
		if w.Validate() != nil {
			continue
		}

		start, end := w.span()
		if (cur >= start && cur < end) || (cur+minutesPerDay >= start && cur+minutesPerDay < end) {
			return true
		}
	}

	return false
}

// CoveredMinutes returns the total active minutes per day across all windows (1440 when empty).
// e.g. 09:00–17:00 → 480; 22:00–06:00 → 480; empty → 1440.
func (ws ActiveWindows) CoveredMinutes() int {
	if len(ws) == 0 {
		return minutesPerDay
	}

	total := 0
	for _, w := range ws {
		if w.Validate() != nil {
			continue
		}

		start, end := w.span()
		total += end - start
	}
	if total > minutesPerDay {
		return minutesPerDay
	}
	return total
}
