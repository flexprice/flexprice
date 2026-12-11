package types

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/shopspring/decimal"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

// MatchClassification is the matching layer's verdict on a pending bank line.
type MatchClassification string

const (
	MatchClassificationExactMatch       MatchClassification = "EXACT_MATCH"
	MatchClassificationPartialPayment   MatchClassification = "PARTIAL_PAYMENT"
	MatchClassificationMultipleInvoices MatchClassification = "MULTIPLE_INVOICES"
	MatchClassificationOverpayment      MatchClassification = "OVERPAYMENT"
	MatchClassificationLikelyMatch      MatchClassification = "LIKELY_MATCH"
	MatchClassificationAmbiguousMatch   MatchClassification = "AMBIGUOUS_MATCH"
	MatchClassificationUnknownCustomer  MatchClassification = "UNKNOWN_CUSTOMER"
	// MatchClassificationCustomerUnclear is a line whose customer signals name different customers; a person decides.
	MatchClassificationCustomerUnclear   MatchClassification = "CUSTOMER_UNCLEAR"
	MatchClassificationNoMatchingInvoice MatchClassification = "NO_MATCHING_INVOICE"
	MatchClassificationDoublePayment     MatchClassification = "DOUBLE_PAYMENT"
	MatchClassificationCurrencyMismatch  MatchClassification = "CURRENCY_MISMATCH"
	MatchClassificationDuplicateSuspect  MatchClassification = "DUPLICATE_SUSPECT"
	// MatchClassificationNotCustomerPayment is money that is not a customer paying, such as a tax refund; review and exclude.
	MatchClassificationNotCustomerPayment MatchClassification = "NOT_CUSTOMER_PAYMENT"
)

// MatchRule is the ladder step that produced a classification; it is the confidence label shown with a suggestion.
type MatchRule string

const (
	MatchRuleReference MatchRule = "REFERENCE"
	MatchRuleAlias     MatchRule = "ALIAS"
	MatchRuleAmount    MatchRule = "AMOUNT"
	MatchRuleSubset    MatchRule = "SUBSET"
	MatchRuleDuplicate MatchRule = "DUPLICATE"
	MatchRuleNone      MatchRule = "NONE"
	// MatchRuleAI is an AI pick among the rule candidates the rules could not choose between, after validation.
	MatchRuleAI MatchRule = "AI"
)

// TransactionKind tells the transactions surface's two kinds of row apart: a bank statement line, or a payment that
// arrived without one (a gateway, checkout or recorded payment).
type TransactionKind string

const (
	TransactionKindBankTransaction TransactionKind = "bank_transaction"
	TransactionKindPayment         TransactionKind = "payment"
)

// PaymentView is a tab of the transactions surface.
type PaymentView string

const (
	PaymentViewAll         PaymentView = "all"
	PaymentViewNeedsReview PaymentView = "needs_review"
	PaymentViewMatched     PaymentView = "matched"
	PaymentViewExcluded    PaymentView = "excluded"
)

func (v PaymentView) Valid() bool {
	switch v {
	case "", PaymentViewAll, PaymentViewNeedsReview, PaymentViewMatched, PaymentViewExcluded:
		return true
	}
	return false
}

// CustomerAliasKind is the detail a customer alias maps to a customer.
type CustomerAliasKind string

const (
	CustomerAliasKindAccount CustomerAliasKind = "ACCOUNT"
	CustomerAliasKindName    CustomerAliasKind = "NAME"
)

// CustomerAliasSource is where a customer alias was learned; source_id names the row it came from.
type CustomerAliasSource string

const (
	CustomerAliasSourceBankTransaction CustomerAliasSource = "BANK_TRANSACTION"
)

// PaymentImportStatus says whether an upload response is a preview or a commit.
type PaymentImportStatus string

const (
	PaymentImportStatusPreviewed PaymentImportStatus = "PREVIEWED"
	PaymentImportStatusCommitted PaymentImportStatus = "COMMITTED"
)

// StatementRowStatus is what an uploaded statement row will do, or did.
type StatementRowStatus string

const (
	StatementRowStatusNew             StatementRowStatus = "NEW"
	StatementRowStatusAlreadyImported StatementRowStatus = "ALREADY_IMPORTED"
	StatementRowStatusConflict        StatementRowStatus = "CONFLICT"
	StatementRowStatusDebitIgnored    StatementRowStatus = "DEBIT_IGNORED"
	StatementRowStatusUnparseable     StatementRowStatus = "UNPARSEABLE"
)

