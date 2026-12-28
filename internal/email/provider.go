package email

import (
	"context"
	"net/http"
	"strings"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/local"
	"github.com/flexprice/flexprice/internal/email/nylas"
	"github.com/flexprice/flexprice/internal/email/resend"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// The provider types live in emailtypes so backends can implement them without importing this package.
type (
	Provider      = emailtypes.Provider
	OutboundEmail = emailtypes.OutboundEmail
	Attachment    = emailtypes.Attachment
	SendResult    = emailtypes.SendResult
	DeliveryEvent = emailtypes.DeliveryEvent
)

// NewProvider builds the email provider named by email.provider. With customer emails off it
// returns a provider that sends nothing and accepts no delivery events.
func NewProvider(cfg *config.Configuration, log *logger.Logger) (Provider, error) {
	if !cfg.Email.IsProviderConfigured() {
		return disabled{}, nil
	}
	switch types.EmailProvider(cfg.Email.Provider) {
	case types.EmailProviderResend:
		return resend.New(resend.Config{
			APIKey:        cfg.Email.Resend.APIKey,
			WebhookSecret: cfg.Email.Resend.WebhookSecret,
		})
	case types.EmailProviderLocal:
		return local.New(log), nil
	default:
		return nil, ierr.NewErrorf("unsupported email provider: %s", cfg.Email.Provider).
			WithHint("Set email.provider to resend or local").
			Mark(ierr.ErrValidation)
	}
}

// NewNylasClient builds the client connected mailboxes use. Without a valid Nylas configuration it returns nil, so
// mailbox operations report that Nylas is not configured while the rest of the server still starts.
func NewNylasClient(cfg *config.Configuration, log *logger.Logger) *nylas.Client {
	if strings.TrimSpace(cfg.Email.Nylas.APIKey) == "" {
		return nil
	}
	client, err := nylas.New(nylas.Config{APIKey: cfg.Email.Nylas.APIKey, BaseURL: cfg.Email.Nylas.BaseURL})
	if err != nil {
		log.Error(context.Background(), "nylas is configured but invalid; connected mailboxes are off", "error", err)
		return nil
	}

	// A redirect URL that is not https stops only new mailboxes connecting (StartEmailSenderOAuth refuses it). The
	// client is still returned, so mailboxes already connected keep sending, reading replies and revoking their
	// grant when removed.
	if redirectURL := cfg.Email.Nylas.RedirectURL; redirectURL != "" {
		if err := nylas.ValidateBaseURL(redirectURL); err != nil {
			log.Error(context.Background(), "nylas redirect_url must use https; new mailboxes cannot connect", "error", err)
		}
	}

	return client
}

type disabled struct{}

func (disabled) Name() types.EmailProvider {
	return ""
}

func (disabled) Send(context.Context, OutboundEmail) (SendResult, error) {
	return SendResult{}, errDisabled()
}

func (disabled) ParseEvents(context.Context, []byte, http.Header) ([]DeliveryEvent, error) {
	return nil, errDisabled()
}

func errDisabled() error {
	return ierr.NewError("customer emails are disabled").
		WithHint("Emails to customers are not enabled in this deployment").
		Mark(ierr.ErrInvalidOperation)
}
