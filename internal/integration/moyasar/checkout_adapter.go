package moyasar

import (
	"context"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/types/integrations"
)

// CheckoutAdapter wraps Moyasar payment services to implement interfaces.CheckoutProvider.
type CheckoutAdapter struct {
	Client     MoyasarClient
	PaymentSvc *PaymentService
}

// CreatePaymentLink opens a Moyasar hosted invoice for one-time payment.
func (a *CheckoutAdapter) CreatePaymentLink(
	ctx context.Context,
	req interfaces.CheckoutProviderRequest,
) (*interfaces.CheckoutProviderResponse, error) {
	if a == nil || a.PaymentSvc == nil {
		return nil, ierr.NewError("moyasar checkout adapter is not configured").
			Mark(ierr.ErrInternal)
	}

	moyasarInvoice, err := a.PaymentSvc.CreateCheckoutInvoice(ctx, req)
	if err != nil {
		return nil, err
	}

	return &interfaces.CheckoutProviderResponse{
		ProviderSessionID: moyasarInvoice.ID,
		NextAction: types.PaymentAction{
			Type: types.PaymentActionTypePaymentLink,
			URL:  moyasarInvoice.URL,
		},
		ExpiresAt: req.ExpiresAt,
	}, nil
}

// CreateAuthorizationLink implements interfaces.CheckoutProvider. Moyasar cards are saved through card setup, not at checkout.
func (a *CheckoutAdapter) CreateAuthorizationLink(
	ctx context.Context,
	req interfaces.AuthorizationLinkRequest,
) (*interfaces.CheckoutProviderResponse, error) {
	return nil, ierr.NewError("moyasar checkout does not support charge_automatically").
		WithHint("Use send_invoice as the collection method for Moyasar checkouts").
		Mark(ierr.ErrNotImplemented)
}

// TryAutoChargingSavedMethod implements interfaces.CheckoutProvider. Saved Moyasar cards are charged by invoice autopay,
// so a checkout never charges one.
func (a *CheckoutAdapter) TryAutoChargingSavedMethod(
	ctx context.Context,
	req interfaces.AuthorizationLinkRequest,
) (*interfaces.CheckoutProviderResponse, bool, error) {
	return nil, false, nil
}

// HasAutoChargeableMethod implements interfaces.CheckoutProvider. It reports none, so auto-charge resolution passes
// over Moyasar rather than open a checkout this adapter cannot charge.
func (a *CheckoutAdapter) HasAutoChargeableMethod(
	ctx context.Context,
	req interfaces.HasAutoChargeableMethodRequest,
) (bool, error) {
	return false, nil
}

// FetchPaymentState reads the hosted invoice the checkout opened, since it lists every payment made on it.
// A declined attempt is reported but leaves the status pending: the customer can retry on the same page.
func (a *CheckoutAdapter) FetchPaymentState(
	ctx context.Context,
	req interfaces.PaymentStateRequest,
) (*interfaces.PaymentState, error) {
	if a == nil || a.Client == nil {
		return nil, ierr.NewError("moyasar checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}
	if req.GatewayTrackingID == "" {
		return nil, nil
	}

	inv, err := a.Client.GetInvoice(ctx, req.GatewayTrackingID)
	if err != nil {
		return nil, err
	}

	state := &interfaces.PaymentState{}
	for _, p := range inv.Payments {
		status, err := integrations.MoyasarPaymentStatus(p.Status).ToFlexpricePaymentStatus()
		if err != nil {
			continue // initiated or authorized: this attempt is not finished
		}
		switch status {
		case types.PaymentStatusSucceeded:
			state.Status = status
			state.GatewayPaymentID = p.ID
		case types.PaymentStatusFailed:
			state.FailedGatewayPaymentIDs = append(state.FailedGatewayPaymentIDs, p.ID)
		}
	}
	return state, nil
}

// ExpirePaymentLink implements interfaces.CheckoutProvider. It cancels the hosted invoice. Moyasar refuses
// to cancel one that is already closed, so on failure the invoice is read back to see whether it still takes payment.
func (a *CheckoutAdapter) ExpirePaymentLink(
	ctx context.Context,
	req interfaces.ExpirePaymentLinkRequest,
) (*interfaces.ExpirePaymentLinkResponse, error) {
	if a == nil || a.Client == nil {
		return nil, ierr.NewError("moyasar checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}
	if req.GatewayTrackingID == "" {
		return nil, ierr.NewError("gateway tracking id is required to cancel a moyasar hosted invoice").
			Mark(ierr.ErrValidation)
	}

	_, cancelErr := a.Client.CancelInvoice(ctx, req.GatewayTrackingID)
	if cancelErr == nil {
		return &interfaces.ExpirePaymentLinkResponse{}, nil
	}

	inv, err := a.Client.GetInvoice(ctx, req.GatewayTrackingID)
	if err != nil {
		return nil, cancelErr
	}
	switch inv.Status {
	case "canceled", "expired":
		return &interfaces.ExpirePaymentLinkResponse{}, nil
	case "paid":
		return &interfaces.ExpirePaymentLinkResponse{AlreadyPaid: true}, nil
	}
	return nil, cancelErr
}
