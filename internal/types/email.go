package types

import (
	"net/mail"
	"regexp"
	"strings"
)

const (
	// EmailMetaSendAttempt gives each retry after a Nylas rate limit a fresh idempotency key.
	EmailMetaSendAttempt  = "nylas_send_attempt"
	EmailMetaKeyFirstUsed = "nylas_key_first_used_at"
	// EmailMetaKeyGrant: Nylas idempotency keys are per grant.
	EmailMetaKeyGrant = "nylas_key_grant_hash"
)

// NormalizeEmail trims and lowercases an email for storage and lookup.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func IsValidEmail(email string) bool {
	if email == "" || !emailRegex.MatchString(email) {
		return false
	}
	return true
}

// Email Validation regex
// ^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$
// ^: Start of the string
// [a-zA-Z0-9._%+-]+: One or more characters that match the regex [a-zA-Z0-9._%+-]
// @: The @ symbol
// [a-zA-Z0-9.-]+: One or more characters that match the regex [a-zA-Z0-9.-]
// \.: The . symbol
// [a-zA-Z]{2,}: One or more characters that match the regex [a-zA-Z]
// $: End of the string
var emailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`)

// BareAddress is the address of "Name <email>", or s unchanged when it does not parse.
func BareAddress(s string) string {
	if a, err := mail.ParseAddress(s); err == nil {
		return a.Address
	}

	return s
}
