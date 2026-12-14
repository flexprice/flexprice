package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Builder changes a copy of a BankTransaction; the original is never mutated.
type Builder struct {
	b BankTransaction
}

// NewBuilder starts a builder from a copy of b.
func NewBuilder(b *BankTransaction) *Builder {
	return &Builder{b: *b}
}

// WithCustomerID sets the customer a person chose; nil clears the choice.
func (bb *Builder) WithCustomerID(customerID *string) *Builder {
	bb.b.CustomerID = customerID
	return bb
}

// WithSplit sets the split a person saved; nil clears it.
func (bb *Builder) WithSplit(split *types.BankTransactionSplit) *Builder {
	bb.b.Split = split
	return bb
}

// WithAutoApply records whether auto-apply confirmed the line and why it could not, on a copy of the evidence.
func (bb *Builder) WithAutoApply(applied bool, failure string) *Builder {
	evidence := *bb.b.Evidence()
	evidence.AutoApplied, evidence.AutoApplyError = applied, failure
	bb.b.MatchEvidence = &evidence
	return bb
}

// Confirm places the line's money with the customer as split, confirmed by by at at.
func (bb *Builder) Confirm(customerID string, split *types.BankTransactionSplit, by string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusConfirmed
	bb.b.CustomerID, bb.b.Split = lo.EmptyableToPtr(customerID), split
	bb.b.ConfirmedBy, bb.b.ConfirmedAt = lo.EmptyableToPtr(by), &at
	bb.b.UpdatedAt = at
	return bb
}

// Reopen returns the line to PENDING for reason, clearing its confirmation or its ignore or duplicate mark.
func (bb *Builder) Reopen(reason string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusPending
	bb.b.ConfirmedBy, bb.b.ConfirmedAt = nil, nil
	bb.b.ReconciliationReason, bb.b.DuplicateOfID = &reason, nil
	bb.b.UpdatedAt = at
	return bb
}

// Ignore sets the line aside for reason.
func (bb *Builder) Ignore(reason string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusIgnored
	bb.b.ReconciliationReason = &reason
	bb.b.UpdatedAt = at
	return bb
}

// MarkDuplicate records the line as a duplicate of another line.
func (bb *Builder) MarkDuplicate(duplicateOfID string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusDuplicate
	bb.b.DuplicateOfID = &duplicateOfID
	bb.b.UpdatedAt = at
	return bb
}

// WithUpdatedAt sets when the line last changed.
func (bb *Builder) WithUpdatedAt(at time.Time) *Builder {
	bb.b.UpdatedAt = at
	return bb
}

// Build returns the resulting bank transaction copy.
func (bb *Builder) Build() *BankTransaction {
	out := bb.b
	return &out
}
