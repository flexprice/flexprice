package sources

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/reconprobe/config"
	enumspb "go.temporal.io/api/enums/v1"
)

func TestScopeAllowsTenant(t *testing.T) {
	tests := []struct {
		name   string
		scope  Scope
		tenant string
		want   bool
	}{
		{
			name:   "empty scope allows all",
			scope:  Scope{},
			tenant: "t_acme",
			want:   true,
		},
		{
			name:   "allowlist permits listed tenant",
			scope:  Scope{TenantAllowlist: []string{"t_acme", "t_beta"}},
			tenant: "t_acme",
			want:   true,
		},
		{
			name:   "allowlist blocks unlisted tenant",
			scope:  Scope{TenantAllowlist: []string{"t_acme"}},
			tenant: "t_other",
			want:   false,
		},
		{
			name:   "excludelist overrides allowlist",
			scope:  Scope{TenantAllowlist: []string{"t_acme"}, TenantExcludelist: []string{"t_acme"}},
			tenant: "t_acme",
			want:   false,
		},
		{
			name:   "excludelist blocks only listed tenant",
			scope:  Scope{TenantExcludelist: []string{"t_bad"}},
			tenant: "t_good",
			want:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.scope.AllowsTenant(tc.tenant); got != tc.want {
				t.Fatalf("AllowsTenant(%q) = %v, want %v", tc.tenant, got, tc.want)
			}
		})
	}
}

func TestOpenEmptyBundle(t *testing.T) {
	scope := Scope{TenantAllowlist: []string{"t_canary"}}
	b, err := Open(config.SourcesConfig{}, scope, nil)
	if err != nil {
		t.Fatalf("Open empty config: %v", err)
	}
	defer func() {
		if err := b.Close(); err != nil {
			t.Fatalf("Close empty bundle: %v", err)
		}
	}()

	if b.HasPostgres() || b.HasClickHouse() || b.HasTemporal() || b.HasAny() {
		t.Fatalf("expected no sources configured on empty bundle")
	}
	if !b.Scope().AllowsTenant("t_canary") || b.Scope().AllowsTenant("t_other") {
		t.Fatalf("unexpected bundle scope: %+v", b.Scope())
	}

	ctx := context.Background()
	if err := b.Ping(ctx); err != nil {
		t.Fatalf("Ping on empty bundle should succeed, got %v", err)
	}

	now := time.Now().UTC()
	if _, err := b.ListEnvAlertConfigs(ctx, scope); !errors.Is(err, ErrPostgresNotConfigured) {
		t.Fatalf("ListEnvAlertConfigs err = %v, want ErrPostgresNotConfigured", err)
	}
	if _, err := b.ListDebitedWallets(ctx, nil, now, now, nil, 10); !errors.Is(err, ErrPostgresNotConfigured) {
		t.Fatalf("ListDebitedWallets err = %v, want ErrPostgresNotConfigured", err)
	}
	if _, err := b.GetLatestAlertLogs(ctx, nil, nil, "low_credit_balance"); !errors.Is(err, ErrPostgresNotConfigured) {
		t.Fatalf("GetLatestAlertLogs err = %v, want ErrPostgresNotConfigured", err)
	}
	if _, err := b.ListAlertLogs(ctx, scope, now, now, nil, 10); !errors.Is(err, ErrPostgresNotConfigured) {
		t.Fatalf("ListAlertLogs err = %v, want ErrPostgresNotConfigured", err)
	}
	if _, err := b.ListSystemEventsForEntities(ctx, nil, nil, nil, now, now); !errors.Is(err, ErrPostgresNotConfigured) {
		t.Fatalf("ListSystemEventsForEntities err = %v, want ErrPostgresNotConfigured", err)
	}
	if _, err := b.MapExternalCustomersWithPrepaidWallets(ctx, nil, nil); !errors.Is(err, ErrPostgresNotConfigured) {
		t.Fatalf("MapExternalCustomersWithPrepaidWallets err = %v, want ErrPostgresNotConfigured", err)
	}
	if _, err := b.ListActiveUsageCustomers(ctx, nil, now, now, 10); !errors.Is(err, ErrClickHouseNotConfigured) {
		t.Fatalf("ListActiveUsageCustomers err = %v, want ErrClickHouseNotConfigured", err)
	}
	if _, err := b.ListUsageAlertWorkflows(ctx, now); !errors.Is(err, ErrTemporalNotConfigured) {
		t.Fatalf("ListUsageAlertWorkflows err = %v, want ErrTemporalNotConfigured", err)
	}
}

func TestOpenClickHouseInvalidDatabase(t *testing.T) {
	_, err := OpenClickHouse(config.ClickHouseSourceConfig{
		Addr:     "127.0.0.1:9000",
		Database: "flexprice; DROP TABLE meter_usage",
	})
	if err == nil {
		t.Fatal("expected error for invalid ClickHouse database name")
	}
}

