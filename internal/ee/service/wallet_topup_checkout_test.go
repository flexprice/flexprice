package service

import (
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	domainCheckout "github.com/flexprice/flexprice/internal/domain/checkout"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	taxrate "github.com/flexprice/flexprice/internal/domain/tax"
	"github.com/flexprice/flexprice/internal/domain/taxassociation"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func (s *WalletServiceSuite) checkoutParamsRazorpay() *dto.CheckoutParams {
	return &dto.CheckoutParams{
		PaymentParams: dto.PaymentParams{
			PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		},
	}
}

func (s *WalletServiceSuite) seedPendingWalletTopupCheckout(walletID string, idempotencyKey *string) *domainCheckout.CheckoutSession {
	ctx := s.GetContext()
	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      s.testData.customer.ID,
		Action:          types.CheckoutActionWalletTopup,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			WalletTopupParams: &types.WalletTopupParams{WalletID: walletID},
		}),
		IdempotencyKey: idempotencyKey,
		ExpiresAt:      time.Now().UTC().Add(time.Hour),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))
	return session
}

func (s *WalletServiceSuite) TestTopUpWallet_InvoicedNoCheckout_RegressionPending() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()
	balanceBefore := s.testData.wallet.CreditBalance

	resp, err := s.service.TopUpWallet(ctx, s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		IdempotencyKey:    lo.ToPtr("topup-invoiced-no-checkout"),
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Nil(resp.CheckoutSession)
	s.Require().NotNil(resp.WalletTransaction)
	s.Equal(types.TransactionStatusPending, resp.WalletTransaction.TxStatus)
	s.Require().NotNil(resp.InvoiceID)
	s.True(balanceBefore.Equal(resp.Wallet.CreditBalance), "pay-later without auto-complete must not credit balance")
}

func (s *WalletServiceSuite) TestTopUpWallet_CheckoutWrongReason_Rejected() {
	ctx := s.GetContext()
	balanceBefore := s.testData.wallet.CreditBalance

	_, err := s.service.TopUpWallet(ctx, s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditDirect,
		Checkout:          s.checkoutParamsRazorpay(),
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "checkout is only supported for PURCHASED_CREDIT_INVOICED")

	w, err := s.GetStores().WalletRepo.GetWalletByID(ctx, s.testData.wallet.ID)
	s.Require().NoError(err)
	s.True(balanceBefore.Equal(w.CreditBalance))

	sessions, err := s.GetStores().CheckoutSessionRepo.List(ctx, &types.CheckoutSessionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		CustomerIDs: []string{s.testData.customer.ID},
		Actions:     []types.CheckoutAction{types.CheckoutActionWalletTopup},
	})
	s.Require().NoError(err)
	s.Empty(sessions)
}

func (s *WalletServiceSuite) TestTopUpWallet_CheckoutExistingSessionReportsAlreadyExists() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()
	existing := s.seedPendingWalletTopupCheckout(s.testData.wallet.ID, nil)

	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = s.testData.customer.ID
	before, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)

	resp, err := s.service.TopUpWallet(ctx, s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Checkout:          s.checkoutParamsRazorpay(),
		IdempotencyKey:    lo.ToPtr("topup-checkout-concurrent"),
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp.CheckoutSession)
	s.Require().NotNil(resp.CheckoutSession.EntityCreationResult)
	s.Equal(types.EntityCreationStatusFailedAlreadyExists, resp.CheckoutSession.EntityCreationResult.Status)
	s.Equal(existing.ID, resp.CheckoutSession.EntityCreationResult.EntityId)

	after, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Equal(len(before), len(after), "a blocked top-up must not create a credit-purchase draft")
}

func (s *WalletServiceSuite) TestTopUpWallet_CheckoutExistingSessionSuperseded() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()
	existing := s.seedPendingWalletTopupCheckout(s.testData.wallet.ID, nil)

	checkout := s.checkoutParamsRazorpay()
	checkout.EntityCreationOptions = &dto.EntityCreationOptions{
		EntityCreationConflictPolicies: &dto.EntityCreationConflictPolicies{
			OnExistingEntity: types.OnExistingEntityPolicySupersede,
		},
	}

	// The provider call cannot succeed in the test env, so this asserts the supersede
	// itself: the in-flight session is retired before the replacement is attempted.
	_, _ = s.service.TopUpWallet(ctx, s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Checkout:          checkout,
		IdempotencyKey:    lo.ToPtr("topup-checkout-supersede"),
	})

	superseded, err := s.GetStores().CheckoutSessionRepo.Get(ctx, existing.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusExpired, superseded.CheckoutStatus)
}

func (s *WalletServiceSuite) TestTopUpWallet_SupersedeUnderSameKeyKeepsOpenCheckout() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()
	key := "topup-supersede-same-key"
	existing := s.seedPendingWalletTopupCheckout(s.testData.wallet.ID, &key)

	checkout := s.checkoutParamsRazorpay()
	checkout.IdempotencyKey = &key
	checkout.EntityCreationOptions = &dto.EntityCreationOptions{
		EntityCreationConflictPolicies: &dto.EntityCreationConflictPolicies{
			OnExistingEntity: types.OnExistingEntityPolicySupersede,
		},
	}

	resp, err := s.service.TopUpWallet(ctx, s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Checkout:          checkout,
		IdempotencyKey:    &key,
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp.CheckoutSession)
	s.Equal(existing.ID, resp.CheckoutSession.ID)

	kept, err := s.GetStores().CheckoutSessionRepo.Get(ctx, existing.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusPending, kept.CheckoutStatus)
}

