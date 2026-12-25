package e2eprobe

import (
	"strings"
	"testing"
)

func setRequired(t *testing.T) {
	t.Helper()
	t.Setenv("E2EPROBE_API_HOST", "https://api.example/v1")
	t.Setenv("E2EPROBE_API_KEY", "k")
}

func TestLoadConfig_Required(t *testing.T) {
	t.Run("missing API host", func(t *testing.T) {
		t.Setenv("E2EPROBE_API_HOST", "")
		t.Setenv("E2EPROBE_API_KEY", "k")
		if _, err := LoadConfig(); err == nil {
			t.Fatal("expected error when E2EPROBE_API_HOST missing")
		}
	})
	t.Run("missing API key without credentials", func(t *testing.T) {
		t.Setenv("E2EPROBE_API_HOST", "https://api.example/v1")
		t.Setenv("E2EPROBE_API_KEY", "")
		t.Setenv("E2EPROBE_EMAIL", "")
		t.Setenv("E2EPROBE_PASSWORD", "")
		if _, err := LoadConfig(); err == nil {
			t.Fatal("expected error when no credential source is set")
		}
	})
	t.Run("credentials replace the API key", func(t *testing.T) {
		t.Setenv("E2EPROBE_API_HOST", "https://api.example/v1")
		t.Setenv("E2EPROBE_API_KEY", "")
		t.Setenv("E2EPROBE_EMAIL", "probe@example.com")
		t.Setenv("E2EPROBE_PASSWORD", "pw12345678")
		c, err := LoadConfig()
		if err != nil || !c.NeedsBootstrap() {
			t.Fatalf("expected bootstrap config, got %+v %v", c, err)
		}
	})
	t.Run("API key wins over credentials", func(t *testing.T) {
		setRequired(t)
		t.Setenv("E2EPROBE_EMAIL", "probe@example.com")
		t.Setenv("E2EPROBE_PASSWORD", "pw12345678")
		c, err := LoadConfig()
		if err != nil || c.NeedsBootstrap() {
			t.Fatalf("explicit key must disable bootstrap: %+v %v", c, err)
		}
	})
}

func TestLoadConfig_SlackBotNeedsChannel(t *testing.T) {
	setRequired(t)
	t.Setenv("E2EPROBE_SLACK_BOT_TOKEN", "xoxb-1")
	t.Setenv("E2EPROBE_SLACK_CHANNEL", "")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("bot token without channel must fail")
	}
	t.Setenv("E2EPROBE_SLACK_CHANNEL", "C1")
	c, err := LoadConfig()
	if err != nil || c.Slack.BotToken != "xoxb-1" || c.Slack.Channel != "C1" {
		t.Fatalf("slack config = %+v %v", c.Slack, err)
	}
}

func TestLoadConfig_DryRunCannotBootstrap(t *testing.T) {
	t.Setenv("E2EPROBE_API_HOST", "https://api.example/v1")
	t.Setenv("E2EPROBE_API_KEY", "")
	t.Setenv("E2EPROBE_EMAIL", "probe@example.com")
	t.Setenv("E2EPROBE_PASSWORD", "pw12345678")
	t.Setenv("E2EPROBE_DRY_RUN", "true")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "E2EPROBE_DRY_RUN") {
		t.Fatalf("a dry run without an API key would mint a credential; err = %v", err)
	}
}
