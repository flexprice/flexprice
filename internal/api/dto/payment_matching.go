package dto

import (
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/paymentmatching"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/shopspring/decimal"
)

// PaymentCustomer names the customer a payment came from.
type PaymentCustomer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PaymentMatchResponse is the classifier's suggestion for a payment.
type PaymentMatchResponse struct {
	Classification    types.MatchClassification `json:"classification"`
	Confidence        decimal.Decimal           `json:"confidence" swaggertype:"string"`
	RuleFired         types.MatchRule           `json:"rule_fired"`
	Version           string                    `json:"version"`
	ClassifiedAt      *time.Time                `json:"classified_at,omitempty"`
	SuggestedCustomer *PaymentCustomer          `json:"suggested_customer,omitempty"`
	// SuggestedSplit is where the matching rules would put the money; the person's split starts from it.
	SuggestedSplit *BankTransactionSplitResponse `json:"suggested_split,omitempty"`
	// Evidence explains the match: every customer signal, the one used, reasons, and what the AI answered.
	Evidence *types.MatchEvidence `json:"evidence,omitempty"`
	// Candidates are the alternatives an AMBIGUOUS_MATCH could not choose between.
	Candidates []types.MatchCandidate `json:"candidates"`
}

// CustomerAliasResponse is a detail (payer account or name) and the customer it resolves to.
type CustomerAliasResponse struct {
	ID       string                  `json:"id"`
	Customer *PaymentCustomer        `json:"customer"`
	Kind     types.CustomerAliasKind `json:"kind"`
	Value    string                  `json:"value"`
	// SourceType and SourceID say where the alias was learned (BANK_TRANSACTION: the confirmed line).
	SourceType *types.CustomerAliasSource `json:"source_type,omitempty"`
	SourceID   *string                    `json:"source_id,omitempty"`
	CreatedBy  string                     `json:"created_by"`
	CreatedAt  time.Time                  `json:"created_at"`
}

// ListCustomerAliasesResponse is a page of active customer aliases.
type ListCustomerAliasesResponse struct {
	Items      []*CustomerAliasResponse `json:"items"`
	Pagination types.PaginationResponse `json:"pagination"`
}

// TransactionSummaryResponse holds tab counts and per-currency totals; amounts are never summed across currencies.
type TransactionSummaryResponse struct {
	Counts            map[types.PaymentView]int  `json:"counts"`
	NeedsReviewAmount map[string]decimal.Decimal `json:"needs_review_amount" swaggertype:"object,string"`
	UnmatchedCash     map[string]decimal.Decimal `json:"unmatched_cash" swaggertype:"object,string"`
	MatchedInRange    map[string]decimal.Decimal `json:"matched_in_range" swaggertype:"object,string"`
	// AvailableCurrencies lists the currencies under the same filters except currency, sorted, for the currency picker.
	AvailableCurrencies []string `json:"available_currencies"`
	// AutoMatch, per currency, splits customer payments (bank lines not excluded or NOT_CUSTOMER_PAYMENT) by how they
	// were matched; customer_payments is their total, the denominator of an auto-match rate.
	AutoMatch map[string]*paymentmatching.AutoMatch `json:"auto_match"`
}

func NewTransactionSummaryResponse(s *paymentmatching.TransactionSummary) *TransactionSummaryResponse {
	counts := map[types.PaymentView]int{}
	for _, view := range []types.PaymentView{types.PaymentViewAll, types.PaymentViewNeedsReview, types.PaymentViewMatched, types.PaymentViewExcluded} {
		counts[view] = s.Counts[view]
	}
	return &TransactionSummaryResponse{
		Counts:              counts,
		NeedsReviewAmount:   s.NeedsReviewAmount,
		UnmatchedCash:       s.UnmatchedCash,
		MatchedInRange:      s.MatchedInRange,
		AvailableCurrencies: s.AvailableCurrencies,
		AutoMatch:           s.AutoMatch,
	}
}

// BankTransactionSplitResponse is where a bank transaction's money goes, with each invoice's number.
type BankTransactionSplitResponse struct {
	Lines            []BankTransactionSplitLineResponse `json:"lines"`
	CreditAmount     decimal.Decimal                    `json:"credit_amount" swaggertype:"string"`
	WrittenOffAmount decimal.Decimal                    `json:"written_off_amount" swaggertype:"string"`
}

