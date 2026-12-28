package middleware

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// An OAuth callback's code and state never reach the request log; other queries are logged as they came.
func TestRedactQueryHidesOAuthCallbackValues(t *testing.T) {
	got := redactQuery("code=secret-code&state=secret-state&provider=nylas")
	require.NotContains(t, got, "secret-code")
	require.NotContains(t, got, "secret-state")
	require.Contains(t, got, "provider=nylas")
	require.Equal(t, "limit=10&offset=0", redactQuery("limit=10&offset=0"))
	require.Equal(t, "", redactQuery(""))
}

// A request line dumped when a handler panics keeps the path and other parameters, but not the callback's secrets.
func TestRedactQueryWriterHidesOAuthCallbackValues(t *testing.T) {
	var out strings.Builder
	line := "GET /v1/integrations/email-senders/oauth/callback?code=secret-code&provider=nylas&state=secret-state HTTP/1.1\r\n"
	n, err := RedactQueryWriter(&out).Write([]byte(line))
	require.NoError(t, err)
	require.Equal(t, len(line), n)
	require.NotContains(t, out.String(), "secret-code")
	require.NotContains(t, out.String(), "secret-state")
	require.Contains(t, out.String(), "/oauth/callback?code=REDACTED&provider=nylas&state=REDACTED HTTP/1.1")
}

// A name encoded in the request, read decoded by the handler, is redacted too.
func TestRedactQueryWriterDecodesParameterNames(t *testing.T) {
	var out strings.Builder
	_, err := RedactQueryWriter(&out).Write([]byte("GET /callback?%63ode=secret-code&st%61te=secret-state&provider=nylas HTTP/1.1"))
	require.NoError(t, err)
	require.NotContains(t, out.String(), "secret-code")
	require.NotContains(t, out.String(), "secret-state")
	require.Contains(t, out.String(), "provider=nylas")
}
