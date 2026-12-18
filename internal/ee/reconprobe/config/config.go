package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const maxBatchSizeLimit = 1_000_000

//go:embed default.yaml
var defaultYAML []byte

// Config is the top-level reconprobe configuration matching ERD §8.2.
type Config struct {
	HTTP    HTTPConfig    `yaml:"http"`
	Store   StoreConfig   `yaml:"store"`
	Sources SourcesConfig `yaml:"sources"`
	Scope   ScopeConfig   `yaml:"scope"`
	Slack   SlackConfig   `yaml:"slack"`
	Checks  ChecksConfig  `yaml:"checks"`
}

type HTTPConfig struct {
	Port int `yaml:"port"`
}

type StoreConfig struct {
	DSN          string          `yaml:"dsn"`
	MaxOpenConns int             `yaml:"max_open_conns"`
	Retention    RetentionConfig `yaml:"retention"`
}

type RetentionConfig struct {
	EvaluationsMonths    int `yaml:"evaluations_months"`
	ResolvedFindingsDays int `yaml:"resolved_findings_days"`
}

type SourcesConfig struct {
	Postgres   PostgresSourceConfig   `yaml:"postgres"`
	ClickHouse ClickHouseSourceConfig `yaml:"clickhouse"`
	Temporal   TemporalSourceConfig   `yaml:"temporal"`
}

type PostgresSourceConfig struct {
	DSN              string        `yaml:"dsn"`
	StatementTimeout time.Duration `yaml:"statement_timeout"`
	MaxOpenConns     int           `yaml:"max_open_conns"`
}

type ClickHouseSourceConfig struct {
	Addr                string `yaml:"addr"`
	Database            string `yaml:"database"`
	Username            string `yaml:"username"`
	Password            string `yaml:"password"`
	TLS                 *bool  `yaml:"tls"`
	MaxExecutionSeconds int    `yaml:"max_execution_seconds"`
	MaxRowsToRead       uint64 `yaml:"max_rows_to_read"`
}

type TemporalSourceConfig struct {
	Enabled   bool   `yaml:"enabled"`
	Address   string `yaml:"address"`
	Namespace string `yaml:"namespace"`
	PageSize  int    `yaml:"page_size"`
}

type ScopeConfig struct {
	TenantAllowlist   []string `yaml:"tenant_allowlist"`
	TenantExcludelist []string `yaml:"tenant_excludelist"`
}

type SlackConfig struct {
	WebhookURL          string        `yaml:"webhook_url"`
	BotToken            string        `yaml:"bot_token"`
	Channel             string        `yaml:"channel"`
	RenotifyEvery       time.Duration `yaml:"renotify_every"`
	DailyDigestUTCHour  int           `yaml:"daily_digest_utc_hour"`
	InfraErrorThreshold int           `yaml:"infra_error_threshold"`
}

type ChecksConfig struct {
	WalletAlerts WalletAlertsCheckConfig `yaml:"wallet_alerts"`
}

type AlertingConfig struct {
	AfterHitsWarning  int `yaml:"after_hits_warning"`
	AfterHitsCritical int `yaml:"after_hits_critical"`
}

type WalletAlertsSLAConfig struct {
	WorkflowDelayBuffer  time.Duration `yaml:"workflow_delay_buffer"`
	MaxWorkflowLag       time.Duration `yaml:"max_workflow_lag"`
	MaxDeliveryLag       time.Duration `yaml:"max_delivery_lag"`
	MaxDeliveryFailures  int           `yaml:"max_delivery_failures"`
	MaxOvershootCurrency float64       `yaml:"max_overshoot_currency"`
	MaxOvershootPercent  float64       `yaml:"max_overshoot_percent"`
}

type WalletAlertsCheckConfig struct {
	Enabled            bool                  `yaml:"enabled"`
	UseWatermark       bool                  `yaml:"use_watermark"`
	Interval           time.Duration         `yaml:"interval"`
	Grace              time.Duration         `yaml:"grace"`
	Overlap            time.Duration         `yaml:"overlap"`
	Timeout            time.Duration         `yaml:"timeout"`
	MaxCatchupSpan     time.Duration         `yaml:"max_catchup_span"`
	InitialLookback    time.Duration         `yaml:"initial_lookback"`
	MaxBatchSize       int                   `yaml:"max_batch_size"`
	UsageAlertsEnabled bool                  `yaml:"usage_alerts_enabled"`
	SLA                WalletAlertsSLAConfig `yaml:"sla"`
	Alerting           AlertingConfig        `yaml:"alerting"`
}

