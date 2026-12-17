package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// MaxBankStatementBytes caps an uploaded bank statement file.
const MaxBankStatementBytes = 10 << 20

// MaxBankStatementCellRunes caps a statement cell's text; a longer cell is cut when the file is read.
const MaxBankStatementCellRunes = 1000

// StatementRowStatus says what reading a statement row found.
type StatementRowStatus string

const (
	StatementRowStatusNew             StatementRowStatus = "new"
	StatementRowStatusAlreadyImported StatementRowStatus = "already_imported"
	StatementRowStatusDebitIgnored    StatementRowStatus = "debit_ignored"
	StatementRowStatusUnparseable     StatementRowStatus = "unparseable"
)

// StatementDateOrder says how a bank account's numeric dates read: 04/05/2026 is 4 May (day first) or April 5.
type StatementDateOrder string

const (
	StatementDateOrderDayFirst   StatementDateOrder = "day_first"
	StatementDateOrderMonthFirst StatementDateOrder = "month_first"
)

func (o StatementDateOrder) Validate() error {
	allowed := []StatementDateOrder{StatementDateOrderDayFirst, StatementDateOrderMonthFirst}
	if !lo.Contains(allowed, o) {
		return ierr.NewErrorf("unknown date order %q", o).
			WithHint("date_order is day_first or month_first").
			WithReportableDetails(map[string]any{"allowed": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// BankAccountSource says where a statement's bank account was read from.
type BankAccountSource string

const (
	BankAccountSourceStatement BankAccountSource = "statement"
	BankAccountSourceColumn    BankAccountSource = "column"
	BankAccountSourceFilename  BankAccountSource = "filename"
	BankAccountSourceNone      BankAccountSource = "none"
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

func (c StatementColumn) Validate() error {
	allowed := []StatementColumn{
		StatementColumnDate, StatementColumnNarration, StatementColumnCredit, StatementColumnDebit, StatementColumnAmount,
		StatementColumnReference, StatementColumnBalance, StatementColumnCurrency, StatementColumnTxnID,
		StatementColumnPayer, StatementColumnDrCr, StatementColumnPayerAccount, StatementColumnAccount,
	}
	if !lo.Contains(allowed, c) {
		return ierr.NewErrorf("unknown statement column %q", c).
			WithHint("Map the file's headers to known statement columns").
			WithReportableDetails(map[string]any{"allowed": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// IsCreditOrDebit reports whether the column is one of the credit and debit pair, the alternative to a signed amount.
func (c StatementColumn) IsCreditOrDebit() bool {
	return c == StatementColumnCredit || c == StatementColumnDebit
}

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
