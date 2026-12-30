package playbook

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/types"
)

func utc(month time.Month, day, hour int) time.Time {
	year := 2026
	if month == time.January || month == time.February {
		year = 2027
	}
	return time.Date(year, month, day, hour, 0, 0, 0, time.UTC)
}

// highValue is the ERD dry-run Playbook: friendly +3, firm +7, final +10, pause services +20 (ask), grace 1, two promises.
func highValue(t *testing.T, edit func(*Config)) Config {
	t.Helper()
	cfg, err := ParseConfig(json.RawMessage(`{
	 "conditions": [{"field": "invoice.amount_due", "op": "gt", "value": "10000", "currency": "USD"}],
	 "steps": [
	  {"step_id": "s1", "name": "Friendly reminder", "wait_days": 3, "action": "send_email", "tone": "friendly", "approval_mode": "ask"},
	  {"step_id": "s2", "name": "Firm reminder", "wait_days": 7, "action": "send_email", "tone": "firm", "approval_mode": "auto"},
	  {"step_id": "s3", "name": "Final notice", "wait_days": 10, "action": "send_email", "tone": "final", "approval_mode": "ask"},
	  {"step_id": "s4", "name": "Pause services", "wait_days": 20, "action": "pause_services", "approval_mode": "ask"}
	 ],
	 "promise_config": {"grace_days": 1, "max_promises": 2},
	 "sending": {"business_days_only": false, "window": {"start": "09:00", "end": "17:00", "timezone": "UTC"}, "one_touch_per_day": true}
	}`))
	require.NoError(t, err)
	if edit != nil {
		edit(&cfg)
		require.NoError(t, cfg.Validate())
	}
	return cfg
}

// line is the comparable part of a timeline entry.
type line struct {
	At    time.Time
	Title string
	Badge string
	Ask   bool
	Moved *time.Time
}

func lines(entries []TimelineEntry) []line {
	return lo.Map(entries, func(e TimelineEntry, _ int) line {
		return line{
			At:    e.At,
			Title: e.Title,
			Badge: e.Badge,
			Ask:   e.NeedsApproval,
			Moved: e.MovedFrom,
		}
	})
}

var overdueAt = time.Date(2026, time.December, 1, 0, 15, 0, 0, time.UTC)

// The ERD dry run up to Dec 28: reminders on Dec 4 and Dec 11, promise 1 of 2 on Dec 15 holds the Dec 21 final notice
// until Dec 28, where it goes with the promise-missed wording.
var dryRunToDec28 = []line{
	{
		At:    overdueAt,
		Title: "Invoice overdue",
	},
	{
		At:    utc(time.December, 4, 9),
		Title: "Friendly reminder",
		Ask:   true,
	},
	{
		At:    utc(time.December, 11, 9),
		Title: "Firm reminder",
	},
	{
		At:    utc(time.December, 15, 10),
		Title: "Promise to pay",
	},
	{
		At:    utc(time.December, 28, 0),
		Title: "Promise missed",
		Badge: "Promise missed",
	},
	{
		At:    utc(time.December, 28, 9),
		Title: "Final notice",
		Badge: "Promise missed",
		Ask:   true,
		Moved: lo.ToPtr(utc(time.December, 21, 9)),
	},
}

func TestDryRunCaseA(t *testing.T) {
	cfg := highValue(t, nil)
	st := NewState(overdueAt, "")
	script := []ScriptEvent{{
		At:           utc(time.December, 15, 10),
		Kind:         EventPromise,
		PromisedDate: utc(time.December, 27, 0),
	}}

	got := Simulate(cfg, st, script, utc(time.February, 28, 0))

	want := append(append([]line{}, dryRunToDec28...),
		line{
			At:    utc(time.January, 17, 9),
			Title: "Pause services",
			Ask:   true,
		})
	assert.Equal(t, want, lines(got))
	assert.Equal(t, PromiseMissed, st.Promises[0].Status)
	assert.Equal(t, 1, st.PromisesUsed())
	assert.Equal(t, ActionDone, NextAction(cfg, st, utc(time.February, 1, 0)).Kind)
}

