package config

import (
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
)

// TestSAMLConfigValidate covers the boot-time gate. The alternative to failing
// here is worse than a crash: an empty or relative base URL produces SP metadata
// whose endpoints an identity provider cannot call, and the failure then
// surfaces much later as an audience mismatch on every assertion.
func TestSAMLConfigValidate(t *testing.T) {
	valid := SAMLConfig{
		Enabled:      true,
		BaseURL:      "https://billing.example.com",
		DashboardURL: "https://app.example.com/auth/callback",
	}

	if err := valid.validate(); err != nil {
		t.Fatalf("a complete https configuration must pass: %v", err)
	}

	// Nothing is enforced while the feature is off, so a deployment that does
	// not offer SSO cannot be taken down by any of this.
	if err := (SAMLConfig{}).validate(); err != nil {
		t.Errorf("a disabled configuration must not be validated: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*SAMLConfig)
		want   string
	}{
		{"base url empty", func(c *SAMLConfig) { c.BaseURL = "" }, "base_url is required"},
		{"base url relative", func(c *SAMLConfig) { c.BaseURL = "/v1" }, "absolute URL"},
		{"base url plaintext", func(c *SAMLConfig) { c.BaseURL = "http://billing.example.com" }, "https"},
		{"dashboard url empty", func(c *SAMLConfig) { c.DashboardURL = "" }, "dashboard_url is required"},
		{"dashboard url relative", func(c *SAMLConfig) { c.DashboardURL = "/auth/callback" }, "absolute URL"},
		{"dashboard url plaintext", func(c *SAMLConfig) { c.DashboardURL = "http://app.example.com" }, "https"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)
			err := cfg.validate()
			if err == nil {
				t.Fatalf("expected rejection mentioning %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}

	// Loopback keeps plain http: it never leaves the machine, and it is how this
	// is developed against a local identity provider.
	for _, host := range []string{"http://localhost:8080", "http://127.0.0.1:8080"} {
		cfg := valid
		cfg.BaseURL = host
		cfg.DashboardURL = host + "/auth/callback"
		if err := cfg.validate(); err != nil {
			t.Errorf("loopback %s must be allowed for local development: %v", host, err)
		}
	}
}

// TestValidateSAMLDependencies pins the Redis requirement. SAML keeps its
// outstanding login requests there so a login begun on one replica can be
// completed on another; without it a multi-replica deployment fails most logins
// at random, which looks like an identity provider fault.
func TestValidateSAMLDependencies(t *testing.T) {
	withRedis := Configuration{}
	withRedis.Auth.SAML.Enabled = true
	withRedis.Auth.Secret = "a-real-signing-secret-at-least-32b!"
	withRedis.Cache.Enabled = true
	withRedis.Cache.Redis.Enabled = true

	if err := withRedis.validateSAMLDependencies(); err != nil {
		t.Fatalf("SAML with Redis available must start: %v", err)
	}

	for _, tc := range []struct {
		name         string
		cache, redis bool
	}{
		{"cache disabled entirely", false, true},
		{"redis cache disabled", true, false},
		{"neither", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := withRedis
			cfg.Cache.Enabled = tc.cache
			cfg.Cache.Redis.Enabled = tc.redis
			if err := cfg.validateSAMLDependencies(); err == nil {
				t.Error("SAML must not start without Redis")
			}
		})
	}

	// A deployment that does not offer SAML is unaffected.
	off := Configuration{}
	if err := off.validateSAMLDependencies(); err != nil {
		t.Errorf("a non-SAML deployment must not require Redis: %v", err)
	}
}

// TestValidateSAMLDependenciesRequiresSigningSecret pins the signing secret as a
// hard requirement whenever SSO is on.
//
// auth.secret is the HMAC key for the SSO token. An empty key still produces a
// verifiable signature, so a deployment that boots without one accepts a token
// anybody can mint: the forger names any user in any tenant and the middleware
// then loads that user and grants their roles. validateSecrets does not cover
// this — it is warn-only, and checks auth.secret only under the Flexprice
// provider, so a Supabase deployment with SSO enabled and no secret started
// silently.
//
// The check is scoped to SAML being enabled, so it cannot take down a
// deployment that does not offer SSO — the same reasoning that keeps the rest
// of the secret validation warn-only.
func TestValidateSAMLDependenciesRequiresSigningSecret(t *testing.T) {
	base := Configuration{}
	base.Auth.SAML.Enabled = true
	base.Cache.Enabled = true
	base.Cache.Redis.Enabled = true

	for _, secret := range []string{"", "   ", "\t"} {
		cfg := base
		cfg.Auth.Secret = secret
		if err := cfg.validateSAMLDependencies(); err == nil {
			t.Errorf("SAML must not start with a blank auth.secret (%q)", secret)
		}
	}

	cfg := base
	cfg.Auth.Secret = "a-real-signing-secret-at-least-32b!"
	if err := cfg.validateSAMLDependencies(); err != nil {
		t.Errorf("SAML with a signing secret must start: %v", err)
	}

	// A deployment that does not offer SSO is unaffected, even with no secret.
	off := Configuration{}
	if err := off.validateSAMLDependencies(); err != nil {
		t.Errorf("a non-SAML deployment must not require a signing secret: %v", err)
	}
}

func TestReportsConfig_Enabled(t *testing.T) {
	assert.False(t, ReportsConfig{}.Enabled())
	assert.False(t, ReportsConfig{Database: "d"}.Enabled())
	assert.False(t, ReportsConfig{Username: "u"}.Enabled())
	assert.True(t, ReportsConfig{Database: "d", Username: "u"}.Enabled())
}

func TestBillingConfig_IsSelfBillingEnabled(t *testing.T) {
	full := BillingConfig{
		Enabled:       true,
		Region:        "us",
		APIHost:       "https://api.flexprice.io/v1",
		APIKey:        "sk",
		DefaultPlanID: "plan_1",
		DashboardURL:  "https://us.app.flexprice.io",
	}
	with := func(mut func(*BillingConfig)) BillingConfig {
		c := full
		mut(&c)
		return c
	}

	tests := []struct {
		name string
		cfg  BillingConfig
		want bool
	}{
		{"complete", full, true},
		{"disabled", with(func(c *BillingConfig) { c.Enabled = false }), false},
		{"no host", with(func(c *BillingConfig) { c.APIHost = "" }), false},
		{"no key", with(func(c *BillingConfig) { c.APIKey = "" }), false},
		{"no region", with(func(c *BillingConfig) { c.Region = "" }), false},
		{"no plan", with(func(c *BillingConfig) { c.DefaultPlanID = "" }), false},
		{"no dashboard", with(func(c *BillingConfig) { c.DashboardURL = "" }), false},
		{"plain http host", with(func(c *BillingConfig) { c.APIHost = "http://api.flexprice.io/v1" }), false},
		{"relative host", with(func(c *BillingConfig) { c.APIHost = "api.flexprice.io/v1" }), false},
		{"http localhost", with(func(c *BillingConfig) { c.APIHost = "http://localhost:8080/v1" }), true},
		{"http 127.0.0.1", with(func(c *BillingConfig) { c.APIHost = "http://127.0.0.1:8080/v1" }), true},
		{"http ::1", with(func(c *BillingConfig) { c.APIHost = "http://[::1]:8080/v1" }), true},
		{"explicit provider", with(func(c *BillingConfig) { c.PaymentProvider = types.CheckoutPaymentProviderRazorpay }), true},
		{"moyasar provider", with(func(c *BillingConfig) { c.PaymentProvider = types.CheckoutPaymentProviderMoyasar }), true},
		{"unknown provider", with(func(c *BillingConfig) { c.PaymentProvider = "paypal" }), false},
		{"legacy only", BillingConfig{TenantID: "t_billing", EnvironmentID: "env"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cfg.IsSelfBillingEnabled())
		})
	}
}

func TestBillingConfig_CheckoutProvider(t *testing.T) {
	assert.Equal(t, types.CheckoutPaymentProviderStripe, BillingConfig{}.CheckoutProvider())
	assert.Equal(t, types.CheckoutPaymentProviderChargebee, BillingConfig{PaymentProvider: types.CheckoutPaymentProviderChargebee}.CheckoutProvider())
}

func TestBillingConfig_UsageLookback(t *testing.T) {
	tests := []struct {
		name  string
		hours int
		want  time.Duration
	}{
		{"unset_defaults_to_6h", 0, 6 * time.Hour},
		{"configured", 12, 12 * time.Hour},
		{"negative_defaults_to_6h", -1, 6 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, BillingConfig{UsageLookbackHours: tt.hours}.UsageLookback())
		})
	}
}

