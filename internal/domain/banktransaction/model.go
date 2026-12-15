package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/banktransaction/split"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/suggestion"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// BankTransaction is one bank statement line, staged until a person confirms where its money goes: the line as read,
// its classification and the person's customer and split (editable while pending).
type BankTransaction struct {
	ID string `json:"id"`
	// IdempotencyKey dedupes a line: the bank's transaction id within its account when the statement has one, else the row's content.
	IdempotencyKey string          `json:"idempotency_key"`
	FileSHA256     string          `json:"file_sha256"`
	FileName       string          `json:"file_name"`
	Amount         decimal.Decimal `json:"amount" swaggertype:"string"`
	Currency       string          `json:"currency"`
	ValueDate      time.Time       `json:"value_date"`
	Narration      string          `json:"narration" activity:"drop"`
	PayerName      string          `json:"payer_name" activity:"drop"`
	// Source is how the line reached flexprice.
	Source types.BankTransactionSource `json:"source"`

	ReconciliationStatus types.BankTransactionStatus `json:"reconciliation_status"`
	// ReconciliationReason is the reason a person gave for the last ignore or reopen; the audit log keeps every one.
	ReconciliationReason string `json:"reconciliation_reason"`

	Classification types.MatchClassification `json:"classification"`
	ClassifiedAt   *time.Time                `json:"classified_at,omitempty"`
	// Suggestions is what matching suggests, one entry per type; CustomerID and Split hold only what a person chose.
	Suggestions suggestion.Suggestions `json:"suggestions,omitempty" activity:"drop"`

	CustomerID  *string      `json:"customer_id,omitempty"`
	Split       *split.Split `json:"split,omitempty"`
	ConfirmedBy string       `json:"confirmed_by"`
	ConfirmedAt *time.Time   `json:"confirmed_at,omitempty"`

	EnvironmentID string `json:"environment_id"`
	types.BaseModel
}

// IsPending reports a line still waiting for a person.
func (b *BankTransaction) IsPending() bool {
	return b != nil && b.ReconciliationStatus == types.BankTransactionStatusPending
}

func FromEnt(e *ent.BankTransaction) *BankTransaction {
	if e == nil {
		return nil
	}
	return &BankTransaction{
		ID:                   e.ID,
		IdempotencyKey:       e.IdempotencyKey,
		FileSHA256:           e.FileSha256,
		FileName:             e.FileName,
		Amount:               e.Amount,
		Currency:             e.Currency,
		ValueDate:            e.ValueDate,
		Narration:            e.Narration,
		PayerName:            e.PayerName,
		Source:               e.Source,
		ReconciliationStatus: e.ReconciliationStatus,
		ReconciliationReason: e.ReconciliationReason,
		Classification:       e.Classification,
		ClassifiedAt:         e.ClassifiedAt,
		Suggestions:          e.Suggestions,
		CustomerID:           e.CustomerID,
		Split:                e.Split,
		ConfirmedBy:          e.ConfirmedBy,
		ConfirmedAt:          e.ConfirmedAt,
		EnvironmentID:        e.EnvironmentID,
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