func (s *WalletServiceSuite) TestTopUpWallet_CheckoutSessionCreateFailureArchivesDraft() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()

	// Same customer + checkout idempotency key, different wallet in config so the
	// concurrent guard does not fire — only session Create's idempotency check fails
	// after the draft invoice is created.
	idempKey := "wallet-topup-orphan-idemp-key"
	otherWalletID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_WALLET)
	s.seedPendingWalletTopupCheckout(otherWalletID, &idempKey)

	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = s.testData.customer.ID
	before, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)

	checkout := s.checkoutParamsRazorpay()
	checkout.IdempotencyKey = &idempKey

	_, err = s.service.TopUpWallet(ctx, s.testData.wallet.ID, &dto.TopUpWalletRequest{
		CreditsToAdd:      decimal.NewFromInt(100),
		TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
		Checkout:          checkout,
		IdempotencyKey:    lo.ToPtr("wallet-tx-orphan-1"),
	})
	s.Require().Error(err)
	s.True(ierr.IsAlreadyExists(err), "expected session create AlreadyExists, got %v", err)

	// Counted by live rows rather than total rows: the repository soft deletes, so the archived
	// draft is still listed. Both sides go through the same predicate — filtering only the "after"
	// side would compare unlike quantities and mask a draft that was live before the call.
	after, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Equal(len(liveInvoices(before)), len(liveInvoices(after)),
		"draft invoice must be archived when session create fails")
}

// liveInvoices drops soft-deleted rows so before/after counts compare like with like.
func liveInvoices(invoices []*invoice.Invoice) []*invoice.Invoice {
	return lo.Filter(invoices, func(inv *invoice.Invoice, _ int) bool {
		return inv.Status != types.StatusDeleted
	})
}

func (s *WalletServiceSuite) TestHandlePurchasedCreditInvoiced_PayFirstForcesPendingDespiteAutoComplete() {
	s.seedAutoComplete(true)
	ctx := s.GetContext()
	balanceBefore := s.testData.wallet.CreditBalance
	ws := s.service.(*walletService)

	txID, invID, err := ws.handlePurchasedCreditInvoicedTransaction(
		ctx,
		s.testData.wallet.ID,
		lo.ToPtr("payfirst-force-pending"),
		&dto.TopUpWalletRequest{
			CreditsToAdd:      decimal.NewFromInt(250),
			TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
			Checkout:          s.checkoutParamsRazorpay(),
		},
	)
	s.Require().NoError(err)

	tx, err := s.GetStores().WalletRepo.GetTransactionByID(ctx, txID)
	s.Require().NoError(err)
	s.Equal(types.TransactionStatusPending, tx.TxStatus)

	invSvc := NewInvoiceService(s.buildServiceParams())
	inv, err := invSvc.GetInvoice(ctx, invID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusDraft, inv.InvoiceStatus)
	s.Equal(txID, inv.Metadata["wallet_transaction_id"])

	w, err := s.GetStores().WalletRepo.GetWalletByID(ctx, s.testData.wallet.ID)
	s.Require().NoError(err)
	s.True(balanceBefore.Equal(w.CreditBalance), "pay-first must not credit before payment")
}

