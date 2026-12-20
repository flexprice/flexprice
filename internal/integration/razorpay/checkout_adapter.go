package razorpay

import (
	"context"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/types/integrations"
)

// CheckoutAdapter wraps PaymentService to implement interfaces.CheckoutProvider.
type CheckoutAdapter struct {
	Svc         *PaymentService
	CustomerSvc interfaces.CustomerService
	InvoiceSvc  interfaces.InvoiceService
}

func (a *CheckoutAdapter) CreatePaymentLink(
	ctx context.Context,
	req interfaces.CheckoutProviderRequest,
) (*interfaces.CheckoutProviderResponse, error) {
	r, err := a.Svc.CreatePaymentLink(ctx, &CreatePaymentLinkRequest{
		InvoiceID:      req.InvoiceID,
		CustomerID:     req.CustomerID,
		Amount:         req.Amount,
		Currency:       req.Currency,
		SuccessURL:     req.SuccessURL,
		CancelURL:      req.CancelURL,
		PaymentID:      req.PaymentID,
		ExpiresAt:      req.ExpiresAt,
		NotifyCustomer: req.NotifyCustomer,
	}, a.CustomerSvc, a.InvoiceSvc)
	if err != nil {
		return nil, err
	}

	return &interfaces.CheckoutProviderResponse{
		ProviderSessionID: r.ID,
		ExpiresAt:         r.ExpiresAt,
		NextAction:        types.PaymentAction{Type: types.PaymentActionTypePaymentLink, URL: r.PaymentURL},
	}, nil
}

// Razorpay object id prefixes. Which handle a checkout holds depends on how it was
// created — send_invoice gives plink_, an unsaved mandate gives inv_, a saved-token
// charge gives pay_ (and order_ when a retry reused an existing order). Each is
// answered by a different endpoint, which is why routing lives here.
const (
	paymentLinkPrefix = "plink_"
	invoicePrefix     = "inv_"
	orderPrefix       = "order_"
	paymentPrefix     = "pay_"
)

// RefundLateCapturedPayment reconciles a late payment discovered by polling through the webhook refund path.
func (a *CheckoutAdapter) RefundLateCapturedPayment(ctx context.Context, paymentID, providerPaymentID string, payments interfaces.PaymentService) error {
	return a.Svc.RefundLateCapturedPayment(ctx, paymentID, providerPaymentID, payments)
}