// Default returns a Config populated with sensible defaults matching default.yaml.
func Default() *Config {
	return &Config{
		HTTP: HTTPConfig{
			Port: 8095,
		},
		Store: StoreConfig{
			MaxOpenConns: 6,
			Retention: RetentionConfig{
				EvaluationsMonths:    3,
				ResolvedFindingsDays: 180,
			},
		},
		Sources: SourcesConfig{
			Postgres: PostgresSourceConfig{
				StatementTimeout: 15 * time.Second,
				MaxOpenConns:     4,
			},
			ClickHouse: ClickHouseSourceConfig{
				MaxExecutionSeconds: 10,
				MaxRowsToRead:       5_000_000,
			},
			Temporal: TemporalSourceConfig{
				Enabled:  true,
				PageSize: 1000,
			},
		},
		Slack: SlackConfig{
			Channel:             "#billing-recon-alerts",
			RenotifyEvery:       4 * time.Hour,
			DailyDigestUTCHour:  9,
			InfraErrorThreshold: 3,
		},
		Checks: ChecksConfig{
			WalletAlerts: WalletAlertsCheckConfig{
				Enabled:            true,
				UseWatermark:       true,
				Interval:           5 * time.Minute,
				Grace:              10 * time.Minute,
				Overlap:            5 * time.Minute,
				Timeout:            2 * time.Minute,
				MaxCatchupSpan:     2 * time.Hour,
				InitialLookback:    15 * time.Minute,
				MaxBatchSize:       1000,
				UsageAlertsEnabled: true,
				SLA: WalletAlertsSLAConfig{
					WorkflowDelayBuffer:  5 * time.Minute,
					MaxWorkflowLag:       20 * time.Minute,
					MaxDeliveryLag:       15 * time.Minute,
					MaxDeliveryFailures:  5,
					MaxOvershootCurrency: 10.00,
					MaxOvershootPercent:  10.0,
				},
				Alerting: AlertingConfig{
					AfterHitsWarning:  2,
					AfterHitsCritical: 1,
				},
			},
		},
	}
}

// LoadDefault parses the embedded default.yaml with environment variable expansion.
func LoadDefault() (*Config, error) {
	return LoadBytes(defaultYAML)
}

// Load reads a YAML config file, expands ${ENV_VAR} references, applies defaults,
// and validates the result. If path is empty, the embedded default.yaml is loaded.
func Load(path string) (*Config, error) {
	if strings.TrimSpace(path) == "" {
		return LoadDefault()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %q: %w", path, err)
	}
	return LoadBytes(raw)
}

// LoadBytes parses YAML bytes on top of Default(), expanding ${VAR} and
// ${VAR:-default} expressions from the process environment.
func LoadBytes(raw []byte) (*Config, error) {
	return LoadBytesWithLookup(raw, os.LookupEnv)
}

// LoadBytesWithLookup parses YAML bytes with a custom environment lookup function.
// Environment placeholders (${VAR} and ${VAR:-default}) are expanded on YAML scalar
// values after parsing so secrets containing quotes or YAML syntax cannot break decoding.
func LoadBytesWithLookup(raw []byte, lookup func(string) (string, bool)) (*Config, error) {
	cfg := Default()

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			if err := cfg.Validate(); err != nil {
				return nil, err
			}
			return cfg, nil
		}
		return nil, fmt.Errorf("config: decode yaml: %w", err)
	}

	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("config: decode yaml: multiple YAML documents are not supported")
		}
		return nil, fmt.Errorf("config: decode yaml: %w", err)
	}

	expandYAMLNode(&doc, lookup)
	if err := validateExpandedScopeNodes(&doc); err != nil {
		return nil, err
	}
	marshaled, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("config: marshal expanded yaml: %w", err)
	}

	strictDec := yaml.NewDecoder(bytes.NewReader(marshaled))
	strictDec.KnownFields(true)
	if err := strictDec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: decode yaml: %w", err)
	}
	// Normalize webhook URL once after decoding so trailing newlines (e.g. YAML
	// literal blocks or secret values) do not pass Validate and fail http.NewRequest.
	cfg.Slack.WebhookURL = strings.TrimSpace(cfg.Slack.WebhookURL)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func expandYAMLNode(n *yaml.Node, lookup func(string) (string, bool)) {
	if n == nil {
		return
	}
	if n.Kind == yaml.ScalarNode && (n.Tag == "" || n.Tag == "!!str") {
		if strings.Contains(n.Value, "${") {
			originalStyle := n.Style
			n.Value = expandEnvBraced(n.Value, lookup)
			if originalStyle&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.TaggedStyle) != 0 {
				n.Tag = "!!str"
			} else {
				n.Tag = ""
			}
		}
	}
	for _, child := range n.Content {
		expandYAMLNode(child, lookup)
	}
}

