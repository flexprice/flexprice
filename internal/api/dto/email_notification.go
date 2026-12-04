package dto

import (
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/validator"
	"strings"
)

// SendInvoiceEmailRequest overrides who receives an invoice email; empty To sends to the customer's
// invoice contact persons, else the customer's email.
// A repeated IdempotencyKey returns the email first sent with it.
type SendInvoiceEmailRequest struct {
	To             []string `json:"to,omitempty" validate:"omitempty,max=50,dive,email"`
	CC             []string `json:"cc,omitempty" validate:"omitempty,max=50,dive,email"`
	IdempotencyKey *string  `json:"idempotency_key,omitempty" validate:"omitempty,min=1,max=128"`
}

func (r *SendInvoiceEmailRequest) Validate() error {
	if err := validator.ValidateRequest(r); err != nil {
		return err
	}
	if r.IdempotencyKey != nil {
		for _, prefix := range []string{"collections_notice:", "playbook_reminder:", "reminder:"} {
			if strings.HasPrefix(*r.IdempotencyKey, prefix) {
				return ierr.NewError("reserved email idempotency key").WithHint("Choose a key outside the internal reminder and notice namespaces").Mark(ierr.ErrValidation)
			}
		}
	}
	return nil
}

// EmailLogResponse is one email sent to a customer and where its delivery stands.
type EmailLogResponse struct {
	*emaillog.EmailLog
}

type ListEmailLogsResponse = types.ListResponse[*EmailLogResponse]

func NewEmailLogResponse(e *emaillog.EmailLog) *EmailLogResponse {
	if e == nil {
		return nil
	}
	return &EmailLogResponse{EmailLog: e}
}
