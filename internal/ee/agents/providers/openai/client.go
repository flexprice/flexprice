// Package openai calls OpenAI's Chat Completions API directly.
package openai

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
	"github.com/flexprice/flexprice/internal/ee/agents/providers/chat"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/logger"
)

type Client struct {
	config     config.OpenAIConfig
	httpClient httpclient.Client
	logger     *logger.Logger
}

func NewClient(cfg *config.Configuration, logger *logger.Logger) *Client {
	var oaConfig config.OpenAIConfig
	if cfg != nil {
		oaConfig = cfg.OpenAI
	}
	timeout := defaultTimeout
	if oaConfig.TimeoutSeconds > 0 {
		timeout = time.Duration(oaConfig.TimeoutSeconds) * time.Second
	}
	return newClient(oaConfig, httpclient.NewProviderClientWithTimeout(timeout, logger, ProviderName), logger)
}

func newClient(cfg config.OpenAIConfig, httpClient httpclient.Client, logger *logger.Logger) *Client {
	return &Client{config: cfg, httpClient: httpClient, logger: logger}
}

func (c *Client) Complete(ctx context.Context, req *chat.Request) (*chat.Response, error) {
	if req == nil || strings.TrimSpace(req.Model) == "" {
		return nil, ierr.NewError("model is required").
			WithHint("No AI model was selected").
			Mark(ierr.ErrValidation)
	}
	body := *req
	body.Model = strings.TrimPrefix(body.Model, modelPrefix)

	var resp chat.Completion
	if err := c.doRequest(ctx, http.MethodPost, chatCompletionsEndpoint, &body, &resp); err != nil {
		return nil, err
	}
	return resp.ToResponse(ProviderName)
}

func (c *Client) DefaultModel() string {
	return strings.TrimSpace(c.config.Model)
}

func (c *Client) IsConfigured() bool {
	return strings.TrimSpace(c.config.APIKey) != ""
}

func (c *Client) baseURL() string {
	if u := strings.TrimRight(strings.TrimSpace(c.config.BaseURL), "/"); u != "" {
		return u
	}
	return defaultBaseURL
}

func (c *Client) doRequest(ctx context.Context, method, endpoint string, body any, out any) error {
	apiKey := strings.TrimSpace(c.config.APIKey)
	if apiKey == "" {
		return ierr.NewError("openai api key not configured").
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

// upstreamError maps OpenAI's status to the error kinds the callers' retry rules read: no credit and a refused key
// are not retried, a rate limit is.
func (c *Client) upstreamError(method, endpoint string, status int, body []byte) error {
	details := map[string]interface{}{"method": method, "endpoint": endpoint, "status": status}
	b := ierr.NewError("openai api request failed").WithReportableDetails(details)

	switch status {
	case http.StatusTooManyRequests:
		if bytes.Contains(body, []byte(insufficientQuota)) {
			return b.WithHint("AI provider credits are exhausted.").Mark(ierr.ErrServiceUnavailable)
		}
		return b.WithHint("AI provider rate limit exceeded. Wait and retry.").Mark(ierr.ErrTooManyRequests)
	case http.StatusUnauthorized, http.StatusForbidden:
		return b.WithHint("AI provider rejected the server credentials.").Mark(ierr.ErrServiceUnavailable)
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return b.WithHint("AI provider rejected the request. The document may be too large, or the model may not support PDFs or structured output.").Mark(ierr.ErrInvalidOperation)
	case http.StatusNotFound:
		return b.WithHint("The AI provider has no such model. Try another model.").Mark(ierr.ErrInvalidOperation)
	default:
		return b.WithHintf("AI provider returned status %d", status).Mark(ierr.ErrHTTPClient)
	}
}

// transportError reports a failure before any HTTP status arrived; it does not wrap err so the
// generic transport hints underneath do not reach the user.
func (c *Client) transportError(method, endpoint string, err error) error {
	details := map[string]interface{}{"method": method, "endpoint": endpoint, "cause": err.Error()}
	if c.isTimeout(err) {
		return ierr.NewError("openai request timed out").
			WithHint("The AI model took too long to respond. Try again, or use a faster model.").
			WithReportableDetails(details).
			Mark(ierr.ErrHTTPClient)
	}
	return ierr.NewError("openai request failed").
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
