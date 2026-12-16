package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

type OpenRouterClient interface {
	Complete(ctx context.Context, req *Request) (*Response, error)
	DefaultModel() string
	IsConfigured() bool
}

// Client speaks the chat completions API to OpenRouter or, when ai.provider is openai, to OpenAI.
type Client struct {
	provider   types.AIProvider
	config     config.OpenRouterConfig
	httpClient httpclient.Client
	logger     *logger.Logger
}

// NewClient returns the client of the configured AI provider, OpenRouter unless ai.provider is openai. Every AI caller
// gets it, so the setting switches them all.
func NewClient(cfg *config.Configuration, logger *logger.Logger) OpenRouterClient {
	var orConfig config.OpenRouterConfig
	provider := types.AIProviderOpenRouter
	if cfg != nil {
		orConfig = cfg.OpenRouter
		if cfg.AI.Provider == types.AIProviderOpenAI {
			provider = types.AIProviderOpenAI
			orConfig = config.OpenRouterConfig{
				APIKey: cfg.OpenAI.APIKey, BaseURL: cfg.OpenAI.BaseURL, Model: cfg.OpenAI.Model, TimeoutSeconds: cfg.OpenAI.TimeoutSeconds,
			}
		}
	}
	timeout := defaultTimeout
	if orConfig.TimeoutSeconds > 0 {
		timeout = time.Duration(orConfig.TimeoutSeconds) * time.Second
	}
	c := newClient(orConfig, httpclient.NewProviderClientWithTimeout(timeout, logger, string(provider)), logger)
	c.provider = provider
	return c
}

func newClient(cfg config.OpenRouterConfig, httpClient httpclient.Client, logger *logger.Logger) *Client {
	return &Client{provider: types.AIProviderOpenRouter, config: cfg, httpClient: httpClient, logger: logger}
}

func (c *Client) Complete(ctx context.Context, req *Request) (*Response, error) {
	if req == nil || strings.TrimSpace(req.Model) == "" {
		return nil, ierr.NewError("model is required").
			WithHint("No AI model was selected").
			Mark(ierr.ErrValidation)
	}
	c.applyDefaults(req)

	var resp completionResponse
	if err := c.doRequest(ctx, http.MethodPost, chatCompletionsEndpoint, req, &resp); err != nil {
		return nil, err
	}
	return resp.toResponse()
}

func (c *Client) DefaultModel() string {
	return strings.TrimSpace(c.config.Model)
}

func (c *Client) IsConfigured() bool {
	return strings.TrimSpace(c.config.APIKey) != ""
}

func (c *Client) applyDefaults(req *Request) {
	// OpenAI names its models without the vendor prefix OpenRouter uses, and has no provider routing.
	if c.provider == types.AIProviderOpenAI {
		req.Model = strings.TrimPrefix(req.Model, openAIModelPrefix)
		req.Provider = nil
		return
	}
	if req.Provider == nil {
		req.Provider = c.privacyProvider(c.config.ZDR, c.config.DataCollection)
	}
}

func (c *Client) baseURL() string {
	if u := strings.TrimRight(strings.TrimSpace(c.config.BaseURL), "/"); u != "" {
		return u
	}
	if c.provider == types.AIProviderOpenAI {
		return defaultOpenAIBaseURL
	}
	return defaultBaseURL
}

func (c *Client) doRequest(ctx context.Context, method, endpoint string, body any, out any) error {
	apiKey := strings.TrimSpace(c.config.APIKey)
	if apiKey == "" {
		return ierr.NewErrorf("%s api key not configured", c.provider).
			WithHint("AI features are not configured on this server").
			Mark(ierr.ErrServiceUnavailable)
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Could not build the AI request").
			Mark(ierr.ErrInternal)
	}

	resp, err := c.httpClient.Send(ctx, &httpclient.Request{
		Method: method,
		URL:    c.baseURL() + endpoint,
		Headers: map[string]string{
			"Authorization": "Bearer " + apiKey,
			"Content-Type":  "application/json",
			"X-Title":       appTitle,
		},
		Body: payload,
	})
	if err != nil {
		if httpErr, ok := httpclient.IsHTTPError(err); ok {
			return c.upstreamError(method, endpoint, httpErr.StatusCode, httpErr.Response)
		}
		return c.transportError(method, endpoint, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.upstreamError(method, endpoint, resp.StatusCode, resp.Body)
	}

	if out != nil && len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return ierr.WithError(err).
				WithHint("AI provider returned an unexpected response").
				Mark(ierr.ErrHTTPClient)
		}
	}
	return nil
}

func (c *Client) privacyProvider(zdr bool, dataCollection string) *Provider {
	if dataCollection == "" {
		dataCollection = dataCollectionDeny
	}
	p := &Provider{DataCollection: dataCollection, RequireParameters: true}
	if zdr {
		p.ZDR = &zdr
	}
	return p
}

func (c *Client) upstreamError(method, endpoint string, status int, body []byte) error {
	details := map[string]interface{}{"method": method, "endpoint": endpoint, "status": status}
	b := ierr.NewErrorf("%s api request failed", c.provider).WithReportableDetails(details)

	switch status {
	// OpenAI answers an account without credit with 429 insufficient_quota, which retrying cannot fix.
	case http.StatusTooManyRequests:
		if bytes.Contains(body, []byte(insufficientQuota)) {
			return b.WithHint("AI provider credits are exhausted.").Mark(ierr.ErrServiceUnavailable)
		}
		return b.WithHint("AI provider rate limit exceeded. Wait and retry.").Mark(ierr.ErrTooManyRequests)
	case http.StatusPaymentRequired:
		return b.WithHint("AI provider credits are exhausted.").Mark(ierr.ErrServiceUnavailable)
	case http.StatusUnauthorized, http.StatusForbidden:
		return b.WithHint("AI provider rejected the server credentials.").Mark(ierr.ErrServiceUnavailable)
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return b.WithHint("AI provider rejected the request. The document may be too large, or the model may not support PDFs or structured output.").Mark(ierr.ErrInvalidOperation)
	case http.StatusNotFound:
		return b.WithHint("No AI provider matches this model under the privacy settings. Try another model.").Mark(ierr.ErrInvalidOperation)
	default:
		return b.WithHintf("AI provider returned status %d", status).Mark(ierr.ErrHTTPClient)
	}
}

// transportError reports a failure before any HTTP status arrived; it does not wrap err so the
// generic transport hints underneath do not reach the user.
func (c *Client) transportError(method, endpoint string, err error) error {
	details := map[string]interface{}{"method": method, "endpoint": endpoint, "cause": err.Error()}
	if c.isTimeout(err) {
		return ierr.NewErrorf("%s request timed out", c.provider).
			WithHint("The AI model took too long to respond. Try again, or use a faster model.").
			WithReportableDetails(details).
			Mark(ierr.ErrHTTPClient)
	}
	return ierr.NewErrorf("%s request failed", c.provider).
		WithHint("Unable to reach the AI provider").
		WithReportableDetails(details).
		Mark(ierr.ErrHTTPClient)
}

func (c *Client) isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
