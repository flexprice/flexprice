package customer

import "time"

const (
	defaultMaxSteps     = 8
	defaultMaxToolCalls = 12
	defaultTimeout      = 60 * time.Second

	defaultSearchLimit = 10
	maxSearchLimit     = 20
	minQueryLength     = 2
	maxQueryLength     = 100
	maxCandidates      = 5
	maxConfidence      = 100

	// chunkSize is how many unresolved items one agent run matches.
	chunkSize = 20
)

const (
	toolSearchByName  = "search_customers_by_name"
	toolSearchByEmail = "search_customers_by_email"
	toolGetCustomer   = "get_customer"
	toolSubmitMatch   = "submit_match"
)

// budgetSpentOutput answers a lookup the model asked for after the lookup budget was used up.
const budgetSpentOutput = `{"error":"lookup budget used up, call submit_match now"}`

const (
	SignalExactName     = "exact_name"
	SignalNameVariant   = "name_variant"
	SignalEmailExact    = "email_exact"
	SignalEmailDomain   = "email_domain"
	SignalAddress       = "address"
	SignalContactPerson = "contact_person"
	// SignalAlias is a name a person confirmed for the customer before; only the rules set it.
	SignalAlias = "alias"
)

// bankPrefixes are payment rails banks put before the payer's name in a narration: Indian (NEFT, IMPS, UPI, RTGS,
// NACH), US (ACH, WIRE, ZELLE), European and UK (SEPA, SWIFT, BACS, CHAPS, FPS) transfers, card payments and card
// wallets.
var bankPrefixes = []string{
	"NEFT", "IMPS", "UPI", "RTGS", "NACH", "ACH", "WIRE", "ZELLE", "SEPA", "SWIFT", "BACS", "CHAPS", "FPS", "CARD", "POS",
	"APPLE PAY", "GOOGLE PAY",
}

var customerSignals = []string{
	SignalExactName, SignalNameVariant, SignalEmailExact, SignalEmailDomain,
	SignalAddress, SignalContactPerson,
}