func TestBillingConfig_IsBillingTenant(t *testing.T) {
	assert.True(t, BillingConfig{TenantID: "t_b"}.IsBillingTenant("t_b"))
	assert.False(t, BillingConfig{}.IsBillingTenant(""))
	assert.False(t, BillingConfig{TenantID: "t_b"}.IsBillingTenant("t_x"))
}

func TestBillingConfig_TenantScope(t *testing.T) {
	tests := []struct {
		name         string
		cfg          BillingConfig
		tenantID     string
		billingScope string
		wantMatch    bool
		wantBills    bool
	}{
		{"unscoped_matches_unscoped", BillingConfig{}, "t1", "", true, true},
		{"unscoped_rejects_scoped", BillingConfig{}, "t1", "partner", false, false},
		{"scoped_matches_same_scope", BillingConfig{TenantScope: "partner"}, "t1", "partner", true, true},
		{"scoped_trims_whitespace", BillingConfig{TenantScope: " partner "}, "t1", "partner", true, true},
		{"scoped_rejects_unscoped", BillingConfig{TenantScope: "partner"}, "t1", "", false, false},
		{"scoped_rejects_other_scope", BillingConfig{TenantScope: "partner"}, "t1", "other", false, false},
		{"billing_tenant_excluded_even_when_scope_matches", BillingConfig{TenantID: "t_b", TenantScope: "partner"}, "t_b", "partner", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantMatch, tt.cfg.MatchesTenantScope(tt.billingScope))
			assert.Equal(t, tt.wantBills, tt.cfg.BillsTenant(tt.tenantID, tt.billingScope))
		})
	}
}