// StatementDateOrder says how a bank account's numeric dates read: 04/05/2026 is 4 May (day first) or April 5.
type StatementDateOrder string

const (
	StatementDateOrderDayFirst   StatementDateOrder = "DAY_FIRST"
	StatementDateOrderMonthFirst StatementDateOrder = "MONTH_FIRST"
)

func (o StatementDateOrder) Validate() error {
	switch o {
	case "", StatementDateOrderDayFirst, StatementDateOrderMonthFirst:
		return nil
	}
	return ierr.NewErrorf("unknown date order %q", o).
		WithHint("date_order is DAY_FIRST or MONTH_FIRST").
		Mark(ierr.ErrValidation)
}

// StatementDateOrderSource says where an import's date order came from; GUESSED needs a person to confirm it.
type StatementDateOrderSource string

const (
	StatementDateOrderSourceNone      StatementDateOrderSource = ""
	StatementDateOrderSourceDetected  StatementDateOrderSource = "DETECTED"
	StatementDateOrderSourceSaved     StatementDateOrderSource = "SAVED"
	StatementDateOrderSourceRequested StatementDateOrderSource = "REQUESTED"
	StatementDateOrderSourceGuessed   StatementDateOrderSource = "GUESSED"
)

// BankAccountSource says where an upload's bank account was read from.
type BankAccountSource string

const (
	BankAccountSourceStatement BankAccountSource = "STATEMENT"
	BankAccountSourceColumn    BankAccountSource = "COLUMN"
	BankAccountSourceFilename  BankAccountSource = "FILENAME"
	BankAccountSourceNone      BankAccountSource = "NONE"
)

// DetectedBankAccount is the bank account a statement belongs to. Only the last four digits of an account number are
// shown or stored; the whole number is kept only as a hash in AccountKey.
type DetectedBankAccount struct {
	Label string `json:"label"`
	// AccountNumberMasked is "XXXX" and the account number's last four digits, e.g. "XXXX6789".
	AccountNumberMasked string            `json:"account_number_masked,omitempty"`
	BankName            string            `json:"bank_name,omitempty"`
	Source              BankAccountSource `json:"source"`
	// KnownAccount is set when the account was seen in an earlier import, so its saved mapping, date order and
	// currency apply.
	KnownAccount bool `json:"known_account,omitempty"`
	// Number is the account number as read, normalized ("50100123456789", "XXXX1234", an IBAN); never serialized.
	Number string `json:"-"`
}

// KnownBankAccount is a remembered bank account a person can choose for a statement.
type KnownBankAccount struct {
	Label               string `json:"label"`
	AccountNumberMasked string `json:"account_number_masked,omitempty"`
	BankName            string `json:"bank_name,omitempty"`
	Currency            string `json:"currency,omitempty"`
}

// MaskedNumber is the masked account number, or "" when unknown.
func (a *DetectedBankAccount) MaskedNumber() string {
	if a == nil {
		return ""
	}
	return a.AccountNumberMasked
}

// Bank is the bank's name, or "" when unknown.
func (a *DetectedBankAccount) Bank() string {
	if a == nil {
		return ""
	}
	return a.BankName
}

// AccountKey identifies the account across uploads: a hash of its whole number when known, so two accounts ending in
// the same four digits stay apart; else its label.
func (a *DetectedBankAccount) AccountKey(label string) string {
	if a != nil && a.Number != "" {
		sum := sha256.Sum256([]byte(strings.ToUpper(a.Number)))
		return "acct:" + hex.EncodeToString(sum[:])[:32]
	}
	return strings.ToLower(strings.Join(strings.Fields(label), " "))
}

// CurrencySource says where an upload's currency came from.
type CurrencySource string

const (
	CurrencySourceColumn  CurrencySource = "COLUMN"
	CurrencySourceHeader  CurrencySource = "HEADER"
	CurrencySourceSymbol  CurrencySource = "SYMBOL"
	CurrencySourceMapping CurrencySource = "MAPPING"
	// CurrencySourceDefault is the environment's most used invoice currency.
	CurrencySourceDefault CurrencySource = "DEFAULT"
	CurrencySourceRequest CurrencySource = "REQUEST"
	CurrencySourceNone    CurrencySource = "NONE"
)

