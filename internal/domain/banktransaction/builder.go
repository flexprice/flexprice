package banktransaction

import (
	"time"

	"github.com/flexprice/flexprice/internal/domain/suggestion"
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
func (bb *Builder) WithSplit(placed *Split) *Builder {
	bb.b.Split = placed
	return bb
}

// Confirm places the line's money with the customer as split, confirmed by by at at.
func (bb *Builder) Confirm(customerID string, placed *Split, by string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusConfirmed
	bb.b.CustomerID, bb.b.Split = lo.EmptyableToPtr(customerID), placed
	bb.b.ConfirmedBy, bb.b.ConfirmedAt = by, &at
	bb.b.UpdatedAt = at
	return bb
}

// Classify records what matching suggests for a pending line: its classification and suggestions, each replacing the
// line's suggestion of its type. The customer and split a person chose are left alone.
func (bb *Builder) Classify(classification types.MatchClassification, at time.Time, suggestions ...*suggestion.Suggestion) *Builder {
	bb.b.Classification, bb.b.ClassifiedAt = classification, &at
	merged := append(suggestion.Suggestions{}, bb.b.Suggestions...)
	for _, s := range suggestions {
		merged = merged.Upsert(s)
	}
	bb.b.Suggestions = merged
	bb.b.UpdatedAt = at
	return bb
}

// Unclassify returns a pending line to matching: no classification yet.
func (bb *Builder) Unclassify(at time.Time) *Builder {
	bb.b.Classification, bb.b.ClassifiedAt, bb.b.Suggestions = "", nil, nil
	bb.b.UpdatedAt = at
	return bb
}

// Reopen returns an ignored line to pending for reason.
func (bb *Builder) Reopen(reason string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusPending
	bb.b.ReconciliationReason = reason
	bb.b.UpdatedAt = at
	return bb
}

// Ignore sets the line aside for reason.
func (bb *Builder) Ignore(reason string, at time.Time) *Builder {
	bb.b.ReconciliationStatus = types.BankTransactionStatusIgnored
	bb.b.ReconciliationReason = reason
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
