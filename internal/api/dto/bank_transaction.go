package dto

import (
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/types"
)

// BankTransactionResponse is one bank statement line. suggestions are as matching stored them; customer_id and split
// are set once the line is confirmed.
type BankTransactionResponse struct {
	*bankline.BankTransaction
}

// ListBankTransactionsResponse is a page of bank lines; summary is set when the request asks for expand=summary.
type ListBankTransactionsResponse struct {
	Items      []*BankTransactionResponse `json:"items"`
	Pagination types.PaginationResponse   `json:"pagination"`
	Summary    *bankline.Summary          `json:"summary,omitempty"`
}

// ConfirmBankTransactionRequest is the customer a line paid and the amount it pays each invoice; what the lines leave
// stays on the bank line as unapplied.
type ConfirmBankTransactionRequest struct {
	CustomerID string          `json:"customer_id"`
	Lines      []bankline.Line `json:"lines" validate:"required,min=1,max=100,dive"`
}

// BankTransactionReasonRequest is why a person ignored or reopened a line.
type BankTransactionReasonRequest struct {
	Reason string `json:"reason" validate:"max=500"`
}

// StatementImportResponse is what importing a statement did, or would do for a preview.
type StatementImportResponse struct {
	*bankline.StatementImport
}

// ListStatementImportsResponse is a page of the imported statement files, newest first.
type ListStatementImportsResponse struct {
	Items      []*bankline.StatementFile `json:"items"`
	Pagination types.PaginationResponse  `json:"pagination"`
}

// RetryStatementMatchingRequest is the optional body of a retry. Without all_pending only failed lines are reset.
type RetryStatementMatchingRequest struct {
	// AllPending resets every pending line no person has handled, whatever matching made of it.
	AllPending bool `json:"all_pending,omitempty"`
}

// RetryStatementMatchingResponse is the file's progress right after a retry, and how many lines went back to matching.
type RetryStatementMatchingResponse struct {
	*bankline.ImportProgress
	Reset int `json:"reset"`
}

// StatementImportProgressResponse is how far a statement file's classification got.
type StatementImportProgressResponse struct {
	*bankline.ImportProgress
}
