package service

import (
	"context"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// TopUpWallet starts a pay-first wallet top-up.
//
// use_saved_method selects collection_method=charge_automatically so the adapter
// charges off-session; otherwise the adapter returns a redirect action.
func (s *customerPortalService) TopUpWallet(ctx context.Context, walletID string, req *dto.PortalTopUpWalletRequest) (*dto.PortalTopUpWalletResponse, error) {
	if req == nil {
		return nil, ierr.NewError("request is required").Mark(ierr.ErrValidation)
	}

	if req.Checkout != nil {
		if err := req.Checkout.RedirectionParams.Validate(); err != nil {
			return nil, err
		}
	}

	w, err := s.authorizeWallet(ctx, walletID)
	if err != nil {
		return nil, err
	}
	topupCfg, err := getWalletTopupConfigUncached(ctx, s.SettingsRepo)
	if err != nil {
		return nil, err
	}
	if req.Checkout == nil && !topupCfg.AllowPayLaterPortalTopup {
		if req.IdempotencyKey != nil && *req.IdempotencyKey != "" {
			existing, err := s.WalletRepo.GetTransactionByIdempotencyKey(ctx, *req.IdempotencyKey)
			if err != nil && !ierr.IsNotFound(err) {
				return nil, err
			}
			if existing != nil && existing.WalletID == walletID {
				return nil, ierr.NewError("wallet top-up already exists").
					WithHint("A top-up with this idempotency key already exists").
					Mark(ierr.ErrAlreadyExists)
			}
		}
		return nil, ierr.NewError("checkout is required for portal wallet top-ups").
			WithHint("Pay-later wallet top-ups are disabled for this workspace. Please top up using checkout.").
			Mark(ierr.ErrPermissionDenied)
	}
	if err := s.validateTopupAmountWithConfig(w, req.CreditsToAdd, topupCfg); err != nil {
		return nil, err
	}

	// Everything the portal customer must not choose is pinned here, not taken
	// from the request: reason (so they cannot grant themselves free credits),
	// expiry (none), priority (nil -> consumed after prioritized grants), the
	// provider config, and auto-complete (which would grant credits before the
	// invoice is paid).
	walletReq := &dto.TopUpWalletRequest{
		CreditsToAdd:      req.CreditsToAdd,
		Amount:            req.Amount,
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    req.IdempotencyKey,
		Description:       req.Description,
		TriggeringActor:   types.TriggeringActorEndCustomer,
	}
	if walletReq.Description == "" {
		walletReq.Description = "Wallet top-up from customer portal"
	}

	if req.Checkout != nil {
		provider, err := s.resolveCheckoutProvider(ctx, w.CustomerID, req.Checkout.PaymentProvider)
		if err != nil {
			return nil, err
		}

		collectionMethod := types.CollectionMethodSendInvoice
		if req.Checkout.UseSavedMethod {
			gateway, ok := provider.ToPaymentGateway()
			if !ok {
				return nil, ierr.NewError("unsupported payment provider for checkout").
					WithHint("No gateway mapping exists for this provider").
					WithReportableDetails(map[string]any{"provider": provider}).
					Mark(ierr.ErrValidation)
			}

			if err := s.validateSavedMethodForTopUp(ctx, w.CustomerID, gateway); err != nil {
				return nil, err
			}

			collectionMethod = types.CollectionMethodChargeAutomatically
		}

		idempotencyKey := req.Checkout.IdempotencyKey
		if idempotencyKey == nil {
			idempotencyKey = req.IdempotencyKey
		}

		walletReq.Checkout = &dto.CheckoutParams{
			PaymentParams: dto.PaymentParams{
				PaymentProvider: provider,
				PaymentProviderConfig: &types.CheckoutPaymentProviderConfig{
					CollectionMethod: collectionMethod,
				},
			},
			RedirectionParams:     req.Checkout.RedirectionParams,
			IdempotencyKey:        idempotencyKey,
			Metadata:              req.Checkout.Metadata,
			EntityCreationOptions: req.Checkout.EntityCreationOptions,
		}
	}

	walletSvc := NewWalletService(s.ServiceParams)
	topupResp, err := walletSvc.TopUpWallet(ctx, walletID, walletReq)
	if err != nil {
		return nil, err
	}

	resp := &dto.PortalTopUpWalletResponse{
		WalletTransaction: topupResp.WalletTransaction,
		InvoiceID:         topupResp.InvoiceID,
		Wallet:            topupResp.Wallet,
	}

	// No checkout requested: invoiced / pay-later behavior, nothing more to do.
	if req.Checkout == nil {
		return resp, nil
	}

	if topupResp.CheckoutSession == nil {
		return nil, ierr.NewError("top-up did not produce a checkout session").
			WithHint("Expected a pay-first checkout session").
			Mark(ierr.ErrInternal)
	}

	resp.CheckoutSession = toPortalCheckoutSession(topupResp.CheckoutSession)
	return resp, nil
}

func (s *customerPortalService) UpdateAutoTopup(ctx context.Context, walletID string, req *dto.PortalUpdateAutoTopupRequest) (*dto.WalletResponse, error) {
	if req == nil {
		return nil, ierr.NewError("request is required").Mark(ierr.ErrValidation)
	}

	w, err := s.authorizeWallet(ctx, walletID)
	if err != nil {
		return nil, err
	}

	// Invoicing is pinned, never taken from the request: it selects the transaction
	// reason and so decides whether credits are paid for at all.
	autoTopup := &types.AutoTopup{
		Enabled:            lo.ToPtr(req.Enabled),
		Threshold:          req.Threshold,
		Amount:             req.Amount,
		Invoicing:          lo.ToPtr(true),
		Cooldown:           req.Cooldown,
		ConfiguredByPortal: true,
	}

	if req.Enabled {
		if req.Amount == nil || req.Threshold == nil {
			return nil, ierr.NewError("threshold and amount are required to enable auto top-up").
				WithHint("Specify both the balance threshold and the amount to add").
				Mark(ierr.ErrValidation)
		}
		if err := s.validateTopupAmount(ctx, w, *req.Amount); err != nil {
			return nil, err
		}
		gateway, err := fetchGatewayWithAutoChargeSupport(ctx, s.ServiceParams, s.customerService, interfaces.HasAutoChargeableMethodRequest{
			CustomerID: w.CustomerID,
			Amount:     req.Amount,
		})
		if err != nil {
			return nil, err
		}
		if gateway == "" {
			return nil, ierr.NewError("no payment method can be charged automatically").
				WithHint("Add a payment method that supports automatic charges for this amount before enabling auto top-up").
				Mark(ierr.ErrInvalidOperation)
		}
	}

	updated, err := NewWalletService(s.ServiceParams).UpdateWallet(ctx, walletID, &dto.UpdateWalletRequest{
		AutoTopup: autoTopup,
	})
	if err != nil {
		return nil, err
	}
	return dto.FromWallet(updated), nil
}

// resolveCheckoutProvider turns an optional caller choice into the one gateway that
// can host this checkout, then back into the checkout vocabulary.
func (s *customerPortalService) resolveCheckoutProvider(
	ctx context.Context,
	customerID string,
	requested *types.PaymentGatewayType,
) (types.CheckoutPaymentProvider, error) {
	resolved, err := NewPaymentProviderResolver(s.ServiceParams).
		ResolveProvider(ctx, customerID, types.IntegrationCapabilityCheckout, lo.FromPtr(requested))
	if err != nil {
		return "", err
	}

	provider, ok := types.CheckoutProviderFromGateway(resolved)
	if !ok {
		return "", ierr.NewError("resolved provider cannot host a checkout").
			WithReportableDetails(map[string]any{"gateway": resolved}).
			Mark(ierr.ErrInternal)
	}
	return provider, nil
}

// validateTopupAmount rejects a credit amount that converts to less than the
// tenant's per-currency floor, which the gateway would otherwise reject only
// after the customer has been redirected.
func (s *customerPortalService) validateTopupAmount(ctx context.Context, w *wallet.Wallet, creditsToAdd decimal.Decimal) error {
	cfg, err := getWalletTopupConfigUncached(ctx, s.SettingsRepo)
	if err != nil {
		return err
	}
	return s.validateTopupAmountWithConfig(w, creditsToAdd, cfg)
}

func (s *customerPortalService) validateTopupAmountWithConfig(w *wallet.Wallet, creditsToAdd decimal.Decimal, cfg types.WalletTopupConfig) error {
	if creditsToAdd.LessThanOrEqual(decimal.Zero) {
		return ierr.NewError("credits must be greater than zero").
			WithHint("Enter a credit amount greater than zero").
			Mark(ierr.ErrValidation)
	}

	minAmount := cfg.MinTopupAmount(w.Currency)
	if !minAmount.IsPositive() {
		return nil
	}

	amount := NewWalletService(s.ServiceParams).GetCurrencyAmountFromCredits(creditsToAdd, w.TopupConversionRate)
	if amount.LessThan(minAmount) {
		return ierr.NewError("top-up amount is below the minimum").
			WithHintf("Minimum top-up for %s is %s", strings.ToUpper(w.Currency), minAmount.String()).
			WithReportableDetails(map[string]any{
				"currency":       w.Currency,
				"minimum_amount": minAmount.String(),
				"amount":         amount.String(),
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// getWalletTopupConfigUncached reads the environment's wallet_topup_config without the
// per-process cache so policy toggles take effect immediately across replicas.
func getWalletTopupConfigUncached(ctx context.Context, repo domainSettings.Repository) (types.WalletTopupConfig, error) {
	stored, err := repo.GetByKeyUncached(ctx, types.GetEnvironmentID(ctx), types.SettingKeyWalletTopupConfig)
	if ierr.IsNotFound(err) {
		return getDefaultValue[types.WalletTopupConfig](types.SettingKeyWalletTopupConfig)
	}
	if err != nil {
		return types.WalletTopupConfig{}, err
	}
	resolved, err := resolvedValueMap[types.WalletTopupConfig](types.SettingKeyWalletTopupConfig, stored.Value)
	if err != nil {
		return types.WalletTopupConfig{}, err
	}
	return utils.ToStruct[types.WalletTopupConfig](resolved)
}

func (s *customerPortalService) validateSavedMethodForTopUp(
	ctx context.Context,
	customerID string,
	gateway types.PaymentGatewayType,
) error {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, customerID)
	if err != nil {
		return err
	}

	methodProvider, err := s.IntegrationFactory.GetPaymentMethodProvider(ctx, gateway, s.customerService)
	if err != nil {
		if ierr.IsNotImplemented(err) {
			return err
		}
		return ierr.WithError(err).
			WithHint("The payment provider could not be reached; try again shortly").
			Mark(ierr.ErrHTTPClient)
	}

	methods, err := methodProvider.ListSavedMethods(ctx, customerID)
	if err != nil {
		if ierr.IsNotFound(err) {
			methods = nil
		} else {
			return ierr.WithError(err).
				WithHint("The payment provider could not be reached; try again shortly").
				Mark(ierr.ErrHTTPClient)
		}
	}

	hasChargeableMethod := lo.ContainsBy(methods, func(m interfaces.ProviderPaymentMethod) bool {
		return m.Active && m.InstantlyChargeable
	})

	if !hasChargeableMethod {
		return ierr.NewError("instantaneous charge with saved payment method is not supported for provider").
			WithHintf("Provider '%s' has no saved payment method that can be charged instantly. Please top up using standard checkout.", gateway).
			WithReportableDetails(map[string]any{
				"provider":    gateway,
				"customer_id": customerID,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}