func TestDryRunCaseB(t *testing.T) {
	cfg := highValue(t, nil)
	st := NewState(overdueAt, "")
	script := []ScriptEvent{
		{
			At:           utc(time.December, 15, 10),
			Kind:         EventPromise,
			PromisedDate: utc(time.December, 27, 0),
		},
		{
			At:           utc(time.January, 2, 10),
			Kind:         EventPromise,
			PromisedDate: utc(time.January, 10, 0),
		},
		{
			At:           utc(time.January, 12, 10),
			Kind:         EventPromise,
			PromisedDate: utc(time.January, 20, 0),
		},
	}

	got := Simulate(cfg, st, script, utc(time.February, 28, 0))

	want := append(append([]line{}, dryRunToDec28...),
		line{
			At:    utc(time.January, 2, 10),
			Title: "Promise to pay",
		},
		line{
			At:    utc(time.January, 11, 0),
			Title: "Promise missed",
			Badge: "Promise missed",
		},
		line{
			At:    utc(time.January, 12, 10),
			Title: "Promise sent to review",
			Badge: "Review",
			Ask:   true,
		},
		line{
			At:    utc(time.January, 17, 9),
			Title: "Pause services",
			Ask:   true,
		},
	)
	assert.Equal(t, want, lines(got), "the missed second promise leaves pause services on Jan 17; the third holds nothing")
	assert.Equal(t, []PromiseStatus{PromiseMissed, PromiseMissed, PromiseReview}, lo.Map(st.Promises, func(p Promise, _ int) PromiseStatus { return p.Status }))
}

func TestCaseBSecondPromiseAsksFirst(t *testing.T) {
	cfg := highValue(t, nil)
	st := NewState(overdueAt, "")
	now := utc(time.December, 15, 10)
	require.Equal(t, PromiseDecisionAccepted, RecordPromise(cfg, st, PromiseInput{PromisedDate: utc(time.December, 27, 0)}, now))
	require.True(t, EndHold(cfg, st, utc(time.December, 28, 9)))

	second := PromiseInput{PromisedDate: utc(time.January, 10, 0)}
	assert.Equal(t, PromiseDecisionNeedsApproval, RecordPromise(cfg, st, second, utc(time.January, 2, 10)))
	assert.Len(t, st.Promises, 1, "an unapproved promise stores nothing")
	second.Approved = true
	assert.Equal(t, PromiseDecisionAccepted, RecordPromise(cfg, st, second, utc(time.January, 2, 10)))
	assert.Equal(t, utc(time.January, 11, 0), *st.ActivePromise().HoldEnd)
}

func TestPromiseLimitIsConfig(t *testing.T) {
	tests := []struct {
		name        string
		maxPromises int
		additional  types.PlaybookApprovalMode
		want        []PromiseDecision
	}{
		{"max 1: the second goes to review", 1, types.PlaybookApprovalModeAsk, []PromiseDecision{PromiseDecisionAccepted, PromiseDecisionReview, PromiseDecisionReview}},
		{"max 2 (default)", DefaultMaxPromises, types.PlaybookApprovalModeAsk, []PromiseDecision{PromiseDecisionAccepted, PromiseDecisionAccepted, PromiseDecisionReview}},
		{"max 3: the third still holds", 3, types.PlaybookApprovalModeAsk, []PromiseDecision{PromiseDecisionAccepted, PromiseDecisionAccepted, PromiseDecisionAccepted, PromiseDecisionReview}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := highValue(t, func(c *Config) {
				c.PromiseConfig.MaxPromises, c.PromiseConfig.AdditionalPromiseApproval = tt.maxPromises, tt.additional
			})
			st := NewState(overdueAt, "")
			now := utc(time.December, 5, 10)
			got := make([]PromiseDecision, 0, len(tt.want))
			for range tt.want {
				d := RecordPromise(cfg, st, PromiseInput{
					PromisedDate: now.AddDate(0, 0, 5),
					Approved:     true,
				}, now)
				got = append(got, d)
				EndHold(cfg, st, now.AddDate(0, 0, 7))
				now = now.AddDate(0, 0, 8)
			}
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.maxPromises, st.PromisesUsed())
		})
	}
}

