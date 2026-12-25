package scenarios

import (
	"errors"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/billingmatrix"
)

// rejectRaw fails every raw call, so each picked scenario errors at its first request.
func rejectRaw(d *testDeps) {
	d.fc.RawOps.DoFn = func(string, string, any, any) error { return errors.New("api unavailable") }
}

func TestBillingMatrix_ReportsFailedScenariosAsMismatches(t *testing.T) {
	d := newTestDeps(t)
	rejectRaw(d)
	r := run(t, d, newBillingMatrix(billingmatrix.FamilyOpening), "")
	if r.Status != e2eprobe.StatusFail || r.Step != "billing_matrix_opening" || len(r.Mismatches) != 3 {
		t.Fatalf("result = %+v", r)
	}
	failed := strings.Split(r.Attrs["failed_scenarios"], ",")
	if r.Attrs["failed_scenarios"] == "" || len(failed) != 3 {
		t.Fatalf("failed_scenarios = %q", r.Attrs["failed_scenarios"])
	}
	for i, m := range r.Mismatches {
		if !strings.HasPrefix(m, failed[i]+": ") || !strings.Contains(m, "api unavailable") {
			t.Errorf("mismatch %d = %q, want one line for %s", i, m, failed[i])
		}
	}
	if r.Attrs["detail"] == "" || len(r.Attrs["detail"]) > 2000 {
		t.Errorf("detail = %q", r.Attrs["detail"])
	}
	if len(d.fc.RawOps.Calls) == 0 {
		t.Error("scenarios never reached the API")
	}
}
