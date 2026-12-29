package scenarios

import (
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
	"github.com/flexprice/go-sdk/v2/models/dtos"
	"github.com/flexprice/go-sdk/v2/models/types"
	"github.com/shopspring/decimal"
)

func fastEventFreshness(d *testDeps) *eventFreshness {
	s := newEventFreshness(d.Deps)
	s.poll = fastPoll
	return s
}

// ingestedUsage answers analytics from the events the fake received, as rows
// kept to the whole second, so a window that misses the event reads zero.
func ingestedUsage(t *testing.T, d *testDeps) func(types.GetUsageAnalyticsRequest) (*dtos.GetUsageAnalyticsResponse, error) {
	t.Helper()
	return func(req types.GetUsageAnalyticsRequest) (*dtos.GetUsageAnalyticsResponse, error) {
		total := decimal.Zero
		for _, ev := range d.fc.Event.Ingested {
			at, err := time.Parse(time.RFC3339Nano, *ev.Timestamp)
			if err != nil {
				t.Fatal(err)
			}
			row := at.Truncate(time.Second)
			if ev.ExternalCustomerID == *req.ExternalCustomerID && !row.Before(*req.StartTime) && row.Before(*req.EndTime) {
				total = total.Add(decimal.RequireFromString(ev.Properties["amount"]))
			}
		}
		item := types.UsageAnalyticItem{FeatureID: &req.FeatureIds[0], TotalUsage: probetest.Ptr(total.String())}
		return &dtos.GetUsageAnalyticsResponse{GetUsageAnalyticsResponse: &types.GetUsageAnalyticsResponse{Items: []types.UsageAnalyticItem{item}}}, nil
	}
}

func TestEventFreshness_PassesOnceTheEventIsUsage(t *testing.T) {
	d := newTestDeps(t)
	d.advance(750 * time.Millisecond)
	d.fc.Event.Analytics = ingestedUsage(t, d)
	r := run(t, d, fastEventFreshness(d), "pulse")
	if r.Status != e2eprobe.StatusPass || r.Attrs["visible_after"] == "" {
		t.Fatalf("result = %+v", r)
	}
	if len(d.fc.Event.Ingested) != 1 || len(d.fc.Event.AnalyticsRequests) != 1 {
		t.Fatalf("a healthy run costs one event and one read, got %d and %d", len(d.fc.Event.Ingested), len(d.fc.Event.AnalyticsRequests))
	}
	if req := d.fc.Event.AnalyticsRequests[0]; len(req.FeatureIds) != 1 || req.EndTime.Sub(*req.StartTime) != time.Minute {
		t.Errorf("the read must stay on one feature and one minute: %+v", req)
	}
}

func TestEventFreshness_AnEarlierEventDoesNotStandInForThisOne(t *testing.T) {
	d := newTestDeps(t)
	d.fc.Event.Analytics = ingestedUsage(t, d)
	if r := run(t, d, fastEventFreshness(d), "pulse"); r.Status != e2eprobe.StatusPass {
		t.Fatalf("setup: %+v", r)
	}
	// The consumer stalls: the API still accepts events, but only the first is ever usage.
	first := d.fc.Event.Ingested[:1:1]
	seen := d.fc.Event.Analytics
	d.fc.Event.Analytics = func(req types.GetUsageAnalyticsRequest) (*dtos.GetUsageAnalyticsResponse, error) {
		d.fc.Event.Ingested = first
		return seen(req)
	}
	d.advance(5 * time.Minute)
	r := run(t, d, fastEventFreshness(d), "pulse")
	if r.Status != e2eprobe.StatusFail || r.Step != "await_usage" || r.Infra || !strings.Contains(r.Reason, "an accepted event is not readable as usage") {
		t.Fatalf("result = %+v", r)
	}
}

func TestEventFreshness_InfraFailures(t *testing.T) {
	cases := []struct {
		name    string
		breakIt func(d *testDeps)
		step    string
	}{
		{"ingest down", func(d *testDeps) { d.fc.Event.IngestErr = probetest.ServerError(503) }, "ingest"},
		{"analytics down", func(d *testDeps) {
			d.fc.Event.Analytics = func(types.GetUsageAnalyticsRequest) (*dtos.GetUsageAnalyticsResponse, error) {
				return nil, probetest.ServerError(503)
			}
		}, "await_usage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDeps(t)
			tc.breakIt(d)
			r := run(t, d, fastEventFreshness(d), "pulse")
			if r.Status != e2eprobe.StatusFail || r.Step != tc.step || !r.Infra {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}