// DateOrderWarning reports credits the chosen date order cannot read but the other order can; commit refuses the file
// until the person picks ReadableWith or confirms importing without them.
type DateOrderWarning struct {
	ReadableWith      StatementDateOrder         `json:"readable_with"`
	UnreadableCredits int                        `json:"unreadable_credits"`
	ByCurrency        []DateOrderWarningCurrency `json:"by_currency"`
}

// DateOrderWarningCurrency is one currency's credits in a DateOrderWarning.
type DateOrderWarningCurrency struct {
	Currency string          `json:"currency"`
	Count    int             `json:"count"`
	Amount   decimal.Decimal `json:"amount" swaggertype:"string"`
}

// DetectedCurrency is the currency of a statement's amounts and where it came from.
type DetectedCurrency struct {
	Value  string         `json:"value,omitempty"`
	Source CurrencySource `json:"source"`
}

// StatementColumn is a field a statement column can map to.
type StatementColumn string

const (
	StatementColumnDate      StatementColumn = "date"
	StatementColumnNarration StatementColumn = "narration"
	StatementColumnCredit    StatementColumn = "credit"
	StatementColumnDebit     StatementColumn = "debit"
	StatementColumnAmount    StatementColumn = "amount"
	StatementColumnReference StatementColumn = "reference"
	StatementColumnBalance   StatementColumn = "balance"
	StatementColumnCurrency  StatementColumn = "currency"
	StatementColumnTxnID     StatementColumn = "transaction_id"
	StatementColumnPayer     StatementColumn = "payer"
	// StatementColumnDrCr says whether the signed amount column is a debit or a credit ("DR"/"CR", "D"/"C").
	StatementColumnDrCr StatementColumn = "dr_cr"
	// StatementColumnPayerAccount is the payer's account number, used to learn and match ACCOUNT aliases.
	StatementColumnPayerAccount StatementColumn = "payer_account"
	// StatementColumnAccount is an account number column; only its last four digits are kept.
	StatementColumnAccount StatementColumn = "account"
)

// TransactionListInclude names optional parts of the transactions list.
type TransactionListInclude string

const TransactionListIncludeSummary TransactionListInclude = "summary"

// MaxBankStatementBytes caps an uploaded bank statement file.
const MaxBankStatementBytes = 10 << 20

// TransactionFilter is GET /transactions: bank statement lines in any status, and payments no bank line wrote.
type TransactionFilter struct {
	*QueryFilter
	View PaymentView `form:"view" json:"view,omitempty"`
	// Kind keeps one kind of row; empty lists both.
	Kind TransactionKind `form:"kind" json:"kind,omitempty" validate:"omitempty,oneof=bank_transaction payment"`
	// ReconciliationStatus keeps bank lines in this status.
	ReconciliationStatus BankTransactionStatus `form:"reconciliation_status" json:"reconciliation_status,omitempty" validate:"omitempty,oneof=PENDING CONFIRMED IGNORED DUPLICATE"`
	CustomerID           string                `form:"customer_id" json:"customer_id,omitempty" validate:"omitempty,max=50"`
	Currency             string                `form:"currency" json:"currency,omitempty" validate:"omitempty,max=10"`
	Q                    string                `form:"q" json:"q,omitempty" validate:"omitempty,max=200"`
	ReceivedFrom         *time.Time            `form:"received_from" json:"received_from,omitempty"`
	ReceivedTo           *time.Time            `form:"received_to" json:"received_to,omitempty"`
	// FileSHA256 keeps bank lines from these statement files (payments have none); comma-separated or repeated.
	FileSHA256 []string `form:"file_sha256" json:"file_sha256,omitempty" validate:"omitempty,dive,max=64"`
	// Classifications is sent comma-separated (classification=A,B) or repeated (classification=A&classification=B).
	Classifications []MatchClassification `form:"classification" json:"classification,omitempty"`
	// Include=summary adds tab counts and per-currency totals.
	Include TransactionListInclude `form:"include" json:"include,omitempty" validate:"omitempty,oneof=summary"`
	// ProcessingFiles are statement files whose classification run is in flight; their lines without a classification
	// yet are left out of the needs review tab. Internal only.
	ProcessingFiles []string `form:"-" json:"-"`
	// SearchTransactionKeys are the stored transaction keys a q equal to a statement's transaction id would have, one
	// per remembered bank account. Internal only.
	SearchTransactionKeys []string `form:"-" json:"-"`
}