func TestPromiseApprovalRules(t *testing.T) {
	now := utc(time.December, 5, 10)
	t.Run("additional promises are automatic when configured", func(t *testing.T) {
		cfg := highValue(t, func(c *Config) { c.PromiseConfig.AdditionalPromiseApproval = types.PlaybookApprovalModeAuto })
		st := NewState(overdueAt, "")
		assert.Equal(t, PromiseDecisionAccepted, RecordPromise(cfg, st, PromiseInput{PromisedDate: now.AddDate(0, 0, 3)}, now))
		assert.Equal(t, PromiseDecisionAccepted, RecordPromise(cfg, st, PromiseInput{PromisedDate: now.AddDate(0, 0, 4)}, now))
		assert.Equal(t, []PromiseStatus{PromiseReplaced, PromiseActive}, lo.Map(st.Promises, func(p Promise, _ int) PromiseStatus { return p.Status }))
	})
	t.Run("a date past the horizon always asks", func(t *testing.T) {
		cfg := highValue(t, nil)
		st := NewState(overdueAt, "")
		assert.Equal(t, PromiseDecisionNeedsApproval, RecordPromise(cfg, st, PromiseInput{PromisedDate: now.AddDate(0, 0, 31)}, now))
		assert.Equal(t, PromiseDecisionAccepted, RecordPromise(cfg, st, PromiseInput{PromisedDate: now.AddDate(0, 0, 30)}, now))
	})
}

func TestHoldNeverAddsAnEmail(t *testing.T) {
	cfg := highValue(t, nil)
	st := NewState(overdueAt, "")
	st.CompleteStep(utc(time.December, 4, 9), true)
	RecordPromise(cfg, st, PromiseInput{PromisedDate: utc(time.December, 9, 0)}, utc(time.December, 5, 10))

	a := NextAction(cfg, st, utc(time.December, 5, 10))
	assert.Equal(t, ActionHoldEnd, a.Kind)
	assert.Equal(t, utc(time.December, 10, 0), *a.At)

	require.True(t, EndHold(cfg, st, *a.At))
	next := NextAction(cfg, st, *a.At)
	assert.Equal(t, ActionStep, next.Kind)
	assert.Equal(t, "s2", next.StepID)
	assert.Equal(t, utc(time.December, 11, 9), *next.At, "the firm reminder was not yet due, so it keeps its own date")
	assert.True(t, next.PromiseMissed, "it still mentions the missed promise")
}

func TestPaymentKeepsThePromise(t *testing.T) {
	cfg := highValue(t, nil)
	st := NewState(overdueAt, "")
	got := Simulate(cfg, st, ScenarioScript(cfg, ScenarioPromiseKept), utc(time.February, 28, 0))
	last := got[len(got)-1]
	assert.Equal(t, "Paid", last.Title)
	assert.Equal(t, "Promise kept", last.Badge)
	assert.Equal(t, PromiseKept, st.Promises[0].Status)
	assert.Equal(t, OutcomePaid, st.Outcome)
}

func TestOneTouchPerDay(t *testing.T) {
	cfg := highValue(t, func(c *Config) { c.Steps[1].WaitDays = 0 })
	st := NewState(overdueAt, "")
	st.CompleteStep(utc(time.December, 4, 9), true)

	a := NextAction(cfg, st, utc(time.December, 4, 9))
	assert.Equal(t, utc(time.December, 5, 9), *a.At)

	cfg.Sending.OneTouchPerDay = false
	a = NextAction(cfg, st, utc(time.December, 4, 9))
	assert.Equal(t, utc(time.December, 4, 9), *a.At)
}