func validateExpandedScopeNodes(doc *yaml.Node) error {
	root := doc
	if root != nil && root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	scopeNode := mappingValue(root, "scope")
	if scopeNode == nil || scopeNode.Kind != yaml.MappingNode {
		return nil
	}
	for _, field := range []string{"tenant_allowlist", "tenant_excludelist"} {
		seq := mappingValue(scopeNode, field)
		if seq == nil || seq.Kind != yaml.SequenceNode {
			continue
		}
		for i, item := range seq.Content {
			if item.Kind != yaml.ScalarNode {
				continue
			}
			isNull := item.Tag == "!!null" || (item.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) == 0 && isYAMLNull(item.Value))
			if isNull || strings.TrimSpace(item.Value) == "" {
				return fmt.Errorf("config validation failed: scope.%s[%d] must not be empty or null", field, i)
			}
		}
	}
	return nil
}

func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func isYAMLNull(v string) bool {
	switch strings.TrimSpace(v) {
	case "", "~", "null", "Null", "NULL":
		return true
	default:
		return false
	}
}

// envBracedRe matches ${VAR} and ${VAR:-default} without touching bare $ signs
// that may appear in passwords or DSNs.
var envBracedRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

func expandEnvBraced(input string, lookup func(string) (string, bool)) string {
	return envBracedRe.ReplaceAllStringFunc(input, func(match string) string {
		parts := envBracedRe.FindStringSubmatch(match)
		if len(parts) < 2 {
			return match
		}
		if val, ok := lookup(parts[1]); ok && val != "" {
			return val
		}
		if len(parts) >= 3 && strings.Contains(match, ":-") {
			return parts[2]
		}
		return ""
	})
}