// SplitLists splits comma-separated classification and file_sha256 values, so both query encodings filter the same.
func (f *TransactionFilter) SplitLists() {
	values := make([]string, 0, len(f.Classifications))
	for _, c := range f.Classifications {
		values = append(values, string(c))
	}

	var classifications []MatchClassification
	for _, value := range splitComma(values) {
		classifications = append(classifications, MatchClassification(value))
	}
	f.Classifications = classifications
	f.FileSHA256 = splitComma(f.FileSHA256)
}

func splitComma(values []string) []string {
	var split []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				split = append(split, part)
			}
		}
	}
	return split
}

// WithoutCurrency is the filter with its currency dropped, for listing the currencies the other filters leave.
func (f *TransactionFilter) WithoutCurrency() *TransactionFilter {
	copied := *f
	copied.Currency = ""
	return &copied
}

// MatchCandidate is one invoice the classifier proposes for a bank line, with what it saw when it proposed it.
type MatchCandidate struct {
	InvoiceID     string `json:"invoice_id"`
	InvoiceNumber string `json:"invoice_number,omitempty"`
	CustomerID    string `json:"customer_id"`
	AmountToApply string `json:"amount_to_apply"`
	RemainingSeen string `json:"remaining_seen"`
	// DueDate is the invoice's due date, when it has one.
	DueDate              *time.Time `json:"due_date,omitempty"`
	InvoiceUpdatedAtSeen time.Time  `json:"invoice_updated_at_seen"`
	Reasons              []string   `json:"reasons"`
}

// MissingColumns lists what a mapping still needs before a statement can be imported: a date, a narration, and a
// credit or signed amount column.
func (m StatementMapping) MissingColumns() []StatementColumn {
	missing := []StatementColumn{}
	if m[StatementColumnDate] == "" {
		missing = append(missing, StatementColumnDate)
	}
	if m[StatementColumnNarration] == "" {
		missing = append(missing, StatementColumnNarration)
	}
	if m[StatementColumnCredit] == "" && m[StatementColumnAmount] == "" {
		missing = append(missing, StatementColumnAmount)
	}
	return missing
}

// MatchEvidence explains a suggestion: every signal that named a customer, the one used, and the reasons behind the
// classification. CustomerSignals is set (possibly empty) once the customer stage ran.
type MatchEvidence struct {
	// CustomerSource is the signal the customer came from: payment (chosen by a person), alias, reference, ai, name, or empty when none.
	CustomerSource  string           `json:"customer_source"`
	CustomerSignals []CustomerSignal `json:"customer_signals"`
	Reasons         []string         `json:"reasons,omitempty"`
	// AIStatus says whether the AI answered for this line; a line without an answer is classified by rules only.
	AIStatus AIStatus         `json:"ai_status,omitempty"`
	AI       *AIMatchEvidence `json:"ai,omitempty"`
	// Confidence and RuleFired are the rule that classified the line and how sure it is.
	Confidence *decimal.Decimal `json:"confidence,omitempty" swaggertype:"string"`
	RuleFired  MatchRule        `json:"rule_fired,omitempty"`
	// Candidates are the invoices the rules proposed, with what they saw.
	Candidates []MatchCandidate `json:"candidates,omitempty"`
	// PayerGuessed is set at import when the payer name was read out of the narration; such a name is never learned.
	PayerGuessed bool `json:"payer_guessed,omitempty"`
	// DisplacedBy is the confirmed bank line that paid the invoices this line was suggested, when no other invoice is open.
	DisplacedBy *DisplacedBy `json:"displaced_by,omitempty"`
	// SplitLeftToPerson is set when a person chose a customer the matcher did not find itself: the candidates are that
	// customer's open invoices with nothing to apply and there is no suggested split; the person enters the amounts.
	SplitLeftToPerson bool `json:"split_left_to_person,omitempty"`
	// AutoApplied is set when the line was confirmed without a person, by auto-apply.
	AutoApplied bool `json:"auto_applied,omitempty"`
	// AutoApplyError is why auto-apply could not confirm a line that qualified; the line stays PENDING.
	AutoApplyError string `json:"auto_apply_error,omitempty"`
}

// DisplacedBy names the confirmed bank line that paid invoices another pending line was suggested.
type DisplacedBy struct {
	BankTransactionID string    `json:"bank_transaction_id"`
	ValueDate         time.Time `json:"value_date"`
	InvoiceIDs        []string  `json:"invoice_ids"`
	InvoiceNumbers    []string  `json:"invoice_numbers,omitempty"`
}

