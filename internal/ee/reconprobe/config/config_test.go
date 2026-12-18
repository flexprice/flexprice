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
			name:    "oversized max batch size",
			yaml:    "checks:\n  wallet_alerts:\n    max_batch_size: 9223372036854775807\n",
			wantSub: "max_batch_size",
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

func TestEnvExpansionSpecialCharsAndEdgeYAML(t *testing.T) {
	// Secret containing double quotes, colons, backslashes, and hash must not break YAML parsing.
	raw := `
store:
  dsn: "${RECONPROBE_STORE_DSN}"
`
	secretDSN := `postgres://user:p"a\s:s#1@localhost:5432/reconprobe?sslmode=require`
	cfg, err := LoadBytesWithLookup([]byte(raw), func(k string) (string, bool) {
		if k == "RECONPROBE_STORE_DSN" {
			return secretDSN, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("expected quoted secret DSN to parse cleanly, got %v", err)
	}
	if cfg.Store.DSN != secretDSN {
		t.Fatalf("expected DSN %q, got %q", secretDSN, cfg.Store.DSN)
	}

	// An explicit !!str tag keeps the expanded value a string even when it looks like null.
	for _, tc := range []struct{ name, pass, want string }{
		{"null stays a string", "null", "null"},
		{"plain value", "abc", "abc"},
	} {
		cfg, err = LoadBytesWithLookup([]byte("store:\n  dsn: !!str ${PASS}\n"), func(k string) (string, bool) {
			return tc.pass, k == "PASS"
		})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if cfg.Store.DSN != tc.want {
			t.Fatalf("%s: expected dsn %q, got %q", tc.name, tc.want, cfg.Store.DSN)
		}
	}

	// Comment-only YAML yields defaults cleanly instead of failing with io.EOF.
	cfg, err = LoadBytesWithLookup([]byte("# defaults only\n# nothing configured\n"), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("expected comment-only YAML to succeed, got %v", err)
	}
	if cfg.HTTP.Port != 8095 {
		t.Fatalf("expected default port 8095, got %d", cfg.HTTP.Port)
	}

	// Multi-document YAML must be rejected instead of silently ignoring later documents.
	if _, err := LoadBytesWithLookup([]byte("{}\n---\nhttp:\n  port: 9095\n"), func(string) (string, bool) { return "", false }); err == nil || !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Fatalf("expected multiple YAML documents error, got %v", err)
	}

	// Plaintext http:// Slack webhook URL must be rejected when bot_token is empty.
	if _, err := LoadBytesWithLookup([]byte("slack:\n  webhook_url: http://hooks.slack.com/services/T/B/X\n"), func(string) (string, bool) { return "", false }); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected https webhook validation error, got %v", err)
	}

	// Trailing whitespace/newline in Slack webhook URL (e.g. YAML literal block or secret)
	// must be normalized on load so runtime HTTP requests do not reject control characters.
	cfgTrim, err := LoadBytesWithLookup([]byte("slack:\n  webhook_url: |\n    https://hooks.slack.com/services/T/B/X\n"), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("unexpected error loading multiline webhook_url: %v", err)
	}
	if cfgTrim.Slack.WebhookURL != "https://hooks.slack.com/services/T/B/X" {
		t.Fatalf("expected trimmed webhook_url, got %q", cfgTrim.Slack.WebhookURL)
	}
}

func TestScopeListRejectsEmptyOrNullExpandedEntries(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		env     map[string]string
		wantErr bool
		wantLen int
	}{
		{
			name:    "unset env var in allowlist rejected",
			yaml:    "scope:\n  tenant_allowlist:\n    - ${TENANT}\n",
			wantErr: true,
		},
		{
			name:    "unset env var in excludelist rejected",
			yaml:    "scope:\n  tenant_excludelist:\n    - ${TENANT}\n",
			wantErr: true,
		},
		{
			name:    "explicit null in allowlist rejected",
			yaml:    "scope:\n  tenant_allowlist:\n    - null\n",
			wantErr: true,
		},
		{
			name:    "explicit quoted empty string rejected",
			yaml:    "scope:\n  tenant_allowlist:\n    - \"\"\n",
			wantErr: true,
		},
		{
			name:    "explicit empty list allowed",
			yaml:    "scope:\n  tenant_allowlist: []\n",
			wantErr: false,
			wantLen: 0,
		},
		{
			name:    "populated env var allowed",
			yaml:    "scope:\n  tenant_allowlist:\n    - ${TENANT}\n",
			env:     map[string]string{"TENANT": "t_canary"},
			wantErr: false,
			wantLen: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadBytesWithLookup([]byte(tt.yaml), func(k string) (string, bool) {
				v, ok := tt.env[k]
				return v, ok
			})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got cfg.Scope=%+v", cfg.Scope)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(cfg.Scope.TenantAllowlist) != tt.wantLen {
				t.Fatalf("len(TenantAllowlist) = %d, want %d", len(cfg.Scope.TenantAllowlist), tt.wantLen)
			}
		})
	}
}

func TestValidateRejectsNonFiniteOvershootLimits(t *testing.T) {
	for _, yamlCfg := range []string{
		"checks:\n  wallet_alerts:\n    sla:\n      max_overshoot_currency: .inf\n",
		"checks:\n  wallet_alerts:\n    sla:\n      max_overshoot_currency: .nan\n",
		"checks:\n  wallet_alerts:\n    sla:\n      max_overshoot_percent: .inf\n",
		"checks:\n  wallet_alerts:\n    sla:\n      max_overshoot_percent: -.inf\n",
	} {
		if _, err := LoadBytesWithLookup([]byte(yamlCfg), func(string) (string, bool) { return "", false }); err == nil {
			t.Fatalf("expected validation error for %q", yamlCfg)
		}
	}
}