func TestBillingConfig_ValidateTenantScope(t *testing.T) {
	tests := []struct {
		name    string
		scope   string
		wantErr bool
	}{
		{"empty_ok", "", false},
		{"max_ascii_ok", strings.Repeat("a", maxTenantScopeLength), false},
		{"over_max_ascii_rejected", strings.Repeat("a", maxTenantScopeLength+1), true},
		{"max_runes_ok", strings.Repeat("é", maxTenantScopeLength), false},
		{"over_max_runes_rejected", strings.Repeat("é", maxTenantScopeLength+1), true},
		{"whitespace_trimmed_before_limit", " " + strings.Repeat("a", maxTenantScopeLength) + " ", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := BillingConfig{TenantScope: tt.scope}.validateTenantScope()
			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}

func TestBillingTenantScope_FromEnv(t *testing.T) {
	t.Setenv("FLEXPRICE_BILLING_TENANT_SCOPE", "partner")

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	assert.Equal(t, "partner", cfg.Billing.TenantScope)
}

func TestBillingConfig_HasSecureZapierWebhookURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"https://hooks.zapier.com/hooks/catch/1/abc/", true},
		{"http://hooks.zapier.com/hooks/catch/1/abc/", false},
		{"http://localhost:8080/hook", true},
		{"http://127.0.0.1:8080/hook", true},
		{"", false},
		{"not a url", false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			assert.Equal(t, tt.want, BillingConfig{ZapierWebhookURL: tt.url}.HasSecureZapierWebhookURL())
		})
	}
}

// TestBillingPlanIDs_FromEnv proves a comma-separated FLEXPRICE_BILLING_PLAN_IDS becomes the list of offered plans.
func TestBillingPlanIDs_FromEnv(t *testing.T) {
	t.Setenv("FLEXPRICE_BILLING_ENABLED", "true")
	t.Setenv("FLEXPRICE_BILLING_DEFAULT_PLAN_ID", "plan_1")
	t.Setenv("FLEXPRICE_BILLING_PLAN_IDS", "plan_1,plan_2")

	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	assert.Equal(t, []string{"plan_1", "plan_2"}, cfg.Billing.PlanIDs)
	assert.Equal(t, "plan_1", cfg.Billing.DefaultPlanID)
}