// CustomerSignal is one source naming a customer for a bank line, with what it saw.
type CustomerSignal struct {
	Source       string `json:"source"`
	CustomerID   string `json:"customer_id"`
	CustomerName string `json:"customer_name,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// AIStatus is the outcome of the AI call for one bank line.
type AIStatus string

const (
	AIStatusOK            AIStatus = "OK"
	AIStatusFailed        AIStatus = "FAILED"
	AIStatusTimedOut      AIStatus = "TIMED_OUT"
	AIStatusSkippedBudget AIStatus = "SKIPPED_BUDGET"
	AIStatusNotConfigured AIStatus = "NOT_CONFIGURED"
)

// Retryable reports an AI call another attempt may answer: it failed, timed out or was over the allowance.
func (s AIStatus) Retryable() bool {
	switch s {
	case AIStatusFailed, AIStatusTimedOut, AIStatusSkippedBudget:
		return true
	default:
		return false
	}
}

// AIMatchEvidence is what the AI answered for a bank line: the payer's customer it suggests and what it read from the
// narration. It only suggests; it never picks an invoice.
type AIMatchEvidence struct {
	// CustomerID and Confidence are set when the AI suggested whose money it is.
	CustomerID    string   `json:"customer_id,omitempty"`
	Confidence    int      `json:"confidence,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	MatchedOn     []string `json:"matched_on,omitempty"`
	Model         string   `json:"model,omitempty"`
	PromptVersion string   `json:"prompt_version"`
	// Extracted is what the AI read from the narration.
	Extracted *AIPaymentExtraction `json:"extracted,omitempty"`
}

// AIPaymentExtraction is what the AI read from a bank line's narration.
type AIPaymentExtraction struct {
	PayerName         string             `json:"payer_name,omitempty"`
	InvoiceReferences []string           `json:"invoice_references,omitempty"`
	RemittanceLines   []AIRemittanceLine `json:"remittance_lines,omitempty"`
}

// AIRemittanceLine is an invoice and the amount the payer said it pays.
type AIRemittanceLine struct {
	InvoiceNumber string `json:"invoice_number"`
	Amount        string `json:"amount"`
}

// BankTransactionAutoApplyMinConfidence is the lowest rule confidence auto-apply may be set to confirm at.
var BankTransactionAutoApplyMinConfidence = decimal.RequireFromString("0.90")

// BankTransactionAutoApplyConfig is the environment setting that confirms bank lines without a person when their
// suggestion is certain: a rule confidence of at least MinConfidence and an exact amount.
type BankTransactionAutoApplyConfig struct {
	Enabled       bool            `json:"enabled"`
	MinConfidence decimal.Decimal `json:"min_confidence" swaggertype:"string"`
}

