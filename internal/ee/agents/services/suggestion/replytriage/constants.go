package replytriage

import "time"

const (
	// PromptVersion names the prompt and schema below; it is stored on every suggestion they produce.
	PromptVersion = "reply-triage-v1"

	defaultTimeout = 25 * time.Second

	// Tokens are estimated as runes/4. The reply being read is kept whole up to newestTokens; up to maxEarlier
	// earlier messages share historyTokens, newest first.
	runesPerToken = 4
	newestTokens  = 3000
	historyTokens = 6000
	maxEarlier    = 9

	// minConfidence is the least confidence an intent is kept at; below it the reply reads as unsure.
	minConfidence = 40
	maxConfidence = 100

	// attempts bounds the calls for one reply: a malformed answer is asked for once more.
	attempts = 2

	maxSubjectRunes  = 200
	maxBodyRunes     = 4000
	maxFieldRunes    = 120
	maxReasonRunes   = 300
	maxTranches      = 12
	untrustedOpenTag = "<untrusted_customer_email>"
	untrustedEndTag  = "</untrusted_customer_email>"
)

// suggestedActions is what the console offers for each intent; it is derived, never taken from the model.
var suggestedActions = map[string]string{
	"promise_to_pay": "record_promise",
	"says_paid":      "check_payment",
	"dispute":        "review_dispute",
	"question":       "answer_question",
	"contact_change": "update_contact",
	"auto_reply":     "none",
	"unsure":         "review",
}
