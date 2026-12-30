package nylas

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// rateLimitedError marks a 429. Nylas caches the rejection against the idempotency key, so a retry needs a new key.
type rateLimitedError struct {
	retryAfter time.Duration
}

func (e *rateLimitedError) Error() string { return "nylas rate limited the request" }

// IsRateLimited reports whether Nylas definitively rejected the request with a 429, so nothing was sent.
func IsRateLimited(err error) bool {
	var rl *rateLimitedError
	return errors.As(err, &rl)
}

// RetryAfter is how long Nylas asked a rate-limited caller to wait, or zero when it did not say.
func RetryAfter(err error) time.Duration {
	var rl *rateLimitedError
	if errors.As(err, &rl) {
		return rl.retryAfter
	}

	return 0
}

// parseRetryAfter reads a Retry-After header in seconds or as an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}

	if secs, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(secs)*time.Second, 0)
	}

	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0)
	}

	return 0
}

// statusError maps a Nylas error response: 404 is not found, other 4xx except 429 cannot succeed on retry.
func statusError(resp *http.Response) error {
	var payload errorResponse

	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload)

	err := ierr.NewErrorf("nylas returned HTTP %d: %s", resp.StatusCode, payload.Error.Message)
	if resp.StatusCode == http.StatusTooManyRequests {
		rl := &rateLimitedError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), clock.Now())}
		err = ierr.WithError(rl).WithMessagef("nylas returned HTTP 429: %s", payload.Error.Message)
	}

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return err.WithHint("The mailbox or message was not found at Nylas").Mark(ierr.ErrNotFound)
	case resp.StatusCode == http.StatusConflict && payload.Error.Type == "api.concurrent_idempotent_request":
		// The same idempotency key is still in flight at Nylas; retrying later is safe.
		return err.WithHint("This email is already being sent, try again shortly").Mark(ierr.ErrServiceUnavailable)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return err.WithHint("The connected mailbox needs to be reconnected").Mark(ierr.ErrInvalidOperation)
	case resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests:
		return err.WithHint("The mailbox provider rejected the email").Mark(ierr.ErrValidation)
	}

	return err.WithHint("Nylas is unavailable, try again shortly").Mark(ierr.ErrServiceUnavailable)
}
