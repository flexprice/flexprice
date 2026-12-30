package scenarios

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
)

// pulseCallTimeout is far past a healthy answer and far short of the client's
// own timeout, so a hung API costs a pulse seconds rather than its next runs.
const pulseCallTimeout = 10 * time.Second

func registerPulse(cat *scenario.Catalog) {
	for _, r := range []registration{
		entry("pulse", e2eprobe.KindPulse, time.Minute, func(d scenario.Deps) scenario.Scenario { return newPulse(d) }, e2eprobe.TraitSubscription, e2eprobe.TraitWallet).covers(e2eprobe.AreaSubscriptions, e2eprobe.AreaWallets).checks("a subscription and a live wallet balance answer promptly, and the balance is computed rather than served from the cache fallback"),
		entry("pulse-write", e2eprobe.KindPulse, 5*time.Minute, func(d scenario.Deps) scenario.Scenario { return newPulseWrite(d) }, e2eprobe.TraitSubscription).covers(e2eprobe.AreaOperations).checks("a one-field customer update commits promptly and is readable within 30 seconds"),
	} {
		cat.Register(r.info, r.build)
	}
}

// pulse makes the two reads that tell a struggling region first: a plain row
// read, and the real-time wallet balance, which needs the writer and
// ClickHouse and falls back to a cached value when it cannot be computed.
type pulse struct {
	callTimeout time.Duration
}

func newPulse(scenario.Deps) *pulse { return &pulse{callTimeout: pulseCallTimeout} }

func (*pulse) Name() string        { return "pulse" }
func (*pulse) Kind() e2eprobe.Kind { return e2eprobe.KindPulse }
func (*pulse) Requires() []e2eprobe.Trait {
	return []e2eprobe.Trait{e2eprobe.TraitSubscription, e2eprobe.TraitWallet}
}

func (s *pulse) Run(ctx context.Context, sc *scenario.Context) e2eprobe.Result {
	subscriptionID, walletID := sc.Persona().SubscriptionID(), sc.Persona().WalletID()
	if subscriptionID == "" || walletID == "" {
		return sc.Skip("persona", "persona has no subscription or no wallet; provisioning adds them")
	}
	sc.Attr("subscription_id", subscriptionID)
	sc.Attr("wallet_id", walletID)

	var failed []e2eprobe.Result
	err := callWithin(ctx, s.callTimeout, func(ctx context.Context) error {
		_, err := sc.Client().Subscriptions().Get(ctx, subscriptionID)
		return err
	})
	if err != nil {
		failed = append(failed, sc.Fail("subscription_read", err))
	}
	err = callWithin(ctx, s.callTimeout, func(ctx context.Context) error {
		_, err := walletBalance(ctx, sc, walletID)
		return err
	})
	if err != nil {
		failed = append(failed, sc.Fail("wallet_balance", err))
	}
	if len(failed) > 0 {
		return joinFailures(failed)
	}
	return sc.Result("pulse")
}

func callWithin(ctx context.Context, timeout time.Duration, call func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return call(ctx)
}

// joinFailures reports every broken step of one run, so the page shows whether
// one path is down or all of them are.
func joinFailures(failed []e2eprobe.Result) e2eprobe.Result {
	joined := failed[0]
	if len(failed) == 1 {
		return joined
	}
	for _, f := range failed {
		joined.Mismatches = append(joined.Mismatches, f.Summary())
		joined.Infra = joined.Infra || f.Infra
	}
	return joined
}