func (s *WalletServiceSuite) TestHandlePurchasedCreditInvoiced_PayFirstAppliesCustomerTax() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()

	pct := decimal.NewFromInt(10)
	tr := &taxrate.TaxRate{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_TAX_RATE),
		Name:            "Wallet Topup Tax",
		Code:            "wallet_topup_tax_" + types.GenerateUUIDWithPrefix("code"),
		TaxRateStatus:   types.TaxRateStatusActive,
		TaxRateType:     types.TaxRateTypePercentage,
		PercentageValue: &pct,
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().TaxRateRepo.Create(ctx, tr))
	s.Require().NoError(s.GetStores().TaxAssociationRepo.Create(ctx, &taxassociation.TaxAssociation{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_TAX_ASSOCIATION),
		TaxRateID:     tr.ID,
		EntityType:    types.TaxRateEntityTypeCustomer,
		EntityID:      s.testData.customer.ID,
		Priority:      100,
		AutoApply:     true,
		Currency:      "usd",
		StartDate:     time.Now().UTC().Add(-24 * time.Hour),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	ws := s.service.(*walletService)
	topup := func(key string, checkout *dto.CheckoutParams) *dto.InvoiceResponse {
		_, invID, err := ws.handlePurchasedCreditInvoicedTransaction(ctx, s.testData.wallet.ID, lo.ToPtr(key), &dto.TopUpWalletRequest{
			CreditsToAdd:      decimal.NewFromInt(100),
			TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
			Checkout:          checkout,
		})
		s.Require().NoError(err)
		inv, err := NewInvoiceService(s.buildServiceParams()).GetInvoice(ctx, invID)
		s.Require().NoError(err)
		return inv
	}

	payFirst := topup("payfirst-tax", s.checkoutParamsRazorpay())
	payLater := topup("paylater-tax", nil)

	s.Equal(types.InvoiceStatusDraft, payFirst.InvoiceStatus)
	s.True(payFirst.TotalTax.Equal(decimal.NewFromInt(10)), "pay-first draft must carry customer tax, got %s", payFirst.TotalTax)
	s.True(payFirst.AmountDue.Equal(decimal.NewFromInt(110)), "amount due must include tax, got %s", payFirst.AmountDue)
	s.True(payFirst.TotalTax.Equal(payLater.TotalTax), "pay-first and pay-later tax must match")
	s.True(payFirst.Total.Equal(payLater.Total), "pay-first and pay-later total must match")
}

func (s *WalletServiceSuite) TestCompleteWalletTopupCheckout_CreditsWalletAndBonus() {
	s.seedAutoComplete(false)
	ctx := s.GetContext()
	balanceBefore := s.testData.wallet.CreditBalance
	credits := decimal.NewFromInt(500)
	bonus := decimal.NewFromInt(50)
	params := s.buildServiceParams()
	ws := s.service.(*walletService)

	txID, invID, err := ws.handlePurchasedCreditInvoicedTransaction(
		ctx,
		s.testData.wallet.ID,
		lo.ToPtr("payfirst-complete-bonus"),
		&dto.TopUpWalletRequest{
			CreditsToAdd:      credits,
			BonusCreditsToAdd: &bonus,
			TransactionReason: types.TransactionReasonPurchasedCreditInvoiced,
			Checkout:          s.checkoutParamsRazorpay(),
		},
	)
	s.Require().NoError(err)

	invSvc := NewInvoiceService(params)
	draftInv, err := invSvc.GetInvoice(ctx, invID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusDraft, draftInv.InvoiceStatus)

	checkoutSvc := &checkoutSessionService{ServiceParams: params}
	payResp, err := checkoutSvc.createCheckoutPayment(ctx, &draftInv.Invoice, types.CheckoutPaymentProviderRazorpay)
	s.Require().NoError(err)

	session := &domainCheckout.CheckoutSession{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CHECKOUT_SESSION),
		EnvironmentID:   types.GetEnvironmentID(ctx),
		CustomerID:      s.testData.customer.ID,
		Action:          types.CheckoutActionWalletTopup,
		CheckoutStatus:  types.CheckoutStatusPending,
		PaymentProvider: types.CheckoutPaymentProviderRazorpay,
		Configuration: domainCheckout.ToJSONBCheckoutConfiguration(types.CheckoutConfiguration{
			WalletTopupParams: &types.WalletTopupParams{
				WalletID:            s.testData.wallet.ID,
				WalletTransactionID: txID,
			},
		}),
		CheckoutInvoiceID: &invID,
		CheckoutPaymentID: &payResp.ID,
		ExpiresAt:         time.Now().UTC().Add(time.Hour),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Create(ctx, session))

	err = checkoutSvc.CompleteCheckoutSession(ctx, session.ID, &types.CheckoutProviderResult{
		ProviderPaymentIntentID: "pay_wallet_topup_test_001",
	})
	s.Require().NoError(err)

	purchaseTx, err := s.GetStores().WalletRepo.GetTransactionByID(ctx, txID)
	s.Require().NoError(err)
	s.Equal(types.TransactionStatusCompleted, purchaseTx.TxStatus)

	filter := types.NewWalletTransactionFilter()
	filter.WalletID = &s.testData.wallet.ID
	txs, err := s.GetStores().WalletRepo.ListWalletTransactions(ctx, filter)
	s.Require().NoError(err)
	var foundBonus bool
	for _, tx := range txs {
		if tx.ParentTransactionID == txID && tx.TransactionReason == types.TransactionReasonPurchasedCreditBonus {
			s.Equal(types.TransactionStatusCompleted, tx.TxStatus)
			s.True(bonus.Equal(tx.CreditAmount))
			foundBonus = true
			break
		}
	}
	s.True(foundBonus, "expected completed bonus child")

	w, err := s.GetStores().WalletRepo.GetWalletByID(ctx, s.testData.wallet.ID)
	s.Require().NoError(err)
	expected := balanceBefore.Add(credits).Add(bonus)
	s.True(expected.Equal(w.CreditBalance), "expected credit balance %s, got %s", expected, w.CreditBalance)

	finalInv, err := invSvc.GetInvoice(ctx, invID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, finalInv.InvoiceStatus)

	paySvc := NewPaymentService(params)
	finalPay, err := paySvc.GetPayment(ctx, dto.GetPaymentRequest{ID: payResp.ID})
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusSucceeded, finalPay.PaymentStatus)

	completed, err := s.GetStores().CheckoutSessionRepo.Get(ctx, session.ID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusCompleted, completed.CheckoutStatus)
}
