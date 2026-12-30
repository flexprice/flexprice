package playbook

import (
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/types"
)

// ActionKind is what a run does next.
type ActionKind string

const (
	// ActionWait has no time: the run waits for a Signal or Update (a staged step's decision, a pause release).
	ActionWait ActionKind = "wait"
	// ActionStep acts on a step at At: send, stage for approval, or stage pause services.
	ActionStep ActionKind = "step"
	// ActionHoldEnd checks at At whether the active promise was kept.
	ActionHoldEnd ActionKind = "hold_end"
	// ActionStop ends the sequence at At because the invoice reached the Playbook's stop age.
	ActionStop ActionKind = "stop"
	// ActionDone means the run is over.
	ActionDone ActionKind = "done"
)

// Action is the next thing a run does and when.
type Action struct {
	Kind      ActionKind `json:"kind"`
	At        *time.Time `json:"at,omitempty"`
	StepIndex int        `json:"step_index"`
	StepID    string     `json:"step_id,omitempty"`
	// PromiseMissed makes the step use its "you promised payment by ..." wording.
	PromiseMissed bool `json:"promise_missed"`
	NeedsApproval bool `json:"needs_approval"`
	// MovedFrom is the step's own due time when a hold, delay, send window or the day's touch moved it.
	MovedFrom *time.Time  `json:"moved_from,omitempty"`
	Reason    PauseReason `json:"reason,omitempty"`
}

// Due reports whether the action should happen now.
func (a Action) Due(now time.Time) bool {
	return a.At != nil && !a.At.After(now)
}

// NextAction computes what a run does next from its state; it is pure and shared by live runs and Preview.
func NextAction(cfg Config, st *State, now time.Time) Action {
	if st.Done {
		return Action{Kind: ActionDone}
	}

	// A promise expires at its hold end even while a step waits for a decision or the run is paused; only the reminder
	// after it waits for the send window.
	if p := st.ActivePromise(); p != nil && p.HoldEnd != nil {
		at := laterOf(*p.HoldEnd, now)
		a := Action{
			Kind:      ActionHoldEnd,
			At:        &at,
			StepIndex: st.NextStep,
		}
		if st.NextStep < len(cfg.Steps) {
			a.StepID = cfg.Steps[st.NextStep].StepID
		}
		return a
	}

	switch {
	case st.Pending != nil:
		return Action{
			Kind:      ActionWait,
			StepIndex: st.Pending.StepIndex,
			StepID:    st.Pending.StepID,
		}
	case st.Paused():
		return Action{
			Kind:      ActionWait,
			StepIndex: st.NextStep,
			Reason:    st.Pauses[0],
		}
	case st.NextStep >= len(cfg.Steps):
		// After the last step a run with a stop age still waits for it, so the hand-off happens.
		if stop, ok := stopAt(cfg, st); ok {
			at := laterOf(stop, now)
			return Action{
				Kind:      ActionStop,
				At:        &at,
				StepIndex: st.NextStep,
			}
		}
		return Action{Kind: ActionDone}
	}

	w := newWindow(cfg, st)
	step := cfg.Steps[st.NextStep]
	base := st.OverdueAt
	if st.LastSendAt != nil {
		base = *st.LastSendAt
	}
	own := base.In(w.loc).AddDate(0, 0, step.WaitDays)

	due := own
	for _, until := range []*time.Time{st.ReplyHoldUntil, st.DelayUntil} {
		if until != nil && until.After(due) {
			due = *until
		}
	}
	at := w.snap(laterOf(due, now))
	if cfg.Sending.OneTouchPerDay && st.LastTouchAt != nil && w.sameDay(at, *st.LastTouchAt) {
		at = w.snap(w.nextDayStart(at))
	}

	// The stop age is checked against the time the step would really go, after the window and the day's touch.
	if stop, ok := stopAt(cfg, st); ok && !at.Before(stop) {
		end := laterOf(stop, now)
		return Action{
			Kind:      ActionStop,
			At:        &end,
			StepIndex: st.NextStep,
			StepID:    step.StepID,
		}
	}

	a := Action{
		Kind:          ActionStep,
		At:            &at,
		StepIndex:     st.NextStep,
		StepID:        step.StepID,
		PromiseMissed: st.MissedWording,
	}
	if !w.sameDay(at, own) {
		a.MovedFrom = &own
	}
	a.NeedsApproval = needsApproval(cfg, step, st.MissedWording)
	return a
}

// needsApproval: a promise-missed follow-up uses promise_config.follow_up_approval; pause services always
// waits for a person because Flexprice has no service-pause primitive yet.
func needsApproval(cfg Config, step Step, missed bool) bool {
	if step.Action == types.PlaybookStepActionPauseServices {
		return true
	}
	if missed {
		return cfg.PromiseConfig.FollowUpApproval == types.PlaybookApprovalModeAsk
	}
	return step.ApprovalMode == types.PlaybookApprovalModeAsk
}

func stopAt(cfg Config, st *State) (time.Time, bool) {
	if cfg.Stop.AfterDaysOverdue <= 0 {
		return time.Time{}, false
	}
	return st.OverdueAt.AddDate(0, 0, cfg.Stop.AfterDaysOverdue), true
}

// StopOutcome is how a run that reached its stop age ends.
func StopOutcome(cfg Config) Outcome {
	if cfg.Stop.Then == types.PlaybookStopActionHandOffToOwner {
		return OutcomeHandedOff
	}
	return OutcomeStopped
}