// BankTransactionSplitLineResponse is an amount to one invoice.
type BankTransactionSplitLineResponse struct {
	InvoiceID     string          `json:"invoice_id"`
	InvoiceNumber string          `json:"invoice_number,omitempty"`
	Amount        decimal.Decimal `json:"amount" swaggertype:"string"`
}

// BankTransactionIgnoreResponse says who set a line aside and why.
type BankTransactionIgnoreResponse struct {
	Reason string `json:"reason"`
	By     string `json:"by,omitempty"`
	// ByName names who ignored the line: the user's name, else email.
	ByName string     `json:"by_name,omitempty"`
	At     *time.Time `json:"at,omitempty"`
}

// BankTransactionPaymentResponse is a payment a confirmed line wrote: to an invoice, or to the customer's wallet.
type BankTransactionPaymentResponse struct {
	ID              string                       `json:"id"`
	DestinationType types.PaymentDestinationType `json:"destination_type"`
	DestinationID   string                       `json:"destination_id"`
	InvoiceNumber   string                       `json:"invoice_number,omitempty"`
	Amount          decimal.Decimal              `json:"amount" swaggertype:"string"`
	Currency        string                       `json:"currency"`
	PaymentStatus   types.PaymentStatus          `json:"payment_status"`
}

// BankTransactionResponse is one bank statement line with its suggestion, the person's choice and, once confirmed,
// the payments it wrote.
type BankTransactionResponse struct {
	ID           string          `json:"id"`
	FileName     *string         `json:"file_name,omitempty"`
	FileSHA256   *string         `json:"file_sha256,omitempty"`
	Amount       decimal.Decimal `json:"amount" swaggertype:"string"`
	Currency     string          `json:"currency"`
	ValueDate    time.Time       `json:"value_date"`
	Narration    *string         `json:"narration,omitempty"`
	PayerName    *string         `json:"payer_name,omitempty"`
	PayerAccount *string         `json:"payer_account,omitempty"`
	// Source is how the line reached flexprice: statement_upload (an uploaded statement or a line typed in the upload).
	Source types.BankTransactionSource `json:"source"`
	// ReconciliationStatus is PENDING, CONFIRMED, IGNORED or DUPLICATE.
	ReconciliationStatus types.BankTransactionStatus `json:"reconciliation_status"`
	// Processing is true while the line's statement file is being classified and its match is not stored yet.
	Processing bool `json:"processing"`
	// Match is the system's suggestion; it never changes the person's customer or split.
	Match *PaymentMatchResponse `json:"match,omitempty"`
	// Customer and Split are the person's choice: editable while PENDING, frozen once CONFIRMED.
	Customer *PaymentCustomer              `json:"customer,omitempty"`
	Split    *BankTransactionSplitResponse `json:"split,omitempty"`
	// Payments are what the current confirmation wrote, in any status: one per invoice, and one to the wallet for credit.
	Payments    []*BankTransactionPaymentResponse `json:"payments"`
	ConfirmedBy *string                           `json:"confirmed_by,omitempty"`
	// ConfirmedByName names who confirmed: the user's name, else email; "Bank auto-apply" for the system.
	ConfirmedByName *string                        `json:"confirmed_by_name,omitempty"`
	ConfirmedAt     *time.Time                     `json:"confirmed_at,omitempty"`
	Ignore          *BankTransactionIgnoreResponse `json:"ignore,omitempty"`
	DuplicateOf     *string                        `json:"duplicate_of_id,omitempty"`
	// CanUndo says whether a confirmed line can be reopened; UndoBlockedReason says why not.
	CanUndo           bool      `json:"can_undo"`
	UndoBlockedReason *string   `json:"undo_blocked_reason,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// TransactionResponse is one row of the transactions surface: a bank statement line, or a payment that arrived
// without one. Kind says which of BankTransaction and Payment is set.
type TransactionResponse struct {
	Kind       types.TransactionKind `json:"kind"`
	ID         string                `json:"id"`
	Amount     decimal.Decimal       `json:"amount" swaggertype:"string"`
	Currency   string                `json:"currency"`
	ReceivedAt time.Time             `json:"received_at"`
	// Status is the bank line's reconciliation_status or the payment's payment_status.
	Status string `json:"status"`
	// MatchedBy is SYSTEM on payment rows and auto-applied bank lines, USER on a bank line a person confirmed, and
	// absent on a bank line not confirmed.
	MatchedBy       types.TransactionMatchedBy `json:"matched_by,omitempty"`
	Customer        *PaymentCustomer           `json:"customer,omitempty"`
	BankTransaction *BankTransactionResponse   `json:"bank_transaction,omitempty"`
	Payment         *PaymentResponse           `json:"payment,omitempty"`
}

// ListTransactionsResponse is a page of the transactions surface.
type ListTransactionsResponse struct {
	Items      []*TransactionResponse   `json:"items"`
	Pagination types.PaginationResponse `json:"pagination"`
	// Summary is set with include=summary.
	Summary *TransactionSummaryResponse `json:"summary,omitempty"`
}

// UpdateBankTransactionRequest is the person's customer and split for a PENDING line. A field left out stays as it is;
// an empty customer_id clears the choice.
type UpdateBankTransactionRequest struct {
	CustomerID *string                     `json:"customer_id,omitempty" validate:"omitempty,max=50"`
	Split      *types.BankTransactionSplit `json:"split,omitempty"`
}

func (r *UpdateBankTransactionRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ConfirmBankTransactionRequest confirms a PENDING line. Customer and split default to the person's saved choice, else
// the suggestion. Confirming a line that is already CONFIRMED returns it unchanged, so a retry is safe.
type ConfirmBankTransactionRequest struct {
	CustomerID *string                     `json:"customer_id,omitempty" validate:"omitempty,max=50"`
	Split      *types.BankTransactionSplit `json:"split,omitempty"`
}

func (r *ConfirmBankTransactionRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ConfirmBatchRequest confirms the named lines, or else every PENDING EXACT_MATCH line received in the range, as
// suggested.
type ConfirmBatchRequest struct {
	IDs          []string   `json:"ids,omitempty" validate:"omitempty,max=500,dive,max=50"`
	ReceivedFrom *time.Time `json:"received_from,omitempty"`
	ReceivedTo   *time.Time `json:"received_to,omitempty"`
	// Currency keeps only lines in this currency, so a batch never confirms money the person is not looking at.
	Currency string `json:"currency,omitempty" validate:"omitempty,max=10"`
	// AutoApply selects the PENDING lines the auto-apply rule would confirm, at the setting's min_confidence, instead
	// of the exact suggestions; it needs no ids or date range. The lines are confirmed by the person who sends it.
	AutoApply bool `json:"auto_apply,omitempty"`
	// DryRun confirms nothing: the response counts the lines that qualify (would_confirm) and lists them as skipped
	// items with result would_confirm.
	DryRun bool `json:"dry_run,omitempty"`
}

// Validate requires ids, a date range or auto_apply, so a batch never confirms every exact suggestion of the
// environment at once.
func (r *ConfirmBatchRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if len(r.IDs) == 0 && r.ReceivedFrom == nil && r.ReceivedTo == nil && !r.AutoApply {
		return ierr.NewError("ids or a date range is required").
			WithHint("Send the lines' ids, or received_from and/or received_to to confirm the exact suggestions in that range").
			Mark(ierr.ErrValidation)
	}
	if r.ReceivedFrom != nil && r.ReceivedTo != nil && r.ReceivedFrom.After(*r.ReceivedTo) {
		return ierr.NewError("received_from is after received_to").WithHint("Send a date range that starts before it ends").Mark(ierr.ErrValidation)
	}
	return nil
}

// ConfirmBatchItem is one line's outcome: confirmed, already_confirmed, skipped (not an exact suggestion) or failed.
type ConfirmBatchItem struct {
	ID     string `json:"id"`
	Result string `json:"result"`
	Error  string `json:"error,omitempty"`
}

// ConfirmBatchResponse counts the outcomes.
type ConfirmBatchResponse struct {
	Confirmed        int `json:"confirmed"`
	AlreadyConfirmed int `json:"already_confirmed"`
	Skipped          int `json:"skipped"`
	Failed           int `json:"failed"`
	// WouldConfirm counts the qualifying lines of a dry run, and ByCurrency their count and amount per currency.
	WouldConfirm int                         `json:"would_confirm"`
	ByCurrency   []ConfirmBatchCurrencyTotal `json:"by_currency,omitempty"`
	Items        []*ConfirmBatchItem         `json:"items"`
}

// ConfirmBatchCurrencyTotal is one currency's qualifying lines in a dry run.
type ConfirmBatchCurrencyTotal struct {
	Currency string          `json:"currency"`
	Count    int             `json:"count"`
	Amount   decimal.Decimal `json:"amount" swaggertype:"string"`
}

// BankTransactionReasonRequest carries the reason for ignoring or reopening a line.
type BankTransactionReasonRequest struct {
	Reason string `json:"reason" validate:"required,max=500"`
}

func (r *BankTransactionReasonRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	return validator.ValidateRequest(r)
}

// MarkDuplicateRequest names the line this one repeats.
type MarkDuplicateRequest struct {
	DuplicateOfID string `json:"duplicate_of_id" validate:"required,max=50"`
}

func (r *MarkDuplicateRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ClassifyBankTransactionsRequest classifies the named PENDING lines again, or every PENDING line when none is named.
type ClassifyBankTransactionsRequest struct {
	IDs []string `json:"ids,omitempty" validate:"omitempty,max=1000,dive,max=50"`
}

func (r *ClassifyBankTransactionsRequest) Validate() error {
	return validator.ValidateRequest(r)
}

// ClassifyBankTransactionsResponse counts the classifications written.
type ClassifyBankTransactionsResponse struct {
	Classified int                               `json:"classified"`
	Counts     map[types.MatchClassification]int `json:"counts"`
	Version    string                            `json:"version"`
}

// InvoicePaymentCandidate is a PENDING bank line that could pay an invoice.
type InvoicePaymentCandidate struct {
	BankTransaction *BankTransactionResponse `json:"bank_transaction"`
	AmountToApply   decimal.Decimal          `json:"amount_to_apply" swaggertype:"string"`
	Reasons         []string                 `json:"reasons"`
}

// InvoicePaymentCandidatesResponse lists candidates best first.
type InvoicePaymentCandidatesResponse struct {
	InvoiceID string                     `json:"invoice_id"`
	Items     []*InvoicePaymentCandidate `json:"items"`
}

// PaymentImportRequest is the choices sent with a statement file, as multipart form fields beside it, for both a
// preview and a commit. Anything left out is detected from the file or taken from the bank account's last import.
type PaymentImportRequest struct {
	// Mapping names the column for each field (form field: a JSON object).
	Mapping types.StatementMapping `json:"mapping,omitempty" validate:"omitempty,max=20,dive,max=255"`
	// DateOrder says how numeric dates read; commit requires it when the preview's date_order_source is GUESSED.
	DateOrder types.StatementDateOrder `json:"date_order,omitempty" validate:"omitempty,oneof=DAY_FIRST MONTH_FIRST"`
	// BankAccountLabel is the account the person chose (a known account's label, or a new one). It wins over what the
	// statement says, on preview and commit; required when the statement names no account number.
	BankAccountLabel string `json:"bank_account_label,omitempty" validate:"omitempty,max=255"`
	// Currency is used for rows without a currency column.
	Currency string `json:"currency,omitempty" validate:"omitempty,len=3"`
	// HeaderRowIndex is the zero-based row of the sheet holding the column names.
	HeaderRowIndex *int `json:"header_row_index,omitempty" validate:"omitempty,min=0"`
	// Sheet is the worksheet to read (XLS and XLSX).
	Sheet *string `json:"sheet,omitempty" validate:"omitempty,max=100"`
	// ConfirmDateOrder imports the file although the response's date_order_warning says the other order reads more
	// credits; those credits are left out.
	ConfirmDateOrder bool `json:"confirm_date_order,omitempty"`
	// EnteredLines are credits a person typed on the import screen (form field: a JSON array): new ones, or an
	// unreadable row of the file rewritten (source_row_index). They are deduplicated, written and classified like the
	// file's rows.
	EnteredLines []EnteredStatementLine `json:"entered_lines,omitempty" validate:"omitempty,max=500,dive"`
}

// EnteredStatementLine is one credit a person typed.
type EnteredStatementLine struct {
	// SourceRowIndex is the rows[].index of the UNPARSEABLE row this line stands for; omit it for a new line.
	SourceRowIndex *int `json:"source_row_index,omitempty" validate:"omitempty,min=1"`
	// Date is the value date, YYYY-MM-DD.
	Date string `json:"date" validate:"required,datetime=2006-01-02"`
	// Amount is the credit, greater than zero.
	Amount decimal.Decimal `json:"amount" swaggertype:"string"`
	// Currency defaults to the statement's currency.
	Currency  string `json:"currency,omitempty" validate:"omitempty,len=3"`
	Payer     string `json:"payer,omitempty" validate:"omitempty,max=255"`
	Reference string `json:"reference,omitempty" validate:"omitempty,max=255"`
	Narration string `json:"narration,omitempty" validate:"omitempty,max=1000"`
}

func (r *PaymentImportRequest) Validate() error {
	r.BankAccountLabel = strings.Join(strings.Fields(r.BankAccountLabel), " ")
	return validator.ValidateRequest(r)
}

// PaymentImportResponse is what importing a statement file does (status PREVIEWED) or did (COMMITTED): its detected
// mapping, row outcomes and counts. Nothing is stored for a preview.
type PaymentImportResponse struct {
	FileName string `json:"file_name"`
	// ContentSHA256 identifies the file; its bank transactions carry it in file_sha256.
	ContentSHA256 string                    `json:"content_sha256"`
	Status        types.PaymentImportStatus `json:"status"`
	// BankAccountLabel is the account in use: the person's choice when bank_account_chosen, else the detected one.
	BankAccountLabel *string `json:"bank_account_label,omitempty"`
	// BankAccountChosen is true when the account is the one the person sent; detection never replaces it.
	BankAccountChosen bool `json:"bank_account_chosen"`
	// KnownAccounts are the environment's remembered bank accounts, for the account picker.
	KnownAccounts []types.KnownBankAccount `json:"known_accounts"`
	Currency      *string                  `json:"currency,omitempty"`
	Headers       []string                 `json:"headers"`
	// SampleRows are the first data rows as raw cell text, aligned with headers.
	SampleRows [][]string `json:"sample_rows"`
	// TopRows are the first 20 non-blank rows of the sheet read, from its first row and including the header, for
	// choosing the header row; index counts blank rows like header_row_index.
	TopRows []PaymentImportRawRow  `json:"top_rows"`
	Mapping types.StatementMapping `json:"mapping"`
	// MissingColumns are the mapping keys still needed before commit: date, narration, amount (credit or signed).
	MissingColumns []types.StatementColumn `json:"missing_columns"`
	// HeaderRowIndex is the zero-based row of the sheet holding the column names; Sheet and SheetNames are set for
	// XLS and XLSX.
	HeaderRowIndex      *int                       `json:"header_row_index,omitempty"`
	Sheet               *string                    `json:"sheet,omitempty"`
	SheetNames          []string                   `json:"sheet_names,omitempty"`
	DetectedBankAccount *types.DetectedBankAccount `json:"detected_bank_account,omitempty"`
	DetectedCurrency    *types.DetectedCurrency    `json:"detected_currency,omitempty"`
	// DateOrder is how numeric dates were read; when DateOrderSource is GUESSED, commit must send date_order.
	DateOrder       *types.StatementDateOrder       `json:"date_order,omitempty"`
	DateOrderSource *types.StatementDateOrderSource `json:"date_order_source,omitempty"`
	// SuggestedDateOrder is the order the file proves (a day above 12) when the chosen one differs; preselect it.
	SuggestedDateOrder *types.StatementDateOrder `json:"suggested_date_order,omitempty"`
	// DateOrderWarning is set when the other date order reads credits the chosen one leaves unreadable; commit
	// refuses until date_order changes or confirm_date_order is sent.
	DateOrderWarning *types.DateOrderWarning `json:"date_order_warning,omitempty"`
	// UnreadableCredits counts the UNPARSEABLE rows whose amount is a credit, apart from other unreadable rows.
	UnreadableCredits int `json:"unreadable_credits"`
	// Summary counts rows per status (NEW, ALREADY_IMPORTED, CONFLICT, DEBIT_IGNORED, UNPARSEABLE) and, after commit,
	// created.
	Summary map[string]int       `json:"summary"`
	Rows    []types.StatementRow `json:"rows"`
	// NewLines is how many rows a commit would write (the NEW rows); commit refuses a file with none.
	NewLines int `json:"new_lines"`
	// AlreadyImportedFile is this same file's earlier import in the environment, if any.
	AlreadyImportedFile *paymentmatching.ImportedFile `json:"already_imported_file,omitempty"`
	// ClassificationPending is set on a commit that created bank transactions: they are classified in the background,
	// the AI reading each first. Poll GET /bank-transactions/imports/{content_sha256}/progress until it is ready.
	ClassificationPending bool `json:"classification_pending,omitempty"`
	// Progress is the file's classification progress when the commit answered; commit only.
	Progress *PaymentImportProgressResponse `json:"progress,omitempty"`
	// CurrencyTotals are the readable credits and the NEW ones per currency, by currency code; never summed across
	// currencies.
	CurrencyTotals []PaymentImportCurrencyTotal `json:"currency_totals"`
}

// PaymentImportCurrencyTotal counts and sums one currency's credits in a statement: the readable ones (new, already
// imported or conflicting) and the new ones a commit writes.
type PaymentImportCurrencyTotal struct {
	Currency     string          `json:"currency"`
	CreditCount  int             `json:"credit_count"`
	CreditAmount decimal.Decimal `json:"credit_amount" swaggertype:"string"`
	NewCount     int             `json:"new_count"`
	NewAmount    decimal.Decimal `json:"new_amount" swaggertype:"string"`
	// UnreadableCount and UnreadableAmount are the UNPARSEABLE rows of this currency whose amount is a credit.
	UnreadableCount  int             `json:"unreadable_count"`
	UnreadableAmount decimal.Decimal `json:"unreadable_amount" swaggertype:"string"`
}

// countUnreadableCredits counts the UNPARSEABLE rows whose amount reads as a credit.
func countUnreadableCredits(rows []types.StatementRow) int {
	count := 0
	for _, row := range rows {
		if row.Status != types.StatementRowStatusUnparseable {
			continue
		}
		if amount, err := decimal.NewFromString(row.Amount); err == nil && amount.IsPositive() {
			count++
		}
	}
	return count
}

// newPaymentImportCurrencyTotals totals the credit rows per currency, ordered by currency code.
func newPaymentImportCurrencyTotals(rows []types.StatementRow) []PaymentImportCurrencyTotal {
	byCurrency := map[string]*PaymentImportCurrencyTotal{}
	for _, row := range rows {
		amount, err := decimal.NewFromString(row.Amount)
		if err != nil || row.Currency == "" || !amount.IsPositive() {
			continue
		}
		total, ok := byCurrency[row.Currency]
		if !ok {
			total = &PaymentImportCurrencyTotal{Currency: row.Currency}
			byCurrency[row.Currency] = total
		}
		if row.Status == types.StatementRowStatusUnparseable {
			total.UnreadableCount++
			total.UnreadableAmount = total.UnreadableAmount.Add(amount)
			continue
		}
		total.CreditCount++
		total.CreditAmount = total.CreditAmount.Add(amount)
		if row.Status == types.StatementRowStatusNew {
			total.NewCount++
			total.NewAmount = total.NewAmount.Add(amount)
		}
	}

	totals := make([]PaymentImportCurrencyTotal, 0, len(byCurrency))
	for _, total := range byCurrency {
		totals = append(totals, *total)
	}
	sort.Slice(totals, func(i, j int) bool { return totals[i].Currency < totals[j].Currency })
	return totals
}

// PaymentImportProgressResponse is how far a statement file's bank transactions got through classification.
type PaymentImportProgressResponse struct {
	ContentSHA256 string `json:"content_sha256"`
	FileName      string `json:"file_name"`
	// State is running while this server classifies the file, ready once every row is classified, and interrupted
	// when rows are left unclassified with no run in flight (resume with POST .../classify).
	State     types.PaymentImportRunState `json:"state"`
	Total     int                         `json:"total"`
	StartedAt *time.Time                  `json:"started_at,omitempty"`
	// ETASeconds is an estimate while running, from the run's rate so far; null otherwise.
	ETASeconds *int                              `json:"eta_seconds" extensions:"x-nullable"`
	Steps      []PaymentImportProgressStep       `json:"steps"`
	AI         PaymentImportAIProgress           `json:"ai"`
	Counts     map[types.MatchClassification]int `json:"counts"`
	// AIRetried, on a Resume response only, counts the lines Resume asked the AI about again.
	AIRetried int `json:"ai_retried,omitempty"`
}

// PaymentImportProgressStep is one step of the progress screen.
type PaymentImportProgressStep struct {
	Key   types.PaymentImportStep      `json:"key"`
	State types.PaymentImportStepState `json:"state"`
	Done  int                          `json:"done"`
	Total int                          `json:"total"`
	// Percent is done/total while working, 100 when done and 0 while queued (done may still count lines an
	// interrupted run finished).
	Percent int `json:"percent"`
}

// PaymentImportAIProgress counts the AI's answers so far: read, failed (or timed out), and skipped (budget or no model).
type PaymentImportAIProgress struct {
	OK      int `json:"ok"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
	// Retryable counts the lines Resume would ask the AI about again: no person's choice and a failed, timed-out or
	// over-allowance call; 0 while the AI is not configured.
	Retryable int `json:"retryable"`
}

