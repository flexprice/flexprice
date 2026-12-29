package nylas

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
)

// NewClientFromConfig builds the client connected mailboxes use. Without a valid Nylas configuration it returns nil, so
// mailbox operations report that Nylas is not configured while the rest of the server still starts.
func NewClientFromConfig(cfg *config.Configuration, log *logger.Logger) *Client {
	if strings.TrimSpace(cfg.Email.Nylas.APIKey) == "" {
		return nil
	}

	client, err := New(Config{APIKey: cfg.Email.Nylas.APIKey, BaseURL: cfg.Email.Nylas.BaseURL})
	if err != nil {
		log.Error(context.Background(), "nylas is configured but invalid; connected mailboxes are off", "error", err)
		return nil
	}

	// Nylas sends the authorization code and state to the redirect URL in the browser, so that hop may not be plain
	// HTTP. Checked once here rather than on every sign-in.
	if redirectURL := cfg.Email.Nylas.RedirectURL; redirectURL != "" {
		if err := ValidateBaseURL(redirectURL); err != nil {
			log.Error(context.Background(), "nylas redirect_url must use https; connected mailboxes are off", "error", err)
			return nil
		}
	}

	return client
}
