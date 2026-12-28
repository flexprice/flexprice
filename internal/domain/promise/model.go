// Package promise holds a customer's promises to pay an invoice.
package promise

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
)

// Promise is a customer's promise to pay an invoice, or one tranche of it. PromisedDate is a calendar date (midnight
// UTC); GraceUntil is the last instant the promise holds the invoice's reminders back.
type Promise struct {
	ID               string                       `json:"id"`
	EnvironmentID    string                       `json:"environment_id"`
	InvoiceID        string                       `json:"invoice_id"`
	CustomerID       string                       `json:"customer_id"`
	SourceEmailLogID *string                      `json:"source_email_log_id,omitempty"`
	TrancheGroupID   *string                      `json:"tranche_group_id,omitempty"`
	TrancheIndex     int                          `json:"tranche_index"`
	PromisedAmount   decimal.Decimal              `json:"promised_amount"`
	Currency         string                       `json:"currency"`
	PromisedDate     *time.Time                   `json:"promised_date,omitempty"`
	GraceDays        int                          `json:"grace_days"`
	GraceUntil       *time.Time                   `json:"grace_until,omitempty"`
	State            types.PromiseState           `json:"state"`
	Note             *string                      `json:"note,omitempty"`
	ResolvedAt       *time.Time                   `json:"resolved_at,omitempty"`
	ResolvedReason   *types.PromiseResolvedReason `json:"resolved_reason,omitempty"`
	types.BaseModel
}

// HoldsReminders reports whether the promise holds the invoice's reminders at now: it still needs a date, or its
// grace has not ended.
func (p *Promise) HoldsReminders(now time.Time) bool {
	switch p.State {
	case types.PromiseStateNeedsDate:
		return true
	case types.PromiseStateActive:
		return p.GraceUntil != nil && p.GraceUntil.After(now)
	}
	return false
}

// Resolved returns a copy of p moved out of its open state for reason at at.
func (p *Promise) Resolved(state types.PromiseState, reason types.PromiseResolvedReason, at time.Time) *Promise {
	next := *p
	next.State = state
	next.ResolvedReason = &reason
	next.ResolvedAt = &at
	return &next
}

// Dated returns a copy of p, active on date with its grace ending at graceUntil.
func (p *Promise) Dated(date time.Time, graceDays int, graceUntil time.Time) *Promise {
	next := *p
	next.State = types.PromiseStateActive
	next.PromisedDate = &date
	next.GraceDays = graceDays
	next.GraceUntil = &graceUntil
	return &next
}

func FromEnt(e *ent.Promise) *Promise {
	if e == nil {
		return nil
	}
	return &Promise{
		ID:               e.ID,
		EnvironmentID:    e.EnvironmentID,
		InvoiceID:        e.InvoiceID,
		CustomerID:       e.CustomerID,
		SourceEmailLogID: e.SourceEmailLogID,
		TrancheGroupID:   e.TrancheGroupID,
		TrancheIndex:     e.TrancheIndex,
		PromisedAmount:   e.PromisedAmount,
		Currency:         e.Currency,
		PromisedDate:     e.PromisedDate,
		GraceDays:        e.GraceDays,
		GraceUntil:       e.GraceUntil,
		State:            e.State,
		Note:             e.Note,
		ResolvedAt:       e.ResolvedAt,
		ResolvedReason:   e.ResolvedReason,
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

func FromEntList(list []*ent.Promise) []*Promise {
	out := make([]*Promise, 0, len(list))
	for _, e := range list {
		out = append(out, FromEnt(e))
	}
	return out
}
