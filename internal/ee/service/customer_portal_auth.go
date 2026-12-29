package service

import (
	"context"

	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// authorizeWallet ensures the wallet belongs to the portal-session customer.
// Another customer's wallet reads as not found.
func (s *customerPortalService) authorizeWallet(ctx context.Context, walletID string) (*wallet.Wallet, error) {
	customerID := types.GetCustomerID(ctx)
	if customerID == "" {
		return nil, ierr.NewError("customer not found in context").Mark(ierr.ErrPermissionDenied)
	}
	w, err := s.WalletRepo.GetWalletByID(ctx, walletID)
	if err != nil {
		return nil, err
	}
	if w.CustomerID != customerID {
		return nil, ierr.NewError("wallet not found").
			WithHint("Wallet not found").
			Mark(ierr.ErrNotFound)
	}

	return w, nil
}

func (s *customerPortalService) authorizeSubscription(ctx context.Context, subscriptionID string) (*subscription.Subscription, error) {
	customerID := types.GetCustomerID(ctx)
	if customerID == "" {
		return nil, ierr.NewError("customer not found in context").Mark(ierr.ErrPermissionDenied)
	}
	sub, _, err := s.SubRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.CustomerID != customerID {
		return nil, ierr.NewError("subscription not found").
			WithHint("Subscription not found").
			Mark(ierr.ErrNotFound)
	}
	return sub, nil
}

func (s *customerPortalService) authorizeSession(ctx context.Context, sessionID string) (*domainCheckout.CheckoutSession, error) {
	customerID := types.GetCustomerID(ctx)
	if customerID == "" {
		return nil, ierr.NewError("customer not found in context").Mark(ierr.ErrPermissionDenied)
	}
	session, err := s.CheckoutSessionRepo.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if session.CustomerID != customerID {
		return nil, ierr.NewError("checkout session does not belong to this customer").
			WithHint("You do not have access to this checkout session").
			Mark(ierr.ErrPermissionDenied)
	}
	return session, nil
}
