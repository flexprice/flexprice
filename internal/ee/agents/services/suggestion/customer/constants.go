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
	// SignalNarration is a bank line's narration naming exactly one customer; only the rules set it.
	SignalNarration = "narration"
)

const (
	// confidenceNarration ranks a customer named in a narration below one named as the payer.
	confidenceNarration = 90
	// minNarrationName is the fewest letters and digits of a name read from a narration.
	minNarrationName = 4
	// maxNarrationWords is the most words of a name read from a narration.
	maxNarrationWords = 5
	// maxNarrationSearches is the most words of one narration customers are searched on; a narration with more
	// resolves nothing by rule.
	maxNarrationSearches = 6
)

// narrationWords are words banks write in a narration, the first words of the APPLE PAY and GOOGLE PAY rails
// included; a name made of them only is never read as a customer.
var narrationWords = []string{
	"payment", "payments", "pay", "paid", "transfer", "trf", "txn", "transaction", "ref", "reference", "inv",
	"invoice", "invoices", "bill", "credit", "cr", "debit", "dr", "bank", "from", "to", "by", "for", "the", "and",
	"of", "via", "online", "deposit", "received", "incoming", "inward", "outward", "remittance", "fund", "funds",
	"settlement", "account", "acct", "ac", "no", "customer", "client", "apple", "google",
}

// storedRailPrefixes are the rails a confirmed payer's alias key drops. The longer list is tried only at lookup, so a
// word like CARD stays in a stored name ("card factory" is not "factory").
var storedRailPrefixes = []string{"NEFT", "IMPS", "UPI", "RTGS"}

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