// PaymentImportFileResponse is one imported statement file: filter transactions by it with file_sha256.
type PaymentImportFileResponse struct {
	ContentSHA256 string `json:"content_sha256"`
	// FileName is the name the file was first imported under.
	FileName        string    `json:"file_name"`
	FirstImportedAt time.Time `json:"first_imported_at"`
	// Lines counts the bank transactions the file wrote; Pending those still PENDING.
	Lines   int `json:"lines"`
	Pending int `json:"pending"`
	// Currencies are the lines' currencies, lowercase; usually one.
	Currencies []string `json:"currencies"`
}

// ListPaymentImportsResponse is the imported statement files, newest first.
type ListPaymentImportsResponse struct {
	Items      []*PaymentImportFileResponse `json:"items"`
	Pagination types.PaginationResponse     `json:"pagination"`
}

func NewListPaymentImportsResponse(files []*paymentmatching.StatementFile, total int, filter *types.QueryFilter) *ListPaymentImportsResponse {
	items := make([]*PaymentImportFileResponse, 0, len(files))
	for _, f := range files {
		items = append(items, &PaymentImportFileResponse{
			ContentSHA256:   f.ContentSHA256,
			FileName:        f.FileName,
			FirstImportedAt: f.FirstImportedAt,
			Lines:           f.Lines,
			Pending:         f.Pending,
			Currencies:      f.Currencies,
		})
	}
	return &ListPaymentImportsResponse{Items: items, Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset())}
}