func TestValidateEmail(t *testing.T) {
	resend := Configuration{}
	resend.Email.Enabled = true
	resend.Email.Provider = "resend"
	resend.Email.Resend.APIKey = "re_key"
	resend.Email.Resend.WebhookSecret = "whsec_secret"
	resend.Email.RegionTag = "us"
	resend.Email.SenderDomain = "mail.flexprice.io"
	resend.Email.SenderLocalPart = "invoices"
	assert.NoError(t, resend.validateEmail())

	for name, clear := range map[string]func(*Configuration){
		"no api key":        func(c *Configuration) { c.Email.Resend.APIKey = "" },
		"no webhook secret": func(c *Configuration) { c.Email.Resend.WebhookSecret = " " },
		"no region tag":     func(c *Configuration) { c.Email.RegionTag = "" },
		"no sender domain":  func(c *Configuration) { c.Email.SenderDomain = "" },
		"unknown provider":  func(c *Configuration) { c.Email.Provider = "sendgrid" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := resend
			clear(&cfg)
			assert.Error(t, cfg.validateEmail())
		})
	}

	local := Configuration{}
	local.Email.Enabled = true
	local.Email.Provider = "local"
	local.Email.SenderDomain = "mail.flexprice.io"
	local.Email.SenderLocalPart = "invoices"
	t.Setenv("FLEXPRICE_ALLOW_INSECURE_DEFAULTS", "")
	assert.Error(t, local.validateEmail(), "local provider must not start outside local runs")
	t.Setenv("FLEXPRICE_ALLOW_INSECURE_DEFAULTS", "true")
	assert.NoError(t, local.validateEmail())

	// email.enabled without a provider leaves customer emails off and requires nothing.
	off := Configuration{}
	off.Email.Enabled = true
	assert.NoError(t, off.validateEmail())
}

// Shadow tenants keep the usage rollup current like enabled tenants.
func TestUsageRollupTenants(t *testing.T) {
	c := UsageRollupConfig{Enabled: true, EnabledTenants: []string{"t_on"}, ShadowTenants: []string{"t_shadow"}}

	for tenantID, want := range map[string]bool{"t_on": true, "t_shadow": true, "t_off": false} {
		assert.Equal(t, want, c.IsEnabledForTenant(tenantID), tenantID)
	}
	assert.Equal(t, []string{"t_on", "t_shadow"}, c.Tenants())
	assert.True(t, UsageRollupConfig{Enabled: true, ShadowTenants: []string{"t_shadow"}}.IsEnabledForAnyTenant(), "shadow alone needs dedup too")

	c.Enabled = false
	assert.False(t, c.IsEnabledForTenant("t_on") || c.IsEnabledForTenant("t_shadow"), "the master switch turns all off")
}

func TestUsageRollupCutoff(t *testing.T) {
	tests := []struct {
		name string
		cfg  UsageRollupConfig
		now  time.Time
		want time.Time
	}{
		{"just after the grace moves the cutoff", UsageRollupConfig{}, time.Date(2026, 11, 18, 13, 10, 0, 0, time.UTC), time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)},
		{"inside the grace keeps the previous hour", UsageRollupConfig{}, time.Date(2026, 11, 18, 13, 9, 59, 0, time.UTC), time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC)},
		{"non-UTC input is normalised", UsageRollupConfig{}, time.Date(2026, 11, 18, 18, 40, 0, 0, time.FixedZone("IST", 5*3600+1800)), time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)},
		{"configured windows override the defaults", UsageRollupConfig{LateWindow: time.Hour, CutoffGrace: 20 * time.Minute}, time.Date(2026, 11, 18, 13, 20, 0, 0, time.UTC), time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.want.Equal(tt.cfg.Cutoff(tt.now)), "got %s", tt.cfg.Cutoff(tt.now))
		})
	}
}

func TestDeduplicationTTL(t *testing.T) {
	tests := []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{"unset falls back", 0, 24 * time.Hour},
		{"negative falls back", -time.Minute, 24 * time.Hour},
		{"override honored", 30 * time.Minute, 30 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, MeterUsageTrackingConfig{RedisDeduplicationTTL: tt.ttl}.DeduplicationTTL())
			assert.Equal(t, tt.want, BulkMeterUsageTrackingConfig{RedisDeduplicationTTL: tt.ttl}.DeduplicationTTL())
		})
	}
}

func TestValidateUsageRollupWindows(t *testing.T) {
	cfg := &Configuration{}
	cfg.UsageRollup = UsageRollupConfig{Enabled: true, EnabledTenants: []string{"tenant_1"}}
	cfg.MeterUsageTracking.RedisDeduplicationEnabled = true
	cfg.BulkMeterUsageTracking.RedisDeduplicationEnabled = true
	assert.NoError(t, cfg.ValidateUsageRollup(), "defaults are valid")

	cfg.UsageRollup.LateWindow = 5 * time.Hour
	assert.Error(t, cfg.ValidateUsageRollup(), "a 6h TTL cannot cover a 5h late window")

	cfg.UsageRollup.HourlyUsageTTL = 8 * time.Hour
	assert.NoError(t, cfg.ValidateUsageRollup())

	cfg.MeterUsageTracking.RedisDeduplicationEnabled = false
	assert.NoError(t, cfg.ValidateUsageRollup(), "dedup off is warned about, not refused")
}