func TestSendWindow(t *testing.T) {
	tests := []struct {
		name       string
		overdueAt  time.Time
		tz         string
		business   bool
		start, end string
		want       time.Time
	}{
		{"before the window waits for 09:00", time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC), "UTC", false, "09:00", "17:00", utc(time.December, 4, 9)},
		{"inside the window keeps its time", time.Date(2026, 12, 1, 11, 30, 0, 0, time.UTC), "UTC", false, "09:00", "17:00", time.Date(2026, 12, 4, 11, 30, 0, 0, time.UTC)},
		{"after the window moves to the next day", time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC), "UTC", false, "09:00", "17:00", utc(time.December, 5, 9)},
		{"a Saturday moves to Monday on business days", time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), "UTC", true, "09:00", "17:00", utc(time.December, 7, 9)},
		{"the customer's time zone", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "Asia/Kolkata", false, "09:00", "17:00", time.Date(2026, 12, 4, 3, 30, 0, 0, time.UTC)},
		// 02:30 does not exist on 14 March 2027 in New York; the window opens at 03:30 EDT, not 01:30 EST.
		{"a window start the clock skips opens after the gap", time.Date(2027, 3, 11, 5, 0, 0, 0, time.UTC), "America/New_York", false, "02:30", "04:00", time.Date(2027, 3, 14, 7, 30, 0, 0, time.UTC)},
		// A 02:30–03:00 window lies wholly inside the 14 March gap, so that day has no window and the next day's opens.
		{"a window the clock skips entirely moves to the next day", time.Date(2027, 3, 11, 5, 0, 0, 0, time.UTC), "America/New_York", false, "02:30", "03:00", time.Date(2027, 3, 15, 6, 30, 0, 0, time.UTC)},
		// Midnight does not exist on 5 September 2027 in Santiago; the next day still starts on 5 September.
		{"a skipped midnight still moves to the next day", time.Date(2027, 9, 1, 22, 0, 0, 0, time.UTC), "America/Santiago", false, "09:00", "17:00", time.Date(2027, 9, 5, 12, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := highValue(t, func(c *Config) {
				c.Sending.BusinessDaysOnly = tt.business
				c.Sending.Window.Start = tt.start
				c.Sending.Window.End = tt.end
				c.Sending.Window.Timezone = types.PlaybookSendWindowCustomerTimezone
			})
			a := NextAction(cfg, NewState(tt.overdueAt, tt.tz), tt.overdueAt)
			assert.Equal(t, tt.want, a.At.UTC())
		})
	}
}

