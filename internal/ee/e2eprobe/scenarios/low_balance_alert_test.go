package scenarios

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/inbox"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
	"github.com/flexprice/go-sdk/v2/models/dtos"
	"github.com/flexprice/go-sdk/v2/models/types"
)

// fastLowBalanceAlert shortens the webhook wait so a miss costs milliseconds.
func fastLowBalanceAlert(d *testDeps) *lowBalanceAlert {
	s := newLowBalanceAlert(d.Deps)
	s.webhookWait = 20 * time.Millisecond
	return s
}

func TestLowBalanceAlert_PassesWhenWebhookArrives(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	// The drive's usage has already been charged against the $30 balance.
	d.fc.Wallet.Debit(canary.WalletID(), "35.00")
	d.Inbox.Record(inbox.Event{ReceivedAt: d.now.Add(time.Second), EventType: "wallet.ongoing_balance.dropped", WalletID: canary.WalletID()})
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusPass {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Event.Ingested) != 1 {
		t.Fatalf("events = %+v", d.fc.Event.Ingested)
	}
	ev := d.fc.Event.Ingested[0]
	// A $30 canary needs 3200 units to cross critical, below the 3500 minimum.
	if ev.EventName != "e2eprobe_sum_commit" || ev.ExternalCustomerID != canary.ExternalID() || ev.Properties["amount"] != "3500" || ev.Properties["e2eprobe_role"] != "alert-canary" {
		t.Errorf("event = %+v", ev)
	}
	if ev.EventID == nil || *ev.EventID != canary.ExternalID()+"-alert-"+strconv.FormatInt(testNow.Unix(), 10) {
		t.Errorf("event id = %v", ev.EventID)
	}
	if ev.Timestamp == nil || *ev.Timestamp != testNow.Format(time.RFC3339Nano) {
		t.Errorf("event timestamp = %v, want the scenario clock", ev.Timestamp)
	}
	if r.Attrs["webhook_at"] == "" || r.Attrs["wallet_id"] != canary.WalletID() || r.Attrs["drive_units"] != "3500" || r.Attrs["refilled_to"] != "30.00" {
		t.Errorf("attrs = %v", r.Attrs)
	}
	if len(d.fc.Alert.Queries) != 0 {
		t.Errorf("a delivered webhook needs no alert log lookup, got %d queries", len(d.fc.Alert.Queries))
	}
	if n := len(d.fc.Wallet.TopUps); n == 0 || d.fc.Wallet.TopUps[n-1] != (probetest.TopUp{WalletID: canary.WalletID(), Amount: "35.00"}) {
		t.Errorf("the canary must be refilled by its deficit after the drop: %+v", d.fc.Wallet.TopUps)
	}
}

func TestLowBalanceAlert_DoesNotOverfundAFullCanary(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	d.Inbox.Record(inbox.Event{ReceivedAt: d.now.Add(time.Second), EventType: "wallet.ongoing_balance.dropped", WalletID: canary.WalletID()})
	topUps := len(d.fc.Wallet.TopUps)
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusPass || r.Attrs["refilled_to"] != "30.00" {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Wallet.TopUps) != topUps {
		t.Errorf("a canary still at its declared balance must not be credited again: %+v", d.fc.Wallet.TopUps)
	}
}

func TestLowBalanceAlert_CachedBalanceIsInfra(t *testing.T) {
	d := newTestDeps(t)
	d.fc.Wallet.Balance = func(string) (*dtos.GetWalletBalanceResponse, error) {
		return &dtos.GetWalletBalanceResponse{WalletBalanceResponse: &types.WalletBalanceResponse{RealTimeBalance: probetest.Ptr("30.00"), IsCachedFallback: probetest.Ptr(true)}}, nil
	}
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusFail || r.Step != "balance" || !r.Infra {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Event.Ingested) != 0 {
		t.Error("a cached balance must not size a drive")
	}
}

func TestLowBalanceAlert_AttributesMissingWebhookToDeliveryWhenAlertLogged(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	// Other webhooks do arrive, so a missing one is a delivery problem.
	d.Inbox.Record(inbox.Event{ReceivedAt: d.now.Add(-time.Hour), EventType: "customer.created", CustomerID: "cust_9"})
	d.fc.Alert.Logs = []e2eprobe.AlertLog{{ID: "al_1", EntityType: "wallet", EntityID: canary.WalletID(), CreatedAt: d.now.Add(time.Second)}}
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusFail || r.Step != "webhook_not_delivered" || r.Infra {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Alert.Queries) != 1 {
		t.Fatalf("queries = %+v", d.fc.Alert.Queries)
	}
	q := d.fc.Alert.Queries[0]
	if q.EntityType == nil || *q.EntityType != types.AlertEntityTypeWallet || q.EntityID == nil || *q.EntityID != canary.WalletID() || q.StartTime == nil || !q.StartTime.Equal(testNow) {
		t.Errorf("query = %+v", q)
	}
}

func TestLowBalanceAlert_AttributesToAlertPipelineWhenNoLog(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	// A delivery from an earlier cycle must not satisfy this run's wait.
	d.Inbox.Record(inbox.Event{ReceivedAt: d.now.Add(-time.Minute), EventType: "wallet.ongoing_balance.dropped", WalletID: canary.WalletID()})
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusFail || r.Step != "alert_not_fired" || r.Infra {
		t.Fatalf("result = %+v", r)
	}
	if !strings.Contains(r.Reason, "no low-balance alert was raised within 20ms") {
		t.Errorf("reason = %q", r.Reason)
	}
}