func NewPaymentImportResponse(i *paymentmatching.Import) *PaymentImportResponse {
	return &PaymentImportResponse{
		FileName:            i.FileName,
		ContentSHA256:       i.ContentSHA256,
		Status:              i.ImportStatus,
		BankAccountLabel:    i.BankAccountLabel,
		BankAccountChosen:   i.BankAccountChosen,
		KnownAccounts:       append([]types.KnownBankAccount{}, i.KnownAccounts...),
		Currency:            i.Currency,
		Headers:             i.Headers,
		SampleRows:          append([][]string{}, i.RawRows[:min(len(i.RawRows), paymentImportSampleRows)]...),
		TopRows:             newPaymentImportRawRows(i.TopRows),
		Mapping:             i.Mapping,
		MissingColumns:      i.Mapping.MissingColumns(),
		HeaderRowIndex:      i.HeaderRowIndex,
		Sheet:               i.Sheet,
		SheetNames:          sheetNames(i.Sheets),
		DetectedBankAccount: i.DetectedBankAccount,
		DetectedCurrency:    i.DetectedCurrency,
		DateOrder:           i.DateOrder,
		DateOrderSource:     i.DateOrderSource,
		Summary:             i.Summary,
		Rows:                i.Rows,
		NewLines:            i.NewLines,
		AlreadyImportedFile: i.AlreadyImportedFile,
		CurrencyTotals:      newPaymentImportCurrencyTotals(i.Rows),
		SuggestedDateOrder:  i.SuggestedDateOrder,
		DateOrderWarning:    i.DateOrderWarning,
		UnreadableCredits:   countUnreadableCredits(i.Rows),
	}
}

// PaymentImportRawRow is one row of the sheet as text and its zero-based position in the sheet.
type PaymentImportRawRow struct {
	Index int      `json:"index"`
	Cells []string `json:"cells"`
}

func newPaymentImportRawRows(rows []paymentmatching.RawRow) []PaymentImportRawRow {
	out := make([]PaymentImportRawRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, PaymentImportRawRow{Index: r.Index, Cells: r.Cells})
	}
	return out
}

// paymentImportSampleRows is how many raw data rows an import response shows.
const paymentImportSampleRows = 10

// sheetNames lists a workbook's sheets, or nil for a single unnamed sheet (CSV, HTML).
func sheetNames(sheets []types.StatementSheet) []string {
	if len(sheets) <= 1 && (len(sheets) == 0 || sheets[0].Name == "") {
		return nil
	}
	names := make([]string, 0, len(sheets))
	for _, sheet := range sheets {
		names = append(names, sheet.Name)
	}
	return names
}
