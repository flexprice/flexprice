package config

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
)

func TestResolveServiceName(t *testing.T) {
	cases := []struct {
		mode     types.RunMode
		override string
		want     string
	}{
		{types.ModeAPI, "", "flexprice-api"},
		{types.ModeConsumer, "", "flexprice-consumer"},
		{types.ModeTemporalWorker, "", "flexprice-temporal-worker"},
		{types.ModeAPI, "flexprice-analytics", "flexprice-analytics"},
	}
	for _, tc := range cases {
		cfg := &Configuration{Deployment: DeploymentConfig{Mode: tc.mode}, Otel: OtelConfig{ServiceName: tc.override}}
		if got := cfg.Otel.ResolveServiceName(cfg); got != tc.want {
			t.Errorf("mode=%s override=%q: got %q, want %q", tc.mode, tc.override, got, tc.want)
		}
	}
}
