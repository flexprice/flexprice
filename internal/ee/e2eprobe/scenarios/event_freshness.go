package scenarios

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/ledger"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
)

// eventFreshness measures how long an accepted event takes to become usage, so
// a stalled consumer shows in minutes instead of when an hour's totals are compared.
type eventFreshness struct {
	batch usageBatch
	poll  pollWindow
}

func newEventFreshness(scenario.Deps) *eventFreshness {
	return &eventFreshness{
		// A hundredth of a $0.01 unit: a month of runs costs the persona's wallet under a dollar.
		batch: usageBatch{meter: walletUsageMeter.Key, events: 1, value: "0.01"},
		poll:  pollWindow{every: 10 * time.Second, within: 2 * time.Minute},
	}
}

func (*eventFreshness) Name() string        { return "event-freshness" }
func (*eventFreshness) Kind() e2eprobe.Kind { return e2eprobe.KindPulse }
func (*eventFreshness) Requires() []e2eprobe.Trait {
	return []e2eprobe.Trait{e2eprobe.TraitSubscription}
}

func (s *eventFreshness) Run(ctx context.Context, sc *scenario.Context) e2eprobe.Result {
	p := sc.Persona()
	// Usage rows keep whole seconds. A one-minute window holds this run's event and no earlier one.
	sent := sc.Now().UTC().Truncate(time.Second)
	events, err := s.batch.build(sc, p.ExternalID())
	if err != nil {
		return sc.Fail("batch", err)
	}
	sc.Attr("event_id", *events[0].EventID)
	if _, err := sc.Client().Events().Ingest(ctx, events[0]); err != nil {
		return sc.Fail("ingest", err)
	}
	read := usageRead{externalID: p.ExternalID(), subscriptionID: p.SubscriptionID(), meter: s.batch.meter, window: ledger.Window{Start: sent, End: sent.Add(time.Minute)}}
	if _, err := read.await(ctx, sc, s.poll, s.batch.units()); err != nil {
		return sc.Fail("await_usage", fmt.Errorf("an accepted event is not readable as usage: %w", err))
	}
	sc.Attr("visible_after", sc.Now().Sub(sent).Round(time.Second).String())
	return sc.Result("event_freshness")
}
