package middleware

import (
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
