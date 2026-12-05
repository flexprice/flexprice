package integrations

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type MoyasarPaymentStatus string

const (
	MoyasarPaymentStatusInitiated  MoyasarPaymentStatus = "initiated"
	MoyasarPaymentStatusAuthorized MoyasarPaymentStatus = "authorized"
	MoyasarPaymentStatusPaid       MoyasarPaymentStatus = "paid"
	MoyasarPaymentStatusFailed     MoyasarPaymentStatus = "failed"
	MoyasarPaymentStatusRefunded   MoyasarPaymentStatus = "refunded"
)

// ToFlexpricePaymentStatus maps a Moyasar payment status to a FlexPrice PaymentStatus.
func (s MoyasarPaymentStatus) ToFlexpricePaymentStatus() (types.PaymentStatus, error) {
	switch s {
	case MoyasarPaymentStatusPaid:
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
)

// ToFlexpricePaymentStatus maps a Moyasar invoice status to a FlexPrice PaymentStatus.
// Non-terminal states return an empty status and a nil error: still pending, no transition.
func (s MoyasarInvoiceStatus) ToFlexpricePaymentStatus() (types.PaymentStatus, error) {
	switch s {
	case MoyasarInvoiceStatusPaid:
		return types.PaymentStatusSucceeded, nil
	case MoyasarInvoiceStatusFailed, MoyasarInvoiceStatusExpired, MoyasarInvoiceStatusCanceled:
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
	case MoyasarInvoiceStatusPaid, MoyasarInvoiceStatusFailed, MoyasarInvoiceStatusExpired, MoyasarInvoiceStatusCanceled:
		return true
	}
	return false
}
