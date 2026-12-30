package invoice

const (
	SignalReference       = "reference_in_narration"
	SignalDigitsReference = "digits_reference"
	SignalExactAmount     = "exact_amount"
	SignalExactSubset     = "exact_subset"
	SignalOldestFirst     = "oldest_first"
	// SignalAmbiguous marks a pick of the most overdue of several invoices or sets that fit equally.
	SignalAmbiguous = "ambiguous"
	// SignalCurrencyMismatch says why there is no pick.
	SignalCurrencyMismatch = "currency_mismatch"
)

const (
	confidenceReference       = 95
	confidenceDigitsReference = 80
	confidenceExactSubset     = 75
	confidenceExactAmount     = 70
	confidenceOldestFirst     = 50
	confidenceAmbiguous       = 40

	// minReferenceLength is the shortest invoice number, or digits of one, matched inside a narration.
	minReferenceLength = 4
	// subsetPool is the most open invoices searched for an exact set; with more, a second set could hide past it.
	subsetPool    = 20
	subsetMaxSize = 5
)