func TestLowBalanceAlert_RefillsFirstWhenLeftInAlarm(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	d.fc.Wallet.AlertStates[canary.WalletID()] = types.AlertStateInAlarm
	d.fc.Wallet.Debit(canary.WalletID(), "40.00")
	d.Inbox.Record(inbox.Event{ReceivedAt: d.now.Add(time.Second), EventType: "wallet.ongoing_balance.dropped", WalletID: canary.WalletID()})
	topUps := len(d.fc.Wallet.TopUps)
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusPass || r.Attrs["refilled_first"] != "yes" || r.Attrs["alert_state"] != "in_alarm" || r.Attrs["refilled_to"] != "30.00" {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Wallet.TopUps) != topUps+1 || d.fc.Wallet.TopUps[topUps] != (probetest.TopUp{WalletID: canary.WalletID(), Amount: "40.00"}) {
		t.Errorf("a canary left in alarm is restored to its declared balance before the drive, and nothing is added after it: %+v", d.fc.Wallet.TopUps)
	}
	if len(d.fc.Event.Ingested) != 1 {
		t.Error("the drive still happens after the first refill")
	}
}

func TestLowBalanceAlert_RefillsEvenWhenTheWebhookNeverComes(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	d.fc.Wallet.Debit(canary.WalletID(), "35.00")
	topUps := len(d.fc.Wallet.TopUps)
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusFail || r.Step != "alert_not_fired" {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Wallet.TopUps) != topUps+1 || d.fc.Wallet.TopUps[topUps].WalletID != canary.WalletID() {
		t.Errorf("a missed alert must not leave the canary drained: %+v", d.fc.Wallet.TopUps)
	}
}

func TestLowBalanceAlert_SkipsOnThresholdGap(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	w := d.fc.Wallet.Items[canary.WalletID()]
	w.AlertSettings = nil
	d.fc.Wallet.Items[canary.WalletID()] = w
	if err := d.World.Provision(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusSkip || r.Step != "alerts" || !strings.Contains(r.Reason, "thresholds") {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Event.Ingested) != 0 {
		t.Error("a persona with an alerts gap must not be driven")
	}
}

func TestLowBalanceAlert_InfraErrorIsFail(t *testing.T) {
	d := newTestDeps(t)
	d.fc.Alert.Err = probetest.ServerError(503)
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusFail || r.Step != "alert_logs" || !r.Infra {
		t.Fatalf("result = %+v", r)
	}
}

func TestComputeDriveUnits(t *testing.T) {
	tests := []struct {
		balance string
		want    int
	}{
		{"", 3500},
		{"abc", 3500},
		{"0", 3500},
		{"-5.00", 3500},
		{"0.001", 3500},
		{"30.00", 3500}, // 3000 + 200 is under the minimum
		{"33.00", 3500}, // exactly the minimum
		{"33.01", 3501}, // ceil(3301) + 200
		{" 657.70 ", 65970},
		{"99998.00", 10_000_000}, // exactly the cap
		{"1000000", 10_000_000},  // capped
	}
	for _, tc := range tests {
		if got := computeDriveUnits(tc.balance); got != tc.want {
			t.Errorf("computeDriveUnits(%q) = %d, want %d", tc.balance, got, tc.want)
		}
	}
}

func TestLowBalanceAlert_SkipsDeliveryCheckWhileNoWebhookHasEverArrived(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	d.fc.Alert.Logs = []e2eprobe.AlertLog{{ID: "al_1", EntityType: "wallet", EntityID: canary.WalletID(), CreatedAt: d.now.Add(time.Second)}}
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusSkip || !r.Setup || r.Step != "webhook" || !strings.Contains(r.Reason, "alert raised") || !strings.Contains(r.Reason, "webhook-wiring") {
		t.Fatalf("with an empty inbox the alert fired but delivery cannot be judged: %+v", r)
	}
	if !d.Inbox.FirstDue().Equal(testNow) {
		t.Fatalf("the raised alert owed a webhook from the drive on, so webhook-wiring can judge the silence: %s", d.Inbox.FirstDue())
	}
	if n := len(d.fc.Wallet.TopUps); n == 0 {
		t.Error("the canary must still be refilled")
	}
}

func TestLowBalanceAlert_OwnsTheWiringNeedWhenNoScenarioReportsIt(t *testing.T) {
	d := newTestDeps(t)
	canary, _ := d.World.Persona("alert-canary")
	kept := d.Suite.Scenarios[:0]
	for _, sc := range d.Suite.Scenarios {
		if sc.Name != "webhook-wiring" {
			kept = append(kept, sc)
		}
	}
	d.Suite.Scenarios = kept
	d.fc.Alert.Logs = []e2eprobe.AlertLog{{ID: "al_1", EntityType: "wallet", EntityID: canary.WalletID(), CreatedAt: d.now.Add(time.Second)}}
	r := run(t, d, fastLowBalanceAlert(d), "alert-canary")
	if r.Status != e2eprobe.StatusFail || !r.Setup || r.Step != "webhook_not_delivered" || !strings.Contains(r.Reason, "/webhook") {
		t.Fatalf("without webhook-wiring in the suite this scenario reports the setup need itself: %+v", r)
	}
}