// FetchPaymentState implements interfaces.CheckoutProvider. pay_ is the source of
// truth; the other handles are scaffolding that exists only until someone pays, so a
// known payment id is always preferred.
func (a *CheckoutAdapter) FetchPaymentState(
	ctx context.Context,
	req interfaces.PaymentStateRequest,
) (*interfaces.PaymentState, error) {
	if a == nil || a.Svc == nil {
		return nil, ierr.NewError("razorpay checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}

	if paymentID := req.GatewayPaymentID; paymentID != "" {
		rawStatus, _, err := a.Svc.GetPaymentStatus(ctx, paymentID)
		if err != nil {
			return nil, err
		}
		status, err := integrations.RazorpayPaymentStatus(rawStatus).ToFlexpricePaymentStatus()
		if err != nil {
			return nil, err
		}
		return &interfaces.PaymentState{Status: status, GatewayPaymentID: paymentID}, nil
	}

	handle := req.GatewayTrackingID
	switch {
	case strings.HasPrefix(handle, paymentPrefix):
		// A saved-token charge with no order records the payment id as its only handle.
		return a.FetchPaymentState(ctx, interfaces.PaymentStateRequest{GatewayPaymentID: handle})

	case strings.HasPrefix(handle, paymentLinkPrefix):
		link, err := a.Svc.GetPaymentLinkStatus(ctx, handle)
		if err != nil {
			return nil, err
		}
		status, err := integrations.RazorpayPaymentLinkStatus(link.Status).ToFlexpricePaymentStatus()
		if err != nil {
			return nil, err
		}
		return &interfaces.PaymentState{
			Status:                  status,
			GatewayPaymentID:        link.RazorpayPaymentID,
			PaymentEventAt:          link.PaidAt,
			FailedGatewayPaymentIDs: a.Svc.FailedOrderPaymentIDs(ctx, link.OrderID),
		}, nil

	case strings.HasPrefix(handle, invoicePrefix):
		inv, err := a.Svc.GetInvoiceStatus(ctx, handle)
		if err != nil {
			return nil, err
		}
		status, err := integrations.RazorpayInvoiceStatus(inv.Status).ToFlexpricePaymentStatus()
		if err != nil {
			return nil, err
		}
		return &interfaces.PaymentState{
			Status:                  status,
			GatewayPaymentID:        inv.RazorpayPaymentID,
			PaymentEventAt:          inv.PaidAt,
			FailedGatewayPaymentIDs: a.Svc.FailedOrderPaymentIDs(ctx, inv.OrderID),
		}, nil

	case strings.HasPrefix(handle, orderPrefix):
		order, err := a.Svc.GetOrderStatus(ctx, handle)
		if err != nil {
			return nil, err
		}
		status, err := integrations.RazorpayOrderStatus(order.Status).ToFlexpricePaymentStatus()
		if err != nil {
			return nil, err
		}
		return &interfaces.PaymentState{Status: status, GatewayPaymentID: order.RazorpayPaymentID}, nil

	default:
		// Never guess an endpoint from an id we do not recognise.
		return nil, ierr.NewError("unrecognised razorpay checkout handle").
			WithHint("The stored gateway tracking ID does not match any known Razorpay object").
			WithReportableDetails(map[string]interface{}{"gateway_tracking_id": handle}).
			Mark(ierr.ErrValidation)
	}
}

// ExpirePaymentLink implements interfaces.CheckoutProvider. If the cancel fails because
// the link or invoice is already closed, that counts as success.
func (a *CheckoutAdapter) ExpirePaymentLink(
	ctx context.Context,
	req interfaces.ExpirePaymentLinkRequest,
) (*interfaces.ExpirePaymentLinkResponse, error) {
	if a == nil || a.Svc == nil {
		return nil, ierr.NewError("razorpay checkout adapter is not configured").
			Mark(ierr.ErrNotImplemented)
	}

	handle := req.GatewayTrackingID
	switch {
	case strings.HasPrefix(handle, paymentLinkPrefix):
		err := a.Svc.CancelPaymentLink(ctx, handle)
		if err == nil {
			return &interfaces.ExpirePaymentLinkResponse{}, nil
		}
		if link, getErr := a.Svc.GetPaymentLinkStatus(ctx, handle); getErr == nil && isClosedStatus(link.Status) {
			return closedLink(link.Status), nil
		}
		return nil, err

	case strings.HasPrefix(handle, invoicePrefix):
		err := a.Svc.CancelInvoice(ctx, handle)
		if err == nil {
			return &interfaces.ExpirePaymentLinkResponse{}, nil
		}
		if inv, getErr := a.Svc.GetInvoiceStatus(ctx, handle); getErr == nil && isClosedStatus(inv.Status) {
			return closedLink(inv.Status), nil
		}
		return nil, err

	default:
		return nil, ierr.NewError("razorpay checkout handle cannot be expired").
			WithReportableDetails(map[string]interface{}{"gateway_tracking_id": handle}).
			Mark(ierr.ErrNotImplemented)
	}
}

// closedLink describes a link that can no longer be paid.
func closedLink(status string) *interfaces.ExpirePaymentLinkResponse {
	return &interfaces.ExpirePaymentLinkResponse{AlreadyPaid: status == "paid"}
}

// isClosedStatus reports whether a payment link or invoice can no longer be paid.
func isClosedStatus(status string) bool {
	switch status {
	case "cancelled", "expired", "paid":
		return true
	}
	return false
}
