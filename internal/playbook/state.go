package playbook

import (
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// PromiseStatus is where a payment promise stands.
type PromiseStatus string

const (
	// PromiseActive holds the sequence until the promised date plus grace days.
	PromiseActive PromiseStatus = "active"
	PromiseKept   PromiseStatus = "kept"
	PromiseMissed PromiseStatus = "missed"
	// PromiseReplaced was active when a newer promise was accepted.
	PromiseReplaced PromiseStatus = "replaced"
	// PromiseReview came after the Playbook's promise limit: a person reviews it and it holds nothing.
	PromiseReview PromiseStatus = "review"
)

// counts reports whether the promise counts towards promise_config.max_promises.
func (s PromiseStatus) counts() bool {
	return s != PromiseReview
}

// Promise is a payment promise recorded on the run.
type Promise struct {
	PromisedDate time.Time        `json:"promised_date"`
	Amount       *decimal.Decimal `json:"amount,omitempty"`
	Source       string           `json:"source"`
	RecordedAt   time.Time        `json:"recorded_at"`
	Status       PromiseStatus    `json:"status"`
	// HoldEnd is when an accepted promise stops holding the sequence: the promised date plus grace days.
	HoldEnd *time.Time `json:"hold_end,omitempty"`
}

// PauseReason is why the sequence waits for a person or an event.
type PauseReason string

const (
	PauseDispute     PauseReason = "dispute"
	PauseReplyReview PauseReason = "reply_review"
	PauseBounce      PauseReason = "bounce"
	// PauseStepHeld is a staged step a person put on hold from the Reminders page.
	PauseStepHeld PauseReason = "step_held"
)

// PendingStep is an Ask-first step staged for approval.
type PendingStep struct {
	StepIndex     int       `json:"step_index"`
	StepID        string    `json:"step_id"`
	StagedAt      time.Time `json:"staged_at"`
	ReminderID    string    `json:"reminder_id,omitempty"`
	PromiseMissed bool      `json:"promise_missed"`
	// MissedPromises is how many promises were missed when the step was staged; a later miss outlives its decision.
	MissedPromises int `json:"missed_promises"`
}

// Outcome is how a run ended.
type Outcome string

const (
	OutcomePaid      Outcome = "paid"
	OutcomeVoided    Outcome = "voided"
	OutcomeCompleted Outcome = "sequence_completed"
	OutcomeStopped   Outcome = "stopped"
	OutcomeHandedOff Outcome = "handed_off"
)

// State is a run's progress through its pinned Playbook version. The workflow keeps it; the functions here change it.
type State struct {
	OverdueAt time.Time `json:"overdue_at"`
	// CustomerTimezone is used when the send window's timezone is "customer".
	CustomerTimezone string        `json:"customer_timezone,omitempty"`
	NextStep         int           `json:"next_step"`
	LastSendAt       *time.Time    `json:"last_send_at,omitempty"`
	LastTouchAt      *time.Time    `json:"last_touch_at,omitempty"`
	Promises         []Promise     `json:"promises"`
	ReplyHoldUntil   *time.Time    `json:"reply_hold_until,omitempty"`
	DelayUntil       *time.Time    `json:"delay_until,omitempty"`
	Pauses           []PauseReason `json:"pauses,omitempty"`
	Pending          *PendingStep  `json:"pending,omitempty"`
	// MissedWording makes the next step use its "promise missed" wording: it was held by a promise that was missed.
	MissedWording bool    `json:"missed_wording"`
	Done          bool    `json:"done"`
	Outcome       Outcome `json:"outcome,omitempty"`
}

// NewState starts a run at the invoice's overdue time.
func NewState(overdueAt time.Time, customerTimezone string) *State {
	return &State{
		OverdueAt:        overdueAt,
		CustomerTimezone: customerTimezone,
		Promises:         []Promise{},
	}
}

// PromisesUsed is how many promises count towards the limit.
func (s *State) PromisesUsed() int {
	n := 0
	for _, p := range s.Promises {
		if p.Status.counts() {
			n++
		}
	}
	return n
}

// ActivePromise is the promise holding the sequence, if any.
func (s *State) ActivePromise() *Promise {
	for i := range s.Promises {
		if s.Promises[i].Status == PromiseActive {
			return &s.Promises[i]
		}
	}
	return nil
}

// LastMissedPromiseDate is the date of the latest promise that was missed, which a step after it cites.
func (s *State) LastMissedPromiseDate() *time.Time {
	for i := len(s.Promises) - 1; i >= 0; i-- {
		if s.Promises[i].Status == PromiseMissed {
			d := s.Promises[i].PromisedDate
			return &d
		}
	}
	return nil
}

func (s *State) Paused() bool {
	return len(s.Pauses) > 0
}

// Pause adds a pause reason; pausing twice for the same reason is one pause.
func (s *State) Pause(r PauseReason) {
	for _, p := range s.Pauses {
		if p == r {
			return
		}
	}
	s.Pauses = append(s.Pauses, r)
}

// Resume clears a pause reason.
func (s *State) Resume(r PauseReason) {
	out := s.Pauses[:0]
	for _, p := range s.Pauses {
		if p != r {
			out = append(out, p)
		}
	}
	s.Pauses = out
}

// Finish ends the run; a payment marks the active promise kept.
func (s *State) Finish(o Outcome) {
	if o == OutcomePaid {
		if p := s.ActivePromise(); p != nil {
			p.Status = PromiseKept
		}
	}
	s.Done, s.Outcome, s.Pending = true, o, nil
}

// StageStep records that a due step was staged for approval.
func (s *State) StageStep(a Action, at time.Time, reminderID string) {
	s.Pending = &PendingStep{
		StepIndex:      a.StepIndex,
		StepID:         a.StepID,
		StagedAt:       at,
		ReminderID:     reminderID,
		PromiseMissed:  a.PromiseMissed,
		MissedPromises: lo.CountBy(s.Promises, func(p Promise) bool { return p.Status == PromiseMissed }),
	}
}

// CompleteStep moves past the current step; sent steps restart the wait and count as the day's touch.
func (s *State) CompleteStep(at time.Time, sent bool) {
	// A promise missed after the step was staged is not in its text, so the next step keeps the missed-promise wording.
	missed := lo.CountBy(s.Promises, func(p Promise) bool { return p.Status == PromiseMissed })
	if s.Pending == nil || s.Pending.MissedPromises == missed {
		s.MissedWording = false
	}
	s.NextStep++
	s.Pending = nil
	if sent {
		s.LastSendAt, s.LastTouchAt = &at, &at
	}
}