func TestPausesAndStop(t *testing.T) {
	cfg := highValue(t, nil)
	st := NewState(overdueAt, "")
	st.Pause(PauseDispute)
	a := NextAction(cfg, st, overdueAt)
	assert.Equal(t, ActionWait, a.Kind)
	assert.Nil(t, a.At)
	assert.Equal(t, PauseDispute, a.Reason)
	st.Resume(PauseDispute)
	assert.Equal(t, ActionStep, NextAction(cfg, st, overdueAt).Kind)

	st.StageStep(NextAction(cfg, st, utc(time.December, 4, 9)), utc(time.December, 4, 9), "rem_1")
	assert.Equal(t, ActionWait, NextAction(cfg, st, utc(time.December, 5, 9)).Kind, "a staged step waits for its decision")
	RecordPromise(cfg, st, PromiseInput{PromisedDate: utc(time.December, 8, 0), Approved: true}, utc(time.December, 5, 9))
	expiry := NextAction(cfg, st, utc(time.December, 5, 9))
	assert.Equal(t, ActionHoldEnd, expiry.Kind, "a promise made while a step waits still expires")
	assert.Equal(t, utc(time.December, 9, 0), *expiry.At)
	require.True(t, EndHold(cfg, st, *expiry.At))
	assert.Equal(t, ActionWait, NextAction(cfg, st, *expiry.At).Kind, "the staged step still waits for its decision")
	st.CompleteStep(*expiry.At, false)
	followUp := NextAction(cfg, st, *expiry.At)
	assert.Equal(t, "s2", followUp.StepID)
	assert.True(t, followUp.PromiseMissed, "skipping the draft staged before the promise expired keeps the follow-up")
	assert.True(t, followUp.NeedsApproval, "the otherwise automatic step takes the missed-promise approval")

	// The follow-up citing the first promise is staged, then a second promise is missed while it waits: approving the
	// draft leaves the second miss for the step after it.
	st.StageStep(followUp, utc(time.December, 11, 9), "rem_1")
	RecordPromise(cfg, st, PromiseInput{PromisedDate: utc(time.December, 13, 0), Approved: true}, utc(time.December, 11, 10))
	secondExpiry := NextAction(cfg, st, utc(time.December, 11, 10))
	require.Equal(t, ActionHoldEnd, secondExpiry.Kind)
	require.True(t, EndHold(cfg, st, *secondExpiry.At))
	st.CompleteStep(*secondExpiry.At, true)
	afterSecond := NextAction(cfg, st, *secondExpiry.At)
	assert.Equal(t, "s3", afterSecond.StepID)
	assert.True(t, afterSecond.PromiseMissed, "the draft cited the first promise, so the second still gets its follow-up")

	stopCfg := highValue(t, func(c *Config) { c.Stop.AfterDaysOverdue = 2 })
	stop := NextAction(stopCfg, NewState(overdueAt, ""), overdueAt)
	assert.Equal(t, ActionStop, stop.Kind)
	assert.Equal(t, overdueAt.AddDate(0, 0, 2), *stop.At)
	assert.Equal(t, OutcomeHandedOff, StopOutcome(stopCfg))

	// Overdue Friday 10:00, first step after a day, stop after two, business days only: Saturday's step would go on
	// Monday, after Sunday's stop, so the run stops instead.
	friday := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	weekendCfg := highValue(t, func(c *Config) {
		c.Steps[0].WaitDays = 1
		c.Stop.AfterDaysOverdue = 2
		c.Sending.BusinessDaysOnly = true
	})
	weekendStop := NextAction(weekendCfg, NewState(friday, ""), friday)
	assert.Equal(t, ActionStop, weekendStop.Kind)
	assert.Equal(t, friday.AddDate(0, 0, 2), *weekendStop.At)

	// The catch-all's last reminder goes around day 20; the run still waits for its day-45 hand-off.
	catchAll := CatchAllConfig()
	afterLast := NewState(overdueAt, "")
	for range catchAll.Steps {
		afterLast.CompleteStep(utc(time.December, 20, 9), true)
	}
	handOff := NextAction(catchAll, afterLast, utc(time.December, 20, 9))
	assert.Equal(t, ActionStop, handOff.Kind)
	assert.Equal(t, overdueAt.AddDate(0, 0, 45), *handOff.At)
}

func TestScenarios(t *testing.T) {
	cfg := highValue(t, nil)
	end := utc(time.February, 28, 0)
	for _, s := range Scenarios {
		t.Run(string(s), func(t *testing.T) {
			got := Simulate(cfg, NewState(overdueAt, ""), ScenarioScript(cfg, s), end)
			require.NotEmpty(t, got)
			titles := lo.Map(got, func(e TimelineEntry, _ int) string { return e.Title })
			switch s {
			case ScenarioNone:
				assert.Equal(t, []string{"Invoice overdue", "Friendly reminder", "Firm reminder", "Final notice", "Pause services"}, titles)
			case ScenarioPromiseKept:
				assert.Equal(t, "Paid", titles[len(titles)-1])
			case ScenarioPromiseMissed:
				assert.Contains(t, titles, "Promise missed")
			case ScenarioKeepsPromising:
				assert.Equal(t, cfg.PromiseConfig.MaxPromises, lo.Count(titles, "Promise to pay"))
				assert.Contains(t, titles, "Promise sent to review")
			case ScenarioDispute:
				assert.Equal(t, "Dispute opened", titles[len(titles)-1])
			}
		})
	}
}
