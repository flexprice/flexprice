package scenarios

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/incident"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
	"github.com/flexprice/go-sdk/v2/models/dtos"
	"github.com/flexprice/go-sdk/v2/models/types"
)

// cachedBalance is what the server answers when it cannot compute a balance in time.
func cachedBalance(string) (*dtos.GetWalletBalanceResponse, error) {
	return &dtos.GetWalletBalanceResponse{WalletBalanceResponse: &types.WalletBalanceResponse{RealTimeBalance: probetest.Ptr("10.00"), IsCachedFallback: probetest.Ptr(true)}}, nil
}

func TestPulse(t *testing.T) {
	cases := []struct {
		name      string
		breakIt   func(d *testDeps)
		status    e2eprobe.Status
		step      string
		infra     bool
		mentioned []string // every broken read is named
	}{
		{"healthy", func(*testDeps) {}, e2eprobe.StatusPass, "", false, nil},
		{"a balance served from cache is an outage", func(d *testDeps) { d.fc.Wallet.Balance = cachedBalance }, e2eprobe.StatusFail, "wallet_balance", true, nil},
		{"both reads broken, one of them by an outage", func(d *testDeps) {
			d.fc.Subscription.GetErr = probetest.NotFound()
			d.fc.Wallet.BalanceErr = probetest.ServerError(503)
		}, e2eprobe.StatusFail, "subscription_read", true, []string{"subscription_read: ", "wallet_balance: "}},
		{"a refused read is the product's", func(d *testDeps) { d.fc.Subscription.GetErr = probetest.NotFound() }, e2eprobe.StatusFail, "subscription_read", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDeps(t)
			tc.breakIt(d)
			r := run(t, d, newPulse(d.Deps), "pulse")
			if r.Status != tc.status || r.Step != tc.step || r.Infra != tc.infra || len(r.Mismatches) != len(tc.mentioned) {
				t.Fatalf("result = %+v", r)
			}
			for i, want := range tc.mentioned {
				if !strings.HasPrefix(r.Mismatches[i], want) {
					t.Errorf("line %d = %q, want it to start with %q", i, r.Mismatches[i], want)
				}
			}
		})
	}
}

func TestPulse_SkipsAPersonaWithoutAWallet(t *testing.T) {
	d := newTestDeps(t)
	if r := run(t, d, newPulse(d.Deps), "baseline-a"); r.Status != e2eprobe.StatusSkip || r.Step != "persona" {
		t.Fatalf("result = %+v", r)
	}
}

func TestPulse_AHungReadIsCutOffAndTheOtherStillRuns(t *testing.T) {
	d := newTestDeps(t)
	d.fc.Subscription.GetHangs = true
	s := newPulse(d.Deps)
	s.callTimeout = 10 * time.Millisecond
	p, _ := d.World.Persona("pulse")
	// The run's own deadline only ends a pulse that waits for the hung read.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := s.Run(ctx, scenario.NewContext(d.Deps, p, s.Name()))
	if ctx.Err() != nil || r.Status != e2eprobe.StatusFail || r.Step != "subscription_read" || !r.Infra || len(r.Mismatches) != 0 {
		t.Fatalf("only the hung read fails, and at the call timeout: %+v (run: %v)", r, ctx.Err())
	}
}

// pages counts what reached the channel; the pulse's own pages and recoveries only.
type pages struct{ opened []time.Time }

func (p *pages) Opened(_ context.Context, inc incident.Incident, _ incident.BindingState) error {
	p.opened = append(p.opened, inc.OpenedAt)
	return nil
}
func (*pages) Reminded(context.Context, incident.Reminder) error { return nil }
func (*pages) Resolved(context.Context, incident.Incident, incident.BindingState, time.Time) error {
	return nil
}
func (*pages) Digest(context.Context, incident.Digest) error { return nil }

// TestPulse_PagesWhileAnOutageIsYoung runs the shipped suite's thresholds over
// twenty minutes of balances served from cache, too short for the default alert.
func TestPulse_PagesWhileAnOutageIsYoung(t *testing.T) {
	cases := []struct {
		name        string
		badMinutes  int
		wantPages   int
		pagedWithin time.Duration
	}{
		{"a blip of one run stays quiet", 1, 0, 0},
		{"two bad runs stay quiet", 2, 0, 0},
		{"the outage pages once, within three minutes", 20, 1, 3 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDeps(t)
			ctx := context.Background()
			channel := &pages{}
			tracker, err := incident.NewTracker(func(k incident.Key) incident.Policy {
				a := d.Suite.AlertPolicy(k.Scenario)
				return incident.Policy{AfterFailures: a.AfterFailures, AfterDuration: a.AfterDuration.Duration, SkipAfter: a.SkipAfter.Duration}
			}, incident.DefaultRollup(), channel, incident.FileStore(""), d.Deps.Now)
			if err != nil {
				t.Fatal(err)
			}
			s := newPulse(d.Deps)
			minute := func() {
				tracker.Observe(ctx, incident.Key{Scenario: "pulse", Persona: "pulse"}, run(t, d, s, "pulse"))
				tracker.Tick(ctx)
				d.advance(time.Minute)
			}
			for range 5 {
				minute()
			}
			outage := d.now
			d.fc.Wallet.Balance = cachedBalance
			for range tc.badMinutes {
				minute()
			}
			d.fc.Wallet.Balance = nil
			for range 5 {
				minute()
			}
			if len(channel.opened) != tc.wantPages {
				t.Fatalf("pages = %v, want %d", channel.opened, tc.wantPages)
			}
			if tc.wantPages > 0 && channel.opened[0].Sub(outage) > tc.pagedWithin {
				t.Errorf("paged %s into the outage, want within %s", channel.opened[0].Sub(outage), tc.pagedWithin)
			}
		})
	}
}