func TestDeduplicationTTLFromYAMLAndEnv(t *testing.T) {
	cfg, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	assert.Equal(t, 24*time.Hour, cfg.MeterUsageTracking.DeduplicationTTL())
	assert.Equal(t, 24*time.Hour, cfg.BulkMeterUsageTracking.DeduplicationTTL())

	t.Setenv("FLEXPRICE_BULK_METER_USAGE_TRACKING_REDIS_DEDUPLICATION_TTL", "15m")
	t.Setenv("FLEXPRICE_METER_USAGE_TRACKING_REDIS_DEDUPLICATION_TTL", "2h")
	cfg, err = NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() error: %v", err)
	}
	assert.Equal(t, 15*time.Minute, cfg.BulkMeterUsageTracking.DeduplicationTTL())
	assert.Equal(t, 2*time.Hour, cfg.MeterUsageTracking.DeduplicationTTL())
}

func TestExportEmailAvailable(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		provider string
		from     string
		exports  string
		baseURL  string
		redis    bool
		want     bool
		sender   string
	}{
		{"all set", true, "resend", "a@b.co", "", "https://app", true, true, "a@b.co"},
		{"local provider", true, "local", "a@b.co", "", "https://app", true, true, "a@b.co"},
		{"disabled", false, "resend", "a@b.co", "", "https://app", true, false, "a@b.co"},
		{"no provider", true, "", "a@b.co", "", "https://app", true, false, "a@b.co"},
		{"no from", true, "resend", "", "", "https://app", true, false, ""},
		{"exports from wins", true, "resend", "a@b.co", "Flexprice <exports@mail.b.co>", "https://app", true, true, "Flexprice <exports@mail.b.co>"},
		{"exports from without email from", true, "resend", "", "exports@mail.b.co", "https://app", true, true, "exports@mail.b.co"},
		{"no base url", true, "resend", "a@b.co", "", "", true, false, "a@b.co"},
		{"no redis cache", true, "resend", "a@b.co", "", "https://app", false, false, "a@b.co"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Configuration{
				Email:   EmailConfig{Enabled: tt.enabled, Provider: tt.provider, FromAddress: tt.from},
				Exports: ExportsConfig{ConsoleBaseURL: tt.baseURL, FromAddress: tt.exports},
				Cache:   CacheConfig{Enabled: tt.redis, Redis: RedisCacheConfig{Enabled: tt.redis}},
			}
			if got := c.ExportEmailAvailable(); got != tt.want {
				t.Errorf("got %v want %v", got, tt.want)
			}
			if got := c.ExportEmailSender(); got != tt.sender {
				t.Errorf("sender got %q want %q", got, tt.sender)
			}
		})
	}
}

func TestBillingConfig_TrialCurrency(t *testing.T) {
	assert.Equal(t, "usd", BillingConfig{}.TrialCurrency())
	assert.Equal(t, "sar", BillingConfig{Currency: "SAR"}.TrialCurrency())
}

func TestBillingConfig_ValidateCurrency(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		provider types.CheckoutPaymentProvider
		currency string
		wantErr  bool
	}{
		{name: "moyasar with sar is accepted", enabled: true, provider: types.CheckoutPaymentProviderMoyasar, currency: "sar"},
		{name: "moyasar with upper case SAR is accepted", enabled: true, provider: types.CheckoutPaymentProviderMoyasar, currency: "SAR"},
		{name: "moyasar with usd is rejected", enabled: true, provider: types.CheckoutPaymentProviderMoyasar, currency: "usd", wantErr: true},
		{name: "moyasar with no currency falls back to usd and is rejected", enabled: true, provider: types.CheckoutPaymentProviderMoyasar, wantErr: true},
		{name: "stripe with usd is accepted", enabled: true, provider: types.CheckoutPaymentProviderStripe, currency: "usd"},
		{name: "moyasar with usd is ignored when self-billing is off", provider: types.CheckoutPaymentProviderMoyasar, currency: "usd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := BillingConfig{Enabled: tt.enabled, PaymentProvider: tt.provider, Currency: tt.currency}.validateCurrency()
			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}