func (c BankTransactionAutoApplyConfig) Validate() error {
	if c.MinConfidence.LessThan(BankTransactionAutoApplyMinConfidence) || c.MinConfidence.GreaterThan(decimal.NewFromInt(1)) {
		return ierr.NewErrorf("min_confidence %s is outside 0.90 to 1", c.MinConfidence).
			WithHint("Set min_confidence between 0.90 and 1").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BankStatementAccountsConfig is the environment setting remembering, per bank account, how its statements read.
type BankStatementAccountsConfig struct {
	// Accounts is keyed by the account key: "acct:" and a hash of a detected account number, else the label in lower case.
	Accounts map[string]BankStatementAccount `json:"accounts"`
}

func (c BankStatementAccountsConfig) Validate() error {
	for key, account := range c.Accounts {
		if err := account.DateOrder.Validate(); err != nil {
			return ierr.WithError(err).WithHintf("Account %s has an invalid date order", key).Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// BankStatementAccount is what the last commit of a bank account's statement settled.
type BankStatementAccount struct {
	Label               string             `json:"label"`
	AccountNumberMasked string             `json:"account_number_masked,omitempty"`
	BankName            string             `json:"bank_name,omitempty"`
	Currency            string             `json:"currency,omitempty"`
	DateOrder           StatementDateOrder `json:"date_order,omitempty"`
	Mapping             StatementMapping   `json:"mapping,omitempty"`
	HeaderSignature     string             `json:"header_signature,omitempty"`
	UpdatedAt           time.Time          `json:"updated_at"`
}

// StatementSheet is one sheet of an uploaded file as raw cell text.
type StatementSheet struct {
	Name    string     `json:"name,omitempty"`
	Records [][]string `json:"records"`
}

// StatementMapping maps statement columns (by header) to fields.
type StatementMapping map[StatementColumn]string

// StatementRow is one parsed statement row and what importing it does.
type StatementRow struct {
	Index     int                `json:"index"`
	Status    StatementRowStatus `json:"status"`
	ValueDate *time.Time         `json:"value_date,omitempty"`
	Amount    string             `json:"amount,omitempty"`
	Currency  string             `json:"currency,omitempty"`
	Narration string             `json:"narration,omitempty"`
	Reference string             `json:"reference,omitempty"`
	Payer     string             `json:"payer,omitempty"`
	// PayerAccount is the payer's account number, when the statement has a payer account column.
	PayerAccount string `json:"payer_account,omitempty"`
	// PayerGuessed is set when the payer was read out of the narration, not a payer column.
	PayerGuessed  bool   `json:"payer_guessed,omitempty"`
	Balance       string `json:"balance,omitempty"`
	TransactionID string `json:"transaction_id,omitempty"`
	ExternalID    string `json:"external_id,omitempty"`
	Error         string `json:"error,omitempty"`
	// ExistingBankTransactionID is the line an ALREADY_IMPORTED or CONFLICT row matches; BankTransactionID is the line a
	// commit created.
	ExistingBankTransactionID string `json:"existing_bank_transaction_id,omitempty"`
	BankTransactionID         string `json:"bank_transaction_id,omitempty"`
	// Entered is set on a row a person typed: a new credit, or an unreadable row of the file rewritten.
	Entered bool `json:"entered,omitempty"`
}

// PaymentImportRunState is where a statement file's classification stands.
type PaymentImportRunState string

const (
	PaymentImportRunStateRunning     PaymentImportRunState = "running"
	PaymentImportRunStateReady       PaymentImportRunState = "ready"
	PaymentImportRunStateInterrupted PaymentImportRunState = "interrupted"
)

// PaymentImportStep is a step of the import progress screen.
type PaymentImportStep string

const (
	PaymentImportStepReadingFile          PaymentImportStep = "reading_file"
	PaymentImportStepSavingTransactions   PaymentImportStep = "saving_transactions"
	PaymentImportStepIdentifyingCustomers PaymentImportStep = "identifying_customers"
	PaymentImportStepMatchingInvoices     PaymentImportStep = "matching_invoices"
	PaymentImportStepReadyForReview       PaymentImportStep = "ready_for_review"
)

// PaymentImportStepState is a progress step's state.
type PaymentImportStepState string

const (
	PaymentImportStepStateQueued  PaymentImportStepState = "queued"
	PaymentImportStepStateWorking PaymentImportStepState = "working"
	PaymentImportStepStateDone    PaymentImportStepState = "done"
)

// SearchAmount is an amount typed into the transactions search. A whole number matches every amount with that whole
// part (50685 finds 50685.60); one written with decimals matches exactly.
type SearchAmount struct {
	From decimal.Decimal
	// To is the exclusive upper bound for a whole number; nil for an exact amount.
	To *decimal.Decimal
}

// ParseSearchAmount reads q as an amount written with a currency symbol or code, spaces and grouping commas (western
// or Indian): "₹50,685.60", "50,00,000", "INR 1 200".
func ParseSearchAmount(search string) (SearchAmount, bool) {
	cleaned := searchCurrencyCode.ReplaceAllString(strings.TrimSpace(search), "")
	cleaned = strings.Map(func(r rune) rune {
		if r == ',' || unicode.IsSpace(r) || unicode.Is(unicode.Sc, r) {
			return -1
		}
		return r
	}, cleaned)
	if cleaned == "" {
		return SearchAmount{}, false
	}
	amount, err := decimal.NewFromString(cleaned)
	if err != nil {
		return SearchAmount{}, false
	}
	if strings.Contains(cleaned, ".") {
		return SearchAmount{From: amount}, true
	}
	to := amount.Add(decimal.NewFromInt(1))
	return SearchAmount{From: amount, To: &to}, true
}

// Matches reports an amount the search finds.
func (a SearchAmount) Matches(amount decimal.Decimal) bool {
	if a.To == nil {
		return amount.Equal(a.From)
	}
	return amount.GreaterThanOrEqual(a.From) && amount.LessThan(*a.To)
}

// searchCurrencyCode is a three-letter currency code written before or after an amount.
var searchCurrencyCode = regexp.MustCompile(`(?i)^[a-z]{3}\s*|\s*[a-z]{3}$`)
