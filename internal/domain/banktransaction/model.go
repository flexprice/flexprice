package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// BankTransaction is one bank statement line, staged until a person confirms where its money goes: the line as read,
// the system's suggestion (written only by matching) and the person's customer and split (editable while PENDING).
type BankTransaction struct {
	ID             string          `json:"id"`
	Fingerprint    string          `json:"fingerprint"`
	TransactionKey *string         `json:"transaction_key,omitempty" activity:"drop"`
	FileSHA256     *string         `json:"file_sha256,omitempty"`
	FileName       *string         `json:"file_name,omitempty"`
	Amount         decimal.Decimal `json:"amount" swaggertype:"string"`
	Currency       string          `json:"currency"`
	ValueDate      time.Time       `json:"value_date"`
	Narration      *string         `json:"narration,omitempty" activity:"drop"`
	PayerName      *string         `json:"payer_name,omitempty" activity:"drop"`
	PayerAccount   *string         `json:"payer_account,omitempty" activity:"drop"`
	// Source is how the line reached flexprice.
	Source types.BankTransactionSource `json:"source"`

	ReconciliationStatus types.BankTransactionStatus `json:"reconciliation_status"`
	// ReconciliationReason is the reason a person gave for the last ignore or undo; the audit log keeps every one.
	ReconciliationReason *string `json:"reconciliation_reason,omitempty"`
	DuplicateOfID        *string `json:"duplicate_of_id,omitempty"`

	Classification        *types.MatchClassification  `json:"classification,omitempty"`
	ClassificationVersion *string                     `json:"classification_version,omitempty"`
	ClassifiedAt          *time.Time                  `json:"classified_at,omitempty"`
	SuggestedCustomerID   *string                     `json:"suggested_customer_id,omitempty"`
	SuggestedSplit        *types.BankTransactionSplit `json:"suggested_split,omitempty"`
	// MatchEvidence explains the suggestion: signals, reasons, the AI's answer, confidence, rule, candidates, and
	// whether the payer name was guessed from the narration.
	MatchEvidence *types.MatchEvidence `json:"match_evidence,omitempty" activity:"drop"`

	CustomerID  *string                     `json:"customer_id,omitempty"`
	Split       *types.BankTransactionSplit `json:"split,omitempty"`
	ConfirmedBy *string                     `json:"confirmed_by,omitempty"`
	ConfirmedAt *time.Time                  `json:"confirmed_at,omitempty"`

	EnvironmentID string `json:"environment_id"`
	types.BaseModel
}

// IsPending reports a line still waiting for a person: matching may suggest, and the person may edit.
func (b *BankTransaction) IsPending() bool {
	return b != nil && b.ReconciliationStatus == types.BankTransactionStatusPending
}

// HasPersonChoice reports a line where a person saved a customer or a split.
func (b *BankTransaction) HasPersonChoice() bool {
	return b.CustomerID != nil || b.Split != nil
}

// ChosenCustomerID is the customer the line's money is placed with: the person's choice, else the suggestion.
func (b *BankTransaction) ChosenCustomerID() string {
	if b.CustomerID != nil && *b.CustomerID != "" {
		return *b.CustomerID
	}
	if b.SuggestedCustomerID != nil {
		return *b.SuggestedCustomerID
	}
	return ""
}

// ChosenSplit is where the line's money goes: the person's split, else the suggestion.
func (b *BankTransaction) ChosenSplit() *types.BankTransactionSplit {
	if b.Split != nil {
		return b.Split
	}
	return b.SuggestedSplit
}

func FromEnt(e *ent.BankTransaction) *BankTransaction {
	if e == nil {
		return nil
	}
	return &BankTransaction{
		ID:                    e.ID,
		Fingerprint:           e.Fingerprint,
		TransactionKey:        e.TransactionKey,
		FileSHA256:            e.FileSha256,
		FileName:              e.FileName,
		Amount:                e.Amount,
		Currency:              e.Currency,
		ValueDate:             e.ValueDate,
		Narration:             e.Narration,
		PayerName:             e.PayerName,
		PayerAccount:          e.PayerAccount,
		Source:                e.Source,
		ReconciliationStatus:  e.ReconciliationStatus,
		ReconciliationReason:  e.ReconciliationReason,
		DuplicateOfID:         e.DuplicateOfID,
		Classification:        e.Classification,
		ClassificationVersion: e.ClassificationVersion,
		ClassifiedAt:          e.ClassifiedAt,
		SuggestedCustomerID:   e.SuggestedCustomerID,
		SuggestedSplit:        e.SuggestedSplit,
		MatchEvidence:         e.MatchEvidence,
		CustomerID:            e.CustomerID,
		Split:                 e.Split,
		ConfirmedBy:           e.ConfirmedBy,
		ConfirmedAt:           e.ConfirmedAt,
		EnvironmentID:         e.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
		},
	}
}

// Evidence is the line's match evidence, never nil.
func (b *BankTransaction) Evidence() *types.MatchEvidence {
	if b.MatchEvidence == nil {
		return &types.MatchEvidence{}
	}
	return b.MatchEvidence
}