func TestClickHouseOptionsTLSAndMemoryLimit(t *testing.T) {
	falseVal := false
	trueVal := true
	tests := []struct {
		name    string
		addr    string
		tls     *bool
		wantTLS bool
	}{
		{"default nil enables TLS even on port 9000", "ch.internal:9000", nil, true},
		{"default nil enables TLS on port 443", "ch-lb.internal:443", nil, true},
		{"explicit true enables TLS", "ch.internal:9000", &trueVal, true},
		{"explicit false disables TLS", "ch.internal:9000", &falseVal, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := buildClickHouseOptions(config.ClickHouseSourceConfig{
				Addr: tt.addr,
				TLS:  tt.tls,
			})
			if err != nil {
				t.Fatalf("buildClickHouseOptions: %v", err)
			}
			if (opts.TLS != nil) != tt.wantTLS {
				t.Fatalf("TLS enabled = %v, want %v", opts.TLS != nil, tt.wantTLS)
			}
			if got := opts.Settings["max_memory_usage"]; got != uint64(90)<<30 {
				t.Fatalf("max_memory_usage = %v, want %d", got, uint64(90)<<30)
			}
		})
	}
}

func TestCeilUnixMilli(t *testing.T) {
	base := time.Date(2026, 12, 16, 0, 0, 0, 500_000_000, time.UTC)
	tests := []struct {
		name string
		in   time.Time
		want int64
	}{
		{"aligned stays", base, base.UnixMilli()},
		{"sub-millisecond rounds up", base.Add(500 * time.Microsecond), base.UnixMilli() + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ceilUnixMilli(tt.in); got != tt.want {
				t.Fatalf("ceilUnixMilli = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestHelpers(t *testing.T) {
	cfg := EnvAlertConfig{TenantID: "t1", EnvironmentID: "e1"}
	te := cfg.TenantEnv()
	if te.TenantID != "t1" || te.EnvironmentID != "e1" {
		t.Fatalf("TenantEnv() = %+v", te)
	}
	if te.Key() != "t1\x00e1" {
		t.Fatalf("Key() = %q", te.Key())
	}
	if got := ExternalCustomerKey("t1", "e1", "ext_123"); got != "t1\x00e1\x00ext_123" {
		t.Fatalf("ExternalCustomerKey = %q", got)
	}

	tenants, envs := splitTenantEnvs([]TenantEnv{
		{TenantID: "t1", EnvironmentID: "e1"},
		{TenantID: "t1", EnvironmentID: "e1"},
		{TenantID: "t2", EnvironmentID: "e2"},
	})
	if len(tenants) != 2 || len(envs) != 2 || tenants[0] != "t1" || envs[0] != "e1" || tenants[1] != "t2" || envs[1] != "e2" {
		t.Fatalf("splitTenantEnvs pairs mismatch: tenants=%v envs=%v", tenants, envs)
	}

	if s, err := decodeAlertSettings(nil); err != nil || s != nil {
		t.Fatalf("decodeAlertSettings(nil) = (%+v, %v)", s, err)
	}
	if s, err := decodeAlertSettings([]byte(`null`)); err != nil || s != nil {
		t.Fatalf("decodeAlertSettings(null) = (%+v, %v)", s, err)
	}
	if s, err := decodeAlertSettings([]byte(`{}`)); err != nil || s != nil {
		t.Fatalf("decodeAlertSettings({}) = (%+v, %v)", s, err)
	}
	s, err := decodeAlertSettings([]byte(`{"alert_enabled":true,"critical":{"threshold":"10","condition":"below"}}`))
	if err != nil || s == nil || s.AlertEnabled == nil || !*s.AlertEnabled || s.Critical == nil {
		t.Fatalf("decodeAlertSettings valid = (%+v, %v)", s, err)
	}

	if u, err := decodeUsageAlertConfig([]byte(`{}`)); err != nil || u != nil {
		t.Fatalf("decodeUsageAlertConfig({}) = (%+v, %v)", u, err)
	}
	u, err := decodeUsageAlertConfig([]byte(`{"schedule_delay_seconds":120,"stale_after_seconds":900}`))
	if err != nil || u == nil || u.ScheduleDelaySeconds != 120 || u.StaleAfterSeconds != 900 {
		t.Fatalf("decodeUsageAlertConfig valid = (%+v, %v)", u, err)
	}

	if got := mapWorkflowStatus(enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED); got != WorkflowStatusCompleted {
		t.Fatalf("mapWorkflowStatus(COMPLETED) = %q", got)
	}
	if got := mapWorkflowStatus(enumspb.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW); got != WorkflowStatusContinuedAsNew {
		t.Fatalf("mapWorkflowStatus(CONTINUED_AS_NEW) = %q", got)
	}
	if got := mapWorkflowStatus(enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED); got != WorkflowStatusUnknown {
		t.Fatalf("mapWorkflowStatus(UNSPECIFIED) = %q", got)
	}

	if _, err := OpenTemporal(config.TemporalSourceConfig{Enabled: true, Address: "localhost:7233", PageSize: math.MaxInt32 + 1}, nil); err == nil {
		t.Fatalf("expected OpenTemporal to reject page_size > math.MaxInt32")
	}
}
