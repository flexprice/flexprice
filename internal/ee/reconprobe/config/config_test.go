package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadDefault(t *testing.T) {
	cfg, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault() unexpected error: %v", err)
	}
	if cfg.HTTP.Port != 8095 {
		t.Fatalf("expected port 8095, got %d", cfg.HTTP.Port)
	}
	if cfg.Store.MaxOpenConns != 6 || cfg.Store.Retention.EvaluationsMonths != 3 || cfg.Store.Retention.ResolvedFindingsDays != 180 {
		t.Fatalf("unexpected store defaults: %+v", cfg.Store)
	}
	if cfg.Sources.Postgres.StatementTimeout != 15*time.Second || cfg.Sources.Postgres.MaxOpenConns != 4 {
		t.Fatalf("unexpected postgres source defaults: %+v", cfg.Sources.Postgres)
	}
	if cfg.Sources.ClickHouse.MaxExecutionSeconds != 10 || cfg.Sources.ClickHouse.MaxRowsToRead != 5_000_000 {
		t.Fatalf("unexpected clickhouse defaults: %+v", cfg.Sources.ClickHouse)
	}
	if cfg.Slack.RenotifyEvery != 4*time.Hour || cfg.Slack.DailyDigestUTCHour != 9 {
		t.Fatalf("unexpected slack defaults: %+v", cfg.Slack)
	}
	wa := cfg.Checks.WalletAlerts
	if !wa.Enabled || !wa.UseWatermark || wa.Interval != 5*time.Minute || wa.Grace != 10*time.Minute || wa.Overlap != 5*time.Minute {
		t.Fatalf("unexpected wallet_alerts defaults: %+v", wa)
	}
	if wa.Alerting.AfterHitsWarning != 2 || wa.Alerting.AfterHitsCritical != 1 {
		t.Fatalf("unexpected alerting defaults: %+v", wa.Alerting)
	}
}

func TestEnvExpansionAndLiteralDollar(t *testing.T) {
	raw := `
store:
  dsn: "${RECONPROBE_STORE_DSN}"
sources:
  clickhouse:
    password: "p$ssword_literal_${CH_SUFFIX:-fallback}"
slack:
  webhook_url: "${RECONPROBE_SLACK_WEBHOOK_URL}"
  daily_digest_utc_hour: 0
`
	env := map[string]string{
		"RECONPROBE_STORE_DSN":         "postgres://user:pass@localhost:5432/reconprobe",
		"RECONPROBE_SLACK_WEBHOOK_URL": "https://hooks.slack.com/services/T/B/X",
	}
	cfg, err := LoadBytesWithLookup([]byte(raw), func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadBytesWithLookup error: %v", err)
	}
	if cfg.Store.DSN != env["RECONPROBE_STORE_DSN"] {
		t.Fatalf("expected store DSN %q, got %q", env["RECONPROBE_STORE_DSN"], cfg.Store.DSN)
	}
	if cfg.Sources.ClickHouse.Password != "p$ssword_literal_fallback" {
		t.Fatalf("expected literal $ preserved and default used, got %q", cfg.Sources.ClickHouse.Password)
	}
	if cfg.Slack.DailyDigestUTCHour != 0 {
		t.Fatalf("expected midnight UTC (0) preserved, got %d", cfg.Slack.DailyDigestUTCHour)
	}
}

func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
http:
  port: 9095
scope:
  tenant_allowlist:
    - t_canary
checks:
  wallet_alerts:
    enabled: false
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.HTTP.Port != 9095 {
		t.Fatalf("expected port 9095, got %d", cfg.HTTP.Port)
	}
	if len(cfg.Scope.TenantAllowlist) != 1 || cfg.Scope.TenantAllowlist[0] != "t_canary" {
		t.Fatalf("unexpected allowlist: %+v", cfg.Scope.TenantAllowlist)
	}
	if cfg.Checks.WalletAlerts.Enabled {
		t.Fatalf("expected wallet_alerts.enabled=false")
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantSub string
	}{
		{
			name:    "invalid port",
			yaml:    "http:\n  port: 70000\n",
			wantSub: "http.port",
		},
		{
			name:    "bot token without channel",
			yaml:    "slack:\n  bot_token: xoxb-123\n  channel: \"\"\n",
			wantSub: "slack.channel",
		},
		{
			name:    "invalid digest hour",
			yaml:    "slack:\n  daily_digest_utc_hour: 24\n",
			wantSub: "daily_digest_utc_hour",
		},
		{
			name:    "zero interval when enabled",
			yaml:    "checks:\n  wallet_alerts:\n    enabled: true\n    interval: 0s\n",
			wantSub: "checks.wallet_alerts.interval",
		},
		{
			name:    "zero retention months",
			yaml:    "store:\n  retention:\n    evaluations_months: 0\n",
			wantSub: "evaluations_months",
		},
		{
			name:    "unknown yaml field rejected",
			yaml:    "bogus_key: 123\n",
			wantSub: "decode yaml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadBytes([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %q", tc.wantSub, err.Error())
			}
		})
	}
}
