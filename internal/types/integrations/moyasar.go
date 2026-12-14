package integrations

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type MoyasarPaymentStatus string

const (
	MoyasarPaymentStatusInitiated  MoyasarPaymentStatus = "initiated"
	MoyasarPaymentStatusAuthorized MoyasarPaymentStatus = "authorized"
	MoyasarPaymentStatusPaid       MoyasarPaymentStatus = "paid"
	MoyasarPaymentStatusCaptured   MoyasarPaymentStatus = "captured"
	MoyasarPaymentStatusFailed     MoyasarPaymentStatus = "failed"
	MoyasarPaymentStatusRefunded   MoyasarPaymentStatus = "refunded"
)

// IsSettled reports whether the payment's money has been taken.
func (s MoyasarPaymentStatus) IsSettled() bool {
	return s == MoyasarPaymentStatusPaid || s == MoyasarPaymentStatusCaptured
}

// ToFlexpricePaymentStatus maps a Moyasar payment status to a FlexPrice PaymentStatus.
func (s MoyasarPaymentStatus) ToFlexpricePaymentStatus() (types.PaymentStatus, error) {
	switch s {
	case MoyasarPaymentStatusPaid, MoyasarPaymentStatusCaptured:
		return types.PaymentStatusSucceeded, nil
	case MoyasarPaymentStatusFailed:
		return types.PaymentStatusFailed, nil
	default:
		return "", ierr.NewError("unmapped moyasar payment status").
			WithReportableDetails(map[string]interface{}{
				"moyasar_status": s,
			}).
			Mark(ierr.ErrInvalidOperation)
	}
}

// MoyasarInvoiceStatus is the status of a Moyasar invoice, the hosted page checkout pays through.
type MoyasarInvoiceStatus string

const (
	MoyasarInvoiceStatusInitiated MoyasarInvoiceStatus = "initiated"
	MoyasarInvoiceStatusOnHold    MoyasarInvoiceStatus = "on_hold"
	MoyasarInvoiceStatusPaid      MoyasarInvoiceStatus = "paid"
	MoyasarInvoiceStatusFailed    MoyasarInvoiceStatus = "failed"
	MoyasarInvoiceStatusExpired   MoyasarInvoiceStatus = "expired"
	MoyasarInvoiceStatusCanceled  MoyasarInvoiceStatus = "canceled"
	MoyasarInvoiceStatusRefunded  MoyasarInvoiceStatus = "refunded"
	MoyasarInvoiceStatusVoided    MoyasarInvoiceStatus = "voided"
)

func (s MoyasarInvoiceStatus) Validate() error {
	allowed := []MoyasarInvoiceStatus{
		MoyasarInvoiceStatusInitiated,
		MoyasarInvoiceStatusOnHold,
		MoyasarInvoiceStatusPaid,
		MoyasarInvoiceStatusFailed,
		MoyasarInvoiceStatusExpired,
		MoyasarInvoiceStatusCanceled,
		MoyasarInvoiceStatusRefunded,
		MoyasarInvoiceStatusVoided,
	}
	if s != "" && !lo.Contains(allowed, s) {
		return ierr.NewError("invalid moyasar invoice status").
			WithHint("Allowed values: initiated, on_hold, paid, failed, expired, canceled, refunded, voided").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// ToFlexpricePaymentStatus maps a Moyasar invoice status to a FlexPrice PaymentStatus.
// Non-terminal states return an empty status and a nil error: still pending, no transition.
func (s MoyasarInvoiceStatus) ToFlexpricePaymentStatus() (types.PaymentStatus, error) {
	switch s {
	case MoyasarInvoiceStatusPaid:
		return types.PaymentStatusSucceeded, nil
	case MoyasarInvoiceStatusFailed, MoyasarInvoiceStatusExpired, MoyasarInvoiceStatusCanceled,
		MoyasarInvoiceStatusRefunded, MoyasarInvoiceStatusVoided:
		return types.PaymentStatusFailed, nil
	case MoyasarInvoiceStatusInitiated, MoyasarInvoiceStatusOnHold:
		return "", nil
	default:
		return "", ierr.NewError("unmapped moyasar invoice status").
			WithReportableDetails(map[string]interface{}{
				"moyasar_invoice_status": s,
			}).
			Mark(ierr.ErrInvalidOperation)
	}
}

// IsClosed reports whether the invoice can no longer be paid.
func (s MoyasarInvoiceStatus) IsClosed() bool {
	switch s {
	case MoyasarInvoiceStatusPaid, MoyasarInvoiceStatusFailed, MoyasarInvoiceStatusExpired, MoyasarInvoiceStatusCanceled,
		MoyasarInvoiceStatusRefunded, MoyasarInvoiceStatusVoided:
		return true
	}
	return false
}
