package types

// MaxBankStatementBytes caps an uploaded bank statement file.
const MaxBankStatementBytes = 10 << 20

// StatementRowStatus says what reading a statement row found.
type StatementRowStatus string

const (
	StatementRowStatusNew          StatementRowStatus = "new"
	StatementRowStatusDebitIgnored StatementRowStatus = "debit_ignored"
	StatementRowStatusUnparseable  StatementRowStatus = "unparseable"
)

// StatementDateOrder says how a bank account's numeric dates read: 04/05/2026 is 4 May (day first) or April 5.
type StatementDateOrder string

const (
	StatementDateOrderDayFirst   StatementDateOrder = "day_first"
	StatementDateOrderMonthFirst StatementDateOrder = "month_first"
)

// BankAccountSource says where a statement's bank account was read from.
type BankAccountSource string

const (
	BankAccountSourceStatement BankAccountSource = "statement"
	BankAccountSourceColumn    BankAccountSource = "column"
	BankAccountSourceFilename  BankAccountSource = "filename"
	BankAccountSourceNone      BankAccountSource = "none"
)

// CurrencySource says where a statement's currency was read from.
type CurrencySource string

const (
	CurrencySourceColumn CurrencySource = "column"
	CurrencySourceHeader CurrencySource = "header"
	CurrencySourceSymbol CurrencySource = "symbol"
	CurrencySourceNone   CurrencySource = "none"
)

// StatementColumn is a field a statement column can map to.
type StatementColumn string

const (
	StatementColumnDate         StatementColumn = "date"
	StatementColumnNarration    StatementColumn = "narration"
	StatementColumnCredit       StatementColumn = "credit"
	StatementColumnDebit        StatementColumn = "debit"
	StatementColumnAmount       StatementColumn = "amount"
	StatementColumnReference    StatementColumn = "reference"
	StatementColumnBalance      StatementColumn = "balance"
	StatementColumnCurrency     StatementColumn = "currency"
	StatementColumnTxnID        StatementColumn = "transaction_id"
	StatementColumnPayer        StatementColumn = "payer"
	StatementColumnDrCr         StatementColumn = "dr_cr"
	StatementColumnPayerAccount StatementColumn = "payer_account"
	StatementColumnAccount      StatementColumn = "account"
)

// StatementMapping maps statement columns (by header) to fields.
type StatementMapping map[StatementColumn]string

// MissingColumns lists what a mapping still needs before a statement can be read: a date, a narration, and a credit
// or signed amount column.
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
