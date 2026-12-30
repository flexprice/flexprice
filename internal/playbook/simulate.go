package playbook

import (
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Scenario is a sample customer behaviour Preview runs a Playbook against.
type Scenario string

const (
	ScenarioNone           Scenario = "none"
	ScenarioPromiseKept    Scenario = "promise_kept"
	ScenarioPromiseMissed  Scenario = "promise_missed"
	ScenarioKeepsPromising Scenario = "keeps_promising"
	ScenarioDispute        Scenario = "dispute"
)

var Scenarios = []Scenario{ScenarioNone, ScenarioPromiseKept, ScenarioPromiseMissed, ScenarioKeepsPromising, ScenarioDispute}

// EventKind is a customer or operator event in a simulation script.
type EventKind string

const (
	EventPromise EventKind = "promise"
	EventPaid    EventKind = "paid"
	EventDispute EventKind = "dispute"
	EventRelease EventKind = "release"
)

// ScriptEvent happens at At, or, when At is zero, Days after the run's AfterSends-th sent email.
type ScriptEvent struct {
	At         time.Time
	AfterSends int
	Days       int
	Kind       EventKind
	// PromisedDate is the promise's date; when zero it is PromiseDays after the event.
	PromisedDate time.Time
	PromiseDays  int
}

// TimelineEntry is one line of a simulated run.
type TimelineEntry struct {
	At            time.Time  `json:"at"`
	Kind          string     `json:"kind"`
	StepID        string     `json:"step_id,omitempty"`
	Title         string     `json:"title"`
	Detail        string     `json:"detail"`
	MovedFrom     *time.Time `json:"moved_from,omitempty"`
	NeedsApproval bool       `json:"needs_approval"`
	Badge         string     `json:"badge,omitempty"`
	// MissedPromiseDate is the promise a promise-missed email cites, as the live step's PromisedDate.
	MissedPromiseDate *time.Time `json:"-"`
}

const (
	EntryKindEmail = "email"
	EntryKindEvent = "event"
	maxSimSteps    = 200
)

// ScenarioScript is the events of a Preview scenario; keeps_promising promises after every email until past the limit.
func ScenarioScript(cfg Config, s Scenario) []ScriptEvent {
	promise := func(after int) ScriptEvent {
		return ScriptEvent{
			AfterSends:  after,
			Days:        2,
			Kind:        EventPromise,
			PromiseDays: 7,
		}
	}
	switch s {
	case ScenarioPromiseKept:
		return []ScriptEvent{promise(1), {
			AfterSends: 1,
			Days:       9,
			Kind:       EventPaid,
		}}
	case ScenarioPromiseMissed:
		return []ScriptEvent{promise(1)}
	case ScenarioKeepsPromising:
		out := make([]ScriptEvent, 0, cfg.PromiseConfig.MaxPromises+1)
		for i := 1; i <= cfg.PromiseConfig.MaxPromises+1; i++ {
			out = append(out, promise(i))
		}
		return out
	case ScenarioDispute:
		return []ScriptEvent{{
			AfterSends: 1,
			Days:       2,
			Kind:       EventDispute,
		}}
	}
	return nil
}

// Simulate runs NextAction forward from st, applying script events in time order and approving every
// staged step when it is due. It writes nothing and stops at until, when the run ends, or when it waits on a person.
func Simulate(cfg Config, st *State, script []ScriptEvent, until time.Time) []TimelineEntry {
	sim := &simulation{
		cfg:     cfg,
		st:      st,
		pending: append([]ScriptEvent(nil), script...),
	}
	sim.add(TimelineEntry{
		At:     st.OverdueAt,
		Kind:   EntryKindEvent,
		Title:  "Invoice overdue",
		Detail: "The Playbook starts for this invoice.",
	})

	now := st.OverdueAt
	for i := 0; i < maxSimSteps; i++ {
		next := NextAction(cfg, st, now)
		ev, evAt, hasEvent := sim.nextEvent()
		if next.Kind == ActionDone || (next.At == nil && !hasEvent) {
			break
		}
		if hasEvent && (next.At == nil || evAt.Before(*next.At)) {
			if evAt.After(until) {
				break
			}
			now = laterOf(evAt, now)
			sim.apply(ev, now)
			continue
		}
		if next.At.After(until) {
			break
		}
		now = *next.At
		sim.act(next, now)
	}
	return sim.entries
}

type simulation struct {
	cfg     Config
	st      *State
	pending []ScriptEvent
	sends   []time.Time
	entries []TimelineEntry
}

func (s *simulation) add(e TimelineEntry) {
	s.entries = append(s.entries, e)
}

// nextEvent is the earliest script event whose time is known.
func (s *simulation) nextEvent() (int, time.Time, bool) {
	best, bestAt := -1, time.Time{}
	for i, e := range s.pending {
		at := e.At
		if at.IsZero() {
			if e.AfterSends < 1 || len(s.sends) < e.AfterSends {
				continue
			}
			at = s.sends[e.AfterSends-1].AddDate(0, 0, e.Days)
		}
		if best < 0 || at.Before(bestAt) {
			best, bestAt = i, at
		}
	}
	return best, bestAt, best >= 0
}

func (s *simulation) apply(i int, now time.Time) {
	e := s.pending[i]
	s.pending = append(s.pending[:i], s.pending[i+1:]...)

	switch e.Kind {
	case EventPromise:
		date := e.PromisedDate
		if date.IsZero() {
			date = now.AddDate(0, 0, e.PromiseDays)
		}
		decision := RecordPromise(s.cfg, s.st, PromiseInput{
			PromisedDate: date,
			Source:       "simulation",
			Approved:     true,
		}, now)
		s.add(promiseEntry(s.cfg, s.st, decision, date, now))
	case EventPaid:
		kept := s.st.ActivePromise() != nil
		s.st.Finish(OutcomePaid)
		entry := TimelineEntry{
			At:     now,
			Kind:   EntryKindEvent,
			Title:  "Paid",
			Detail: "The invoice is paid and the run ends.",
		}
		if kept {
			entry.Badge = "Promise kept"
		}
		s.add(entry)
	case EventDispute:
		s.st.Pause(PauseDispute)
		s.add(TimelineEntry{
			At:     now,
			Kind:   EntryKindEvent,
			Title:  "Dispute opened",
			Detail: "Reminders pause until the dispute is resolved.",
		})
	case EventRelease:
		s.st.Resume(PauseDispute)
		s.add(TimelineEntry{
			At:     now,
			Kind:   EntryKindEvent,
			Title:  "Dispute resolved",
			Detail: "The sequence resumes from where it paused.",
		})
	}
}

func promiseEntry(cfg Config, st *State, d PromiseDecision, date, now time.Time) TimelineEntry {
	day := date.Format("Jan 2")
	switch d {
	case PromiseDecisionReview:
		return TimelineEntry{
			At:            now,
			Kind:          EntryKindEvent,
			Title:         "Promise sent to review",
			Detail:        fmt.Sprintf("Promise to pay by %s is past the limit of %d; it holds nothing and the sequence continues.", day, cfg.PromiseConfig.MaxPromises),
			NeedsApproval: true,
			Badge:         "Review",
		}
	case PromiseDecisionNeedsApproval:
		return TimelineEntry{
			At:            now,
			Kind:          EntryKindEvent,
			Title:         "Promise awaiting approval",
			Detail:        fmt.Sprintf("Promise to pay by %s needs approval.", day),
			NeedsApproval: true,
		}
	}
	p := st.ActivePromise()
	return TimelineEntry{
		At:     now,
		Kind:   EntryKindEvent,
		Title:  "Promise to pay",
		Detail: fmt.Sprintf("Promise %d of %d: pay by %s. Reminders hold until %s.", st.PromisesUsed(), cfg.PromiseConfig.MaxPromises, day, p.HoldEnd.Format("Jan 2")),
	}
}

func (s *simulation) act(a Action, now time.Time) {
	switch a.Kind {
	case ActionHoldEnd:
		if EndHold(s.cfg, s.st, now) {
			s.add(TimelineEntry{
				At:     now,
				Kind:   EntryKindEvent,
				StepID: a.StepID,
				Title:  "Promise missed",
				Detail: "The promised date and grace days passed unpaid.",
				Badge:  "Promise missed",
			})
		}
	case ActionStop:
		s.st.Finish(StopOutcome(s.cfg))
		s.add(TimelineEntry{
			At:     now,
			Kind:   EntryKindEvent,
			Title:  "Sequence stopped",
			Detail: fmt.Sprintf("The invoice is %d days overdue; the Playbook stops (%s).", s.cfg.Stop.AfterDaysOverdue, s.cfg.Stop.Then),
		})
	case ActionStep:
		step := s.cfg.Steps[a.StepIndex]
		entry := stepEntry(step, a, now)
		if a.PromiseMissed {
			entry.MissedPromiseDate = s.st.LastMissedPromiseDate()
		}
		s.add(entry)
		sent := step.Action == types.PlaybookStepActionSendEmail
		s.st.CompleteStep(now, sent)
		if sent {
			s.sends = append(s.sends, now)
		}
	}
}

func stepEntry(step Step, a Action, now time.Time) TimelineEntry {
	e := TimelineEntry{
		At:            now,
		Kind:          EntryKindEmail,
		StepID:        step.StepID,
		Title:         step.Name,
		MovedFrom:     a.MovedFrom,
		NeedsApproval: a.NeedsApproval,
	}
	switch {
	case step.Action == types.PlaybookStepActionPauseServices:
		e.Kind, e.Detail = EntryKindEvent, "Pause services is staged for approval."
	case a.PromiseMissed:
		e.Detail, e.Badge = fmt.Sprintf("Sends the %s reminder with the promise-missed wording.", step.Tone), "Promise missed"
	default:
		e.Detail = fmt.Sprintf("Sends the %s reminder.", step.Tone)
	}
	if e.Badge == "" && a.MovedFrom != nil {
		e.Badge = "Moved"
	}
	return e
}