// PromiseInput is a payment promise offered to the run.
type PromiseInput struct {
	PromisedDate time.Time        `json:"promised_date"`
	Amount       *decimal.Decimal `json:"amount,omitempty"`
	Source       string           `json:"source"`
	// Approved is a person's approval, needed for promises after the first when the Playbook asks, and past the horizon.
	Approved bool `json:"approved"`
}

// PromiseDecision is what the run did with a promise.
type PromiseDecision string

const (
	PromiseDecisionAccepted PromiseDecision = "accepted"
	// PromiseDecisionNeedsApproval stored nothing: send the promise again with approved=true.
	PromiseDecisionNeedsApproval PromiseDecision = "needs_approval"
	// PromiseDecisionReview stored the promise for review; it holds nothing.
	PromiseDecisionReview PromiseDecision = "review"
)

// RecordPromise applies the promise limit: under promise_config.max_promises a promise holds the sequence until
// its date plus grace days; past it, the promise goes to review and holds nothing.
func RecordPromise(cfg Config, st *State, in PromiseInput, now time.Time) PromiseDecision {
	p := Promise{
		PromisedDate: in.PromisedDate,
		Amount:       in.Amount,
		Source:       in.Source,
		RecordedAt:   now,
	}
	used := st.PromisesUsed()
	if used >= cfg.PromiseConfig.MaxPromises {
		p.Status = PromiseReview
		st.Promises = append(st.Promises, p)
		return PromiseDecisionReview
	}

	pc := cfg.PromiseConfig
	pastHorizon := in.PromisedDate.After(now.AddDate(0, 0, pc.MaxPromiseHorizonDays))
	askAdditional := used >= 1 && pc.AdditionalPromiseApproval == types.PlaybookApprovalModeAsk
	if (pastHorizon || askAdditional) && !in.Approved {
		return PromiseDecisionNeedsApproval
	}

	if active := st.ActivePromise(); active != nil {
		active.Status = PromiseReplaced
	}
	w := newWindow(cfg, st)
	d := in.PromisedDate.In(w.loc)
	holdEnd := time.Date(d.Year(), d.Month(), d.Day()+pc.GraceDays, 0, 0, 0, 0, w.loc)
	p.Status, p.HoldEnd = PromiseActive, &holdEnd
	st.Promises = append(st.Promises, p)
	return PromiseDecisionAccepted
}

// EndHold marks the active promise missed once its hold is over. The next step takes the "promise
// missed" wording; NextAction puts it at max(its own due date, now).
func EndHold(cfg Config, st *State, now time.Time) bool {
	p := st.ActivePromise()
	if p == nil || p.HoldEnd == nil || now.Before(*p.HoldEnd) {
		return false
	}
	p.Status = PromiseMissed
	// The next step mentions the missed promise whether it was held or is still ahead of its own date.
	st.MissedWording = st.NextStep < len(cfg.Steps)
	return true
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// window snaps times into the Playbook's send window in the run's time zone.
type window struct {
	loc          *time.Location
	start, end   time.Duration
	businessDays bool
}

func newWindow(cfg Config, st *State) window {
	tz := cfg.Sending.Window.Timezone
	if tz == types.PlaybookSendWindowCustomerTimezone {
		tz = st.CustomerTimezone
	}
	start, err := parseClock(cfg.Sending.Window.Start)
	if err != nil {
		start = 0
	}
	end, err := parseClock(cfg.Sending.Window.End)
	if err != nil || end <= start {
		end = 24 * time.Hour
	}
	return window{
		loc:          types.LoadTimezone(tz),
		start:        start,
		end:          end,
		businessDays: cfg.Sending.BusinessDaysOnly,
	}
}

func (w window) sameDay(a, b time.Time) bool {
	ay, am, ad := a.In(w.loc).Date()
	by, bm, bd := b.In(w.loc).Date()
	return ay == by && am == bm && ad == bd
}

// civilDay is t's calendar date in the window's zone, as a UTC midnight, so adding days never lands on the same date.
func (w window) civilDay(t time.Time, addDays int) time.Time {
	y, m, d := t.In(w.loc).Date()
	return time.Date(y, m, d+addDays, 0, 0, 0, 0, time.UTC)
}

// at is the instant the wall clock reads offset on day. A wall time a clock change skips moves forward by what it lost,
// because time.Date may resolve it to an instant before the gap.
func (w window) at(day time.Time, offset time.Duration) time.Time {
	want := day.Add(offset)
	t := time.Date(want.Year(), want.Month(), want.Day(), want.Hour(), want.Minute(), 0, 0, w.loc)
	got := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	if lost := want.Sub(got); lost > 0 {
		t = t.Add(lost)
	}
	return t
}

func (w window) nextDayStart(t time.Time) time.Time {
	return w.at(w.civilDay(t, 1), 0)
}

// snap returns t if it is inside the send window on an allowed day, else the next window start.
func (w window) snap(t time.Time) time.Time {
	t = t.In(w.loc)
	for i := 0; i < 14; i++ {
		day := w.civilDay(t, i)
		weekend := day.Weekday() == time.Saturday || day.Weekday() == time.Sunday
		if w.businessDays && weekend {
			continue
		}

		// A window the clock change skips entirely has no instant on that day.
		start, end := w.at(day, w.start), w.at(day, w.end)
		if !start.Before(end) {
			continue
		}

		if t.Before(start) {
			return start
		}
		if t.Before(end) {
			return t
		}
	}
	return t
}