// Validate checks structural validity of all configuration sections.
func (c *Config) Validate() error {
	var errs []error

	if c.HTTP.Port < 1 || c.HTTP.Port > 65535 {
		errs = append(errs, fmt.Errorf("http.port must be between 1 and 65535, got %d", c.HTTP.Port))
	}
	if c.Store.MaxOpenConns < 1 {
		errs = append(errs, fmt.Errorf("store.max_open_conns must be >= 1, got %d", c.Store.MaxOpenConns))
	}
	if c.Store.Retention.EvaluationsMonths < 1 {
		errs = append(errs, fmt.Errorf("store.retention.evaluations_months must be >= 1, got %d", c.Store.Retention.EvaluationsMonths))
	}
	if c.Store.Retention.ResolvedFindingsDays < 1 {
		errs = append(errs, fmt.Errorf("store.retention.resolved_findings_days must be >= 1, got %d", c.Store.Retention.ResolvedFindingsDays))
	}
	if c.Sources.Postgres.StatementTimeout <= 0 {
		errs = append(errs, fmt.Errorf("sources.postgres.statement_timeout must be > 0, got %s", c.Sources.Postgres.StatementTimeout))
	}
	if c.Sources.Postgres.MaxOpenConns < 1 {
		errs = append(errs, fmt.Errorf("sources.postgres.max_open_conns must be >= 1, got %d", c.Sources.Postgres.MaxOpenConns))
	}
	if c.Sources.ClickHouse.MaxExecutionSeconds < 1 {
		errs = append(errs, fmt.Errorf("sources.clickhouse.max_execution_seconds must be >= 1, got %d", c.Sources.ClickHouse.MaxExecutionSeconds))
	}
	if c.Sources.Temporal.PageSize < 1 || c.Sources.Temporal.PageSize > math.MaxInt32 {
		errs = append(errs, fmt.Errorf("sources.temporal.page_size must be between 1 and %d, got %d", math.MaxInt32, c.Sources.Temporal.PageSize))
	}
	if c.Slack.BotToken != "" && strings.TrimSpace(c.Slack.Channel) == "" {
		errs = append(errs, errors.New("slack.channel is required when slack.bot_token is set"))
	}
	if c.Slack.BotToken == "" && strings.TrimSpace(c.Slack.WebhookURL) != "" && !strings.HasPrefix(strings.TrimSpace(c.Slack.WebhookURL), "https://") {
		errs = append(errs, errors.New("slack.webhook_url must use https when slack.bot_token is not set"))
	}
	if c.Slack.RenotifyEvery <= 0 {
		errs = append(errs, fmt.Errorf("slack.renotify_every must be > 0, got %s", c.Slack.RenotifyEvery))
	}
	if c.Slack.DailyDigestUTCHour < -1 || c.Slack.DailyDigestUTCHour > 23 {
		errs = append(errs, fmt.Errorf("slack.daily_digest_utc_hour must be between -1 (disabled) and 23, got %d", c.Slack.DailyDigestUTCHour))
	}
	if c.Slack.InfraErrorThreshold < 1 {
		errs = append(errs, fmt.Errorf("slack.infra_error_threshold must be >= 1, got %d", c.Slack.InfraErrorThreshold))
	}

	for i, id := range c.Scope.TenantAllowlist {
		if strings.TrimSpace(id) == "" {
			errs = append(errs, fmt.Errorf("scope.tenant_allowlist[%d] must not be empty", i))
		}
	}
	for i, id := range c.Scope.TenantExcludelist {
		if strings.TrimSpace(id) == "" {
			errs = append(errs, fmt.Errorf("scope.tenant_excludelist[%d] must not be empty", i))
		}
	}

	wa := c.Checks.WalletAlerts
	if wa.Enabled {
		if wa.Interval <= 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.interval must be > 0, got %s", wa.Interval))
		}
		if wa.Timeout <= 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.timeout must be > 0, got %s", wa.Timeout))
		}
		if wa.Grace < 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.grace must be >= 0, got %s", wa.Grace))
		}
		if wa.Overlap < 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.overlap must be >= 0, got %s", wa.Overlap))
		}
		if wa.UseWatermark && wa.MaxCatchupSpan <= 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.max_catchup_span must be > 0 when use_watermark is true, got %s", wa.MaxCatchupSpan))
		}
		if wa.InitialLookback < 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.initial_lookback must be >= 0, got %s", wa.InitialLookback))
		}
		if wa.MaxBatchSize < 1 || wa.MaxBatchSize > maxBatchSizeLimit {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.max_batch_size must be between 1 and %d, got %d", maxBatchSizeLimit, wa.MaxBatchSize))
		}
		if wa.SLA.MaxDeliveryFailures < 1 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.sla.max_delivery_failures must be >= 1, got %d", wa.SLA.MaxDeliveryFailures))
		}
		if math.IsNaN(wa.SLA.MaxOvershootCurrency) || math.IsInf(wa.SLA.MaxOvershootCurrency, 0) || wa.SLA.MaxOvershootCurrency < 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.sla.max_overshoot_currency must be finite and >= 0, got %v", wa.SLA.MaxOvershootCurrency))
		}
		if math.IsNaN(wa.SLA.MaxOvershootPercent) || math.IsInf(wa.SLA.MaxOvershootPercent, 0) || wa.SLA.MaxOvershootPercent < 0 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.sla.max_overshoot_percent must be finite and >= 0, got %v", wa.SLA.MaxOvershootPercent))
		}
		if wa.Alerting.AfterHitsWarning < 1 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.alerting.after_hits_warning must be >= 1, got %d", wa.Alerting.AfterHitsWarning))
		}
		if wa.Alerting.AfterHitsCritical < 1 {
			errs = append(errs, fmt.Errorf("checks.wallet_alerts.alerting.after_hits_critical must be >= 1, got %d", wa.Alerting.AfterHitsCritical))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("config validation failed: %w", errors.Join(errs...))
	}
	return nil
}
