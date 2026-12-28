package scenarios

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/probetest"
)

func fastPulseWrite(d *testDeps) *pulseWrite {
	s := newPulseWrite(d.Deps)
	s.visible = fastPoll
	return s
}

func TestPulseWrite_StampsTheCustomerAndKeepsItsTags(t *testing.T) {
	d := newTestDeps(t)
	before := maps.Clone(d.fc.Customer.Items["e2eprobe-pulse"].Metadata)
	if before["e2eprobe_cohort"] == "" || before["e2eprobe_persona"] != "pulse" {
		t.Fatalf("setup: the persona's tags = %v", before)
	}
	for range 2 {
		d.advance(5 * time.Minute)
		if r := run(t, d, fastPulseWrite(d), "pulse"); r.Status != e2eprobe.StatusPass {
			t.Fatalf("result = %+v", r)
		}
		want := maps.Clone(before)
		want[pulseStampKey] = d.now.Format(time.RFC3339Nano)
		if got := d.fc.Customer.Items["e2eprobe-pulse"].Metadata; !maps.Equal(got, want) {
			t.Fatalf("metadata = %v, want %v: losing a tag hands the persona to the janitor as an unknown customer", got, want)
		}
	}
}

func TestPulseWrite_Failures(t *testing.T) {
	cases := []struct {
		name    string
		breakIt func(d *testDeps)
		step    string
	}{
		{"reads down", func(d *testDeps) { d.fc.Customer.GetErr = probetest.ServerError(503) }, "customer_read"},
		{"writer down", func(d *testDeps) { d.fc.Customer.UpdateErr = probetest.ServerError(504) }, "customer_write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDeps(t)
			tc.breakIt(d)
			r := run(t, d, fastPulseWrite(d), "pulse")
			if r.Status != e2eprobe.StatusFail || r.Step != tc.step || !r.Infra {
				t.Fatalf("result = %+v", r)
			}
		})
	}
}

func TestPulseWrite_AWriteReadersNeverSeeFails(t *testing.T) {
	d := newTestDeps(t)
	d.fc.Customer.HideUpdates = true
	r := run(t, d, fastPulseWrite(d), "pulse")
	if r.Status != e2eprobe.StatusFail || r.Step != "read_back" || r.Infra || !strings.Contains(r.Reason, "a committed customer update is not readable") {
		t.Fatalf("result = %+v", r)
	}
}
