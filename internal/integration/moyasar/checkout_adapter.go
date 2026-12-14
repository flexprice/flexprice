package moyasar

import (
	"context"
	"fmt"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/types/integrations"
)

// CheckoutAdapter implements interfaces.CheckoutProvider on Moyasar invoices, whose hosted
// page is the checkout. Saved-card charging is not supported yet.
type CheckoutAdapter struct {
	Client MoyasarClient
	Logger *logger.Logger
}

func (a *CheckoutAdapter) CreatePaymentLink(
	ctx context.Context,
	req interfaces.CheckoutProviderRequest,
) (*interfaces.CheckoutProviderResponse, error) {
	if a == nil || a.Client == nil {
		return nil, ierr.NewError("moyasar checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}

	invoiceReq, err := buildCheckoutInvoiceRequest(req)
	if err != nil {
		return nil, err
	}

	inv, err := a.Client.CreateInvoice(ctx, invoiceReq)
	if err != nil {
		return nil, err
	}

	a.Logger.Info(ctx, "created moyasar checkout invoice",
		"moyasar_invoice_id", inv.ID,
		"payment_id", req.PaymentID,
		"invoice_id", req.InvoiceID)

	return &interfaces.CheckoutProviderResponse{
		ProviderSessionID: inv.ID,
		ExpiresAt:         req.ExpiresAt,
		NextAction:        types.PaymentAction{Type: types.PaymentActionTypePaymentLink, URL: inv.URL},
	}, nil
}

// buildCheckoutInvoiceRequest stamps the FlexPrice ids the webhook routes back on.
func buildCheckoutInvoiceRequest(req interfaces.CheckoutProviderRequest) (*CreateInvoiceRequest, error) {
	if req.InvoiceID == "" || req.PaymentID == "" {
		return nil, ierr.NewError("invoice_id and payment_id are required").Mark(ierr.ErrValidation)
	}
	if !req.Amount.IsPositive() {
		return nil, ierr.NewError("amount must be positive").Mark(ierr.ErrValidation)
	}

	currency := strings.ToUpper(req.Currency)
	if currency == "" {
		currency = DefaultCurrency
	}
	amount, err := convertToSmallestUnit(req.Amount, currency)
	if err != nil {
		return nil, err
	}

	metadata := make(map[string]string, len(req.Metadata)+3)
	for k, v := range req.Metadata {
		metadata[k] = v
	}
	metadata["flexprice_payment_id"] = req.PaymentID
	metadata["flexprice_invoice_id"] = req.InvoiceID
	if req.CustomerID != "" {
		metadata["flexprice_customer_id"] = req.CustomerID
	}

	backURL := req.CancelURL
	if backURL == "" {
		backURL = req.FailureURL
	}

	invoiceReq := &CreateInvoiceRequest{
		Amount:      int(amount),
		Currency:    currency,
		Description: fmt.Sprintf("%s: %s", DefaultInvoiceLabel, req.InvoiceID),
		SuccessURL:  req.SuccessURL,
		BackURL:     backURL,
		Metadata:    metadata,
	}
	if req.ExpiresAt != nil {
		invoiceReq.ExpiredAt = req.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return invoiceReq, nil
}

// FetchPaymentState prefers the payment once known. Until then, or when the known payment is not on the checkout's
// invoice, the invoice decides.
func (a *CheckoutAdapter) FetchPaymentState(
	ctx context.Context,
	req interfaces.PaymentStateRequest,
) (*interfaces.PaymentState, error) {
	if a == nil || a.Client == nil {
		return nil, ierr.NewError("moyasar checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}

	if req.GatewayPaymentID != "" {
		payment, err := a.Client.GetPayment(ctx, req.GatewayPaymentID)
		if err != nil {
			return nil, err
		}
		if req.GatewayTrackingID == "" || payment.InvoiceID == req.GatewayTrackingID {
			return &interfaces.PaymentState{
				Status:           checkoutPaymentStatus(payment),
				GatewayPaymentID: payment.ID,
			}, nil
		}
		a.Logger.Error(ctx, "moyasar payment is not on the invoice of its checkout, reading the invoice instead",
			"error", "checkout invoice mismatch",
			"moyasar_payment_id", payment.ID,
			"moyasar_invoice_id", payment.InvoiceID,
			"expected_moyasar_invoice_id", req.GatewayTrackingID)
	}

	if req.GatewayTrackingID == "" {
		return nil, ierr.NewError("moyasar checkout handle is missing").Mark(ierr.ErrValidation)
	}

	inv, err := a.Client.GetInvoice(ctx, req.GatewayTrackingID)
	if err != nil {
		return nil, err
	}
	status, err := integrations.MoyasarInvoiceStatus(inv.Status).ToFlexpricePaymentStatus()
	if err != nil {
		return nil, err
	}
	return &interfaces.PaymentState{
		Status:                  status,
		GatewayPaymentID:        paidPaymentID(inv),
		FailedGatewayPaymentIDs: failedPaymentIDs(inv),
	}, nil
}

// checkoutPaymentStatus maps a Moyasar payment for reconciliation: anything not settled
// either way is still pending.
func checkoutPaymentStatus(payment *MoyasarPayment) types.PaymentStatus {
	switch {
	case payment.IsSettled():
		return types.PaymentStatusSucceeded
	case payment.Status == string(MoyasarPaymentStatusFailed):
		return types.PaymentStatusFailed
	default:
		return ""
	}
}

func paidPaymentID(inv *CreateInvoiceResponse) string {
	for i := range inv.Payments {
		if inv.Payments[i].IsSettled() {
			return inv.Payments[i].ID
		}
	}
	return ""
}

// failedPaymentIDs lists the declined attempts, so a poll records the ones whose webhook was lost.
func failedPaymentIDs(inv *CreateInvoiceResponse) []string {
	var ids []string
	for _, p := range inv.Payments {
		if p.Status == string(MoyasarPaymentStatusFailed) {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// ExpirePaymentLink cancels the invoice. One already closed is not an error.
func (a *CheckoutAdapter) ExpirePaymentLink(
	ctx context.Context,
	req interfaces.ExpirePaymentLinkRequest,
) (*interfaces.ExpirePaymentLinkResponse, error) {
	if a == nil || a.Client == nil {
		return nil, ierr.NewError("moyasar checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}

	_, cancelErr := a.Client.CancelInvoice(ctx, req.GatewayTrackingID)
	if cancelErr == nil {
		return &interfaces.ExpirePaymentLinkResponse{}, nil
	}

	inv, err := a.Client.GetInvoice(ctx, req.GatewayTrackingID)
	if err != nil {
		return nil, cancelErr
	}
	status := integrations.MoyasarInvoiceStatus(inv.Status)
	if !status.IsClosed() {
		return nil, cancelErr
	}
	return &interfaces.ExpirePaymentLinkResponse{
		AlreadyPaid: status == integrations.MoyasarInvoiceStatusPaid,
	}, nil
}

func (a *CheckoutAdapter) CreateAuthorizationLink(
	ctx context.Context,
	req interfaces.AuthorizationLinkRequest,
) (*interfaces.CheckoutProviderResponse, error) {
	return nil, errSavedCardsNotSupported()
}

func (a *CheckoutAdapter) TryAutoChargingSavedMethod(
	ctx context.Context,
	req interfaces.AuthorizationLinkRequest,
) (*interfaces.CheckoutProviderResponse, bool, error) {
	return nil, false, errSavedCardsNotSupported()
}

func (a *CheckoutAdapter) HasAutoChargeableMethod(
	ctx context.Context,
	req interfaces.HasAutoChargeableMethodRequest,
) (bool, error) {
	return false, nil
}

func errSavedCardsNotSupported() error {
	return ierr.NewError("moyasar checkout does not support saved cards").
		WithHint("Use collection_method send_invoice with Moyasar").
		Mark(ierr.ErrNotImplemented)
}
