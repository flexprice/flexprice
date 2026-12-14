package incident

import "testing"

func TestIdentity_WhereAndLine(t *testing.T) {
	full := Identity{Region: "staging-mumbai", Host: "api-dev.cloud.flexprice.io", TenantID: "tnt_1", EnvironmentID: "env_1"}
	if full.Where() != "staging-mumbai" || full.Line() != "tenant `tnt_1` · env `env_1`" {
		t.Errorf("full = %q / %q", full.Where(), full.Line())
	}
	hostOnly := Identity{Host: "api-dev.cloud.flexprice.io", TenantID: "tnt_1"}
	if hostOnly.Where() != "api-dev.cloud.flexprice.io" || hostOnly.Line() != "tenant `tnt_1`" {
		t.Errorf("host only = %q / %q", hostOnly.Where(), hostOnly.Line())
	}
	if (Identity{}).Where() != "" || (Identity{}).Line() != "" {
		t.Error("an unknown identity renders nothing")
	}
}
