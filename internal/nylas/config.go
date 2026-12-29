package nylas

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
)

// NewClientFromConfig returns nil without a valid configuration, so the server still starts.
func NewClientFromConfig(cfg *config.Configuration, log *logger.Logger) *Client {
	if strings.TrimSpace(cfg.Email.Nylas.APIKey) == "" {
		return nil
	}
	client, err := New(Config{APIKey: cfg.Email.Nylas.APIKey, BaseURL: cfg.Email.Nylas.BaseURL})
	if err != nil {
		log.Error(context.Background(), "nylas is configured but invalid; connected mailboxes are off", "error", err)
		return nil
	}

	// A non-https redirect URL only stops new connections (StartEmailSenderOAuth); connected mailboxes keep working.
	if redirectURL := cfg.Email.Nylas.RedirectURL; redirectURL != "" {
		if err := ValidateBaseURL(redirectURL); err != nil {
			log.Error(context.Background(), "nylas redirect_url must use https; new mailboxes cannot connect", "error", err)
		}
	}

	return client
}
