package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v82"
)

func TestBuildSyncedLineItems_HappyPath(t *testing.T) {
	mappingRepo := &syncTestMappingRepo{
		mappings: []*entityintegrationmapping.EntityIntegrationMapping{
			{EntityID: "price_1", ProviderEntityID: "prod_1"},
			{EntityID: "price_2", ProviderEntityID: "prod_2"},
		},
	}
	s := &PaymentService{
		logger:       logger.NewNoopLogger(),
		priceSyncSvc: NewStripePriceSyncService(testClient(), mappingRepo, nil, logger.NewNoopLogger()),
	}
	invoiceResp := &dto.InvoiceResponse{
		LineItems: []*dto.InvoiceLineItemResponse{
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_1", PriceID: lo.ToPtr("price_1"), DisplayName: lo.ToPtr("Seat fee"), Amount: decimal.NewFromInt(50)}},
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_2", PriceID: lo.ToPtr("price_2"), DisplayName: lo.ToPtr("API calls"), Amount: decimal.NewFromInt(30)}},
		},
	}

	lineItems, err := s.buildSyncedLineItems(testContext(), invoiceResp, "usd")

	require.NoError(t, err)
	require.Len(t, lineItems, 2)
	require.Equal(t, "prod_1", *lineItems[0].PriceData.Product)
	require.EqualValues(t, 5000, *lineItems[0].PriceData.UnitAmount)
	require.Equal(t, "prod_2", *lineItems[1].PriceData.Product)
	require.EqualValues(t, 3000, *lineItems[1].PriceData.UnitAmount)
}

func TestBuildSyncedLineItems_MissingPriceIDFallsBackForThatItem(t *testing.T) {
	mappingRepo := &syncTestMappingRepo{
		mappings: []*entityintegrationmapping.EntityIntegrationMapping{
			{EntityID: "price_1", ProviderEntityID: "prod_1"},
		},
	}
	s := &PaymentService{
		logger:       logger.NewNoopLogger(),
		priceSyncSvc: NewStripePriceSyncService(testClient(), mappingRepo, nil, logger.NewNoopLogger()),
	}
	invoiceResp := &dto.InvoiceResponse{
		LineItems: []*dto.InvoiceLineItemResponse{
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_1", PriceID: lo.ToPtr("price_1"), DisplayName: lo.ToPtr("Seat fee"), Amount: decimal.NewFromInt(50)}},
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_2", PriceID: nil, DisplayName: lo.ToPtr("Manual charge"), Amount: decimal.NewFromInt(20)}},
		},
	}

	lineItems, err := s.buildSyncedLineItems(testContext(), invoiceResp, "usd")

	require.NoError(t, err)
	require.Len(t, lineItems, 2)
	require.Equal(t, "prod_1", *lineItems[0].PriceData.Product)
	require.Nil(t, lineItems[1].PriceData.Product)
	require.Equal(t, "Manual charge", *lineItems[1].PriceData.ProductData.Name)
	require.EqualValues(t, 2000, *lineItems[1].PriceData.UnitAmount)
}

func TestBuildSyncedLineItems_AllMissingPriceIDReturnsNilForFullFallback(t *testing.T) {
	s := &PaymentService{
		logger:       logger.NewNoopLogger(),
		priceSyncSvc: NewStripePriceSyncService(testClient(), &syncTestMappingRepo{}, nil, logger.NewNoopLogger()),
	}
	invoiceResp := &dto.InvoiceResponse{
		LineItems: []*dto.InvoiceLineItemResponse{
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_1", PriceID: nil, DisplayName: lo.ToPtr("Manual charge"), Amount: decimal.NewFromInt(100)}},
		},
	}

	lineItems, err := s.buildSyncedLineItems(testContext(), invoiceResp, "usd")

	require.NoError(t, err)
	require.Nil(t, lineItems, "no Price-backed items to sync, so the caller falls back to the ad-hoc lump-sum item")
}

func TestBuildSyncedLineItems_DuplicatePriceIDAcrossLineItems(t *testing.T) {
	mappingRepo := &syncTestMappingRepo{
		mappings: []*entityintegrationmapping.EntityIntegrationMapping{
			{EntityID: "price_1", ProviderEntityID: "prod_1"},
		},
	}
	s := &PaymentService{
		logger:       logger.NewNoopLogger(),
		priceSyncSvc: NewStripePriceSyncService(testClient(), mappingRepo, nil, logger.NewNoopLogger()),
	}
	invoiceResp := &dto.InvoiceResponse{
		LineItems: []*dto.InvoiceLineItemResponse{
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_1", PriceID: lo.ToPtr("price_1"), DisplayName: lo.ToPtr("Base fee"), Amount: decimal.NewFromInt(50)}},
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_2", PriceID: lo.ToPtr("price_1"), DisplayName: lo.ToPtr("Overage"), Amount: decimal.NewFromInt(50)}},
		},
	}

	lineItems, err := s.buildSyncedLineItems(testContext(), invoiceResp, "usd")

	require.NoError(t, err)
	require.Len(t, lineItems, 2, "both line items still get their own Checkout line item")
	require.Equal(t, "prod_1", *lineItems[0].PriceData.Product)
	require.Equal(t, "prod_1", *lineItems[1].PriceData.Product)
}

func TestBuildSyncedLineItems_SyncFailurePropagates(t *testing.T) {
	mappingRepo := &syncTestMappingRepo{listErr: errors.New("db unavailable")}
	s := &PaymentService{
		logger:       logger.NewNoopLogger(),
		priceSyncSvc: NewStripePriceSyncService(testClient(), mappingRepo, nil, logger.NewNoopLogger()),
	}
	invoiceResp := &dto.InvoiceResponse{
		LineItems: []*dto.InvoiceLineItemResponse{
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_1", PriceID: lo.ToPtr("price_1"), DisplayName: lo.ToPtr("Seat fee"), Amount: decimal.NewFromInt(100)}},
		},
	}

	_, err := s.buildSyncedLineItems(testContext(), invoiceResp, "usd")

	require.Error(t, err)
}

func TestBuildSyncedLineItems_ZeroAmountLineItemsSkipped(t *testing.T) {
	mappingRepo := &syncTestMappingRepo{
		mappings: []*entityintegrationmapping.EntityIntegrationMapping{
			{EntityID: "price_1", ProviderEntityID: "prod_1"},
		},
	}
	s := &PaymentService{
		logger:       logger.NewNoopLogger(),
		priceSyncSvc: NewStripePriceSyncService(testClient(), mappingRepo, nil, logger.NewNoopLogger()),
	}
	invoiceResp := &dto.InvoiceResponse{
		LineItems: []*dto.InvoiceLineItemResponse{
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_1", PriceID: lo.ToPtr("price_1"), DisplayName: lo.ToPtr("Seat fee"), Amount: decimal.NewFromInt(100)}},
			{InvoiceLineItem: invoice.InvoiceLineItem{ID: "li_2", PriceID: nil, DisplayName: lo.ToPtr("Zeroed credit line"), Amount: decimal.Zero}},
		},
	}

	lineItems, err := s.buildSyncedLineItems(testContext(), invoiceResp, "usd")

	require.NoError(t, err)
	require.Len(t, lineItems, 1)
}

func TestComputeCheckoutDiscount_NoDiscountWhenEqual(t *testing.T) {
	session := &stripe.CheckoutSession{AmountTotal: 10000}

	discount, metadataJSON, err := computeCheckoutDiscount(session, decimal.NewFromInt(100))

	require.NoError(t, err)
	require.True(t, decimal.Zero.Equal(discount))
	require.Empty(t, metadataJSON)
}

func TestComputeCheckoutDiscount_ZeroDecimalCurrencyNoFalseDiscount(t *testing.T) {
	// JPY has zero decimal places: AmountTotal is already the yen amount, not cents.
	// Dividing by 100 (the USD-shaped conversion) would wrongly read 10,000 JPY as a
	// captured amount of 100 and report a false 9,900 discount.
	session := &stripe.CheckoutSession{AmountTotal: 10000, Currency: stripe.CurrencyJPY}

	discount, _, err := computeCheckoutDiscount(session, decimal.NewFromInt(10000))

	require.NoError(t, err)
	require.True(t, decimal.Zero.Equal(discount))
}

func TestComputeCheckoutDiscount_ZeroDecimalCurrencyRealDiscount(t *testing.T) {
	session := &stripe.CheckoutSession{AmountTotal: 8000, Currency: stripe.CurrencyJPY}

	discount, _, err := computeCheckoutDiscount(session, decimal.NewFromInt(10000))

	require.NoError(t, err)
	require.True(t, decimal.NewFromInt(2000).Equal(discount))
}

func TestComputeCheckoutDiscount_NoDiscountWhenCapturedMore(t *testing.T) {
	session := &stripe.CheckoutSession{AmountTotal: 10500}

	discount, _, err := computeCheckoutDiscount(session, decimal.NewFromInt(100))

	require.NoError(t, err)
	require.True(t, decimal.Zero.Equal(discount))
}

func TestComputeCheckoutDiscount_DiscountWithCouponAndPromoCode(t *testing.T) {
	session := &stripe.CheckoutSession{
		AmountTotal: 8000,
		Discounts: []*stripe.CheckoutSessionDiscount{
			{
				Coupon:        &stripe.Coupon{ID: "cp_1", Name: "20 off", AmountOff: 2000},
				PromotionCode: &stripe.PromotionCode{Code: "SAVE20"},
			},
		},
	}

	discount, metadataJSON, err := computeCheckoutDiscount(session, decimal.NewFromInt(100))

	require.NoError(t, err)
	require.True(t, decimal.NewFromInt(20).Equal(discount))

	var entries []stripeCheckoutDiscountEntry
	require.NoError(t, json.Unmarshal([]byte(metadataJSON), &entries))
	require.Len(t, entries, 1)
	require.Equal(t, "cp_1", entries[0].StripeCouponID)
	require.Equal(t, "SAVE20", entries[0].PromotionCode)
	require.EqualValues(t, 2000, entries[0].AmountOff)
}

func TestComputeCheckoutDiscount_MultipleStackedDiscounts(t *testing.T) {
	session := &stripe.CheckoutSession{
		AmountTotal: 7000,
		Discounts: []*stripe.CheckoutSessionDiscount{
			{Coupon: &stripe.Coupon{ID: "cp_1", Name: "First"}},
			{Coupon: &stripe.Coupon{ID: "cp_2", Name: "Second"}},
		},
	}

	discount, metadataJSON, err := computeCheckoutDiscount(session, decimal.NewFromInt(100))

	require.NoError(t, err)
	require.True(t, decimal.NewFromInt(30).Equal(discount))

	var entries []stripeCheckoutDiscountEntry
	require.NoError(t, json.Unmarshal([]byte(metadataJSON), &entries))
	require.Len(t, entries, 2)
}

func TestComputeCheckoutDiscount_DiscountWithNoCouponsListedYet(t *testing.T) {
	// AmountTotal reduced with no session.Discounts populated (e.g. a manual amount edit).
	session := &stripe.CheckoutSession{AmountTotal: 9000}

	discount, metadataJSON, err := computeCheckoutDiscount(session, decimal.NewFromInt(100))

	require.NoError(t, err)
	require.True(t, decimal.NewFromInt(10).Equal(discount))

	var entries []stripeCheckoutDiscountEntry
	require.NoError(t, json.Unmarshal([]byte(metadataJSON), &entries))
	require.Empty(t, entries)
}

func TestComputeCheckoutDiscount_NilCouponOrPromotionCode(t *testing.T) {
	session := &stripe.CheckoutSession{
		AmountTotal: 9000,
		Discounts: []*stripe.CheckoutSessionDiscount{
			{Coupon: nil, PromotionCode: &stripe.PromotionCode{Code: "NOCOUPON"}},
		},
	}

	_, metadataJSON, err := computeCheckoutDiscount(session, decimal.NewFromInt(100))

	require.NoError(t, err)
	var entries []stripeCheckoutDiscountEntry
	require.NoError(t, json.Unmarshal([]byte(metadataJSON), &entries))
	require.Len(t, entries, 1)
	require.Equal(t, "", entries[0].StripeCouponID)
	require.Equal(t, "NOCOUPON", entries[0].PromotionCode)
}

// ── fakes for HandleFlexPriceCheckoutPayment ordering tests ─────────────────────────────

type checkoutTestPaymentService struct {
	interfaces.PaymentService
	payment            *dto.PaymentResponse
	currentPayment     *dto.PaymentResponse
	getPaymentErr      error
	updatePaymentErr   error
	updatePaymentReq   dto.UpdatePaymentRequest
	recordAttemptCalls int
}

func (f *checkoutTestPaymentService) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	f.updatePaymentReq = req
	if f.updatePaymentErr != nil {
		return nil, f.updatePaymentErr
	}
	return &dto.PaymentResponse{}, nil
}

func (f *checkoutTestPaymentService) RecordAttempt(context.Context, string, dto.RecordAttemptRequest) error {
	f.recordAttemptCalls++
	return nil
}

func (f *checkoutTestPaymentService) GetPayment(_ context.Context, _ dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	if f.getPaymentErr != nil {
		return nil, f.getPaymentErr
	}
	if f.currentPayment != nil {
		return f.currentPayment, nil
	}
	return f.payment, nil
}

type checkoutTestInvoiceService struct {
	interfaces.InvoiceService
	applyDiscountCalls int
	reconcileCalls     int
}

func (f *checkoutTestInvoiceService) ApplyExternalInvoiceDiscount(_ context.Context, _ string, _ dto.ApplyExternalInvoiceDiscountRequest) error {
	f.applyDiscountCalls++
	return nil
}

func (f *checkoutTestInvoiceService) GetInvoice(_ context.Context, id string) (*dto.InvoiceResponse, error) {
	return &dto.InvoiceResponse{Invoice: invoice.Invoice{
		ID:              id,
		AmountDue:       decimal.NewFromInt(80),
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.NewFromInt(80),
	}}, nil
}

func (f *checkoutTestInvoiceService) ReconcilePaymentStatus(_ context.Context, _ dto.ReconcilePaymentStatusRequest) error {
	f.reconcileCalls++
	return nil
}

// Stripe delivers the same checkout.session.completed concurrently; every copy reads the
// payment as PENDING, but only the delivery whose claim lands may touch the invoice.
func TestHandleFlexPriceCheckoutPayment_ConcurrentDeliverySettlesOnce(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := &stripe.CheckoutSession{AmountTotal: 2300, Currency: "usd"}
	payment := &dto.PaymentResponse{
		ID: "pay_1", Amount: decimal.NewFromInt(23), DestinationID: "inv_1", PaymentStatus: types.PaymentStatusPending,
	}
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{
		payment:          payment,
		currentPayment:   &dto.PaymentResponse{ID: "pay_1", PaymentStatus: types.PaymentStatusSucceeded},
		updatePaymentErr: ierr.NewError("payment status changed during update").Mark(ierr.ErrVersionConflict),
	}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.NoError(t, err, "a duplicate delivery is acknowledged so Stripe stops retrying")
	require.NotNil(t, paymentSvc.updatePaymentReq.ExpectedStatus)
	require.Equal(t, types.PaymentStatusPending, *paymentSvc.updatePaymentReq.ExpectedStatus,
		"the claim must be conditioned on the status the webhook validated")
	require.Equal(t, 0, paymentSvc.recordAttemptCalls, "the losing delivery must not add an attempt")
	require.Equal(t, 0, invoiceSvc.reconcileCalls, "the losing delivery must not pay the invoice again")
}

// A claim lost to a void is not a duplicate: Stripe captured money Flexprice did not record,
// so the webhook must fail rather than be acknowledged.
func TestHandleFlexPriceCheckoutPayment_ClaimLostToVoidIsNotAcknowledged(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := &stripe.CheckoutSession{AmountTotal: 2300, Currency: "usd"}
	payment := &dto.PaymentResponse{
		ID: "pay_1", Amount: decimal.NewFromInt(23), DestinationID: "inv_1", PaymentStatus: types.PaymentStatusPending,
	}
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{
		payment:          payment,
		currentPayment:   &dto.PaymentResponse{ID: "pay_1", PaymentStatus: types.PaymentStatusVoided},
		updatePaymentErr: ierr.NewError("payment status changed during update").Mark(ierr.ErrVersionConflict),
	}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.True(t, ierr.IsVersionConflict(err), "the lost claim must surface, got %v", err)
	require.Equal(t, 0, paymentSvc.recordAttemptCalls)
	require.Equal(t, 0, invoiceSvc.reconcileCalls)
}

func TestHandleFlexPriceCheckoutPayment_DiscountNotAppliedWhenPaymentClaimFails(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := &stripe.CheckoutSession{
		AmountTotal: 8000,
		Discounts:   []*stripe.CheckoutSessionDiscount{{Coupon: &stripe.Coupon{ID: "cp_1"}}},
	}
	payment := &dto.PaymentResponse{ID: "pay_1", Amount: decimal.NewFromInt(100), DestinationID: "inv_1"}
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{payment: payment, updatePaymentErr: errors.New("payment status changed during update")}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.Error(t, err)
	require.Equal(t, 0, invoiceSvc.applyDiscountCalls, "a failed/conflicting payment claim must never apply the discount")
}

func TestHandleFlexPriceCheckoutPayment_DiscountAppliedAfterSuccessfulClaim(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := &stripe.CheckoutSession{
		AmountTotal: 8000,
		Discounts:   []*stripe.CheckoutSessionDiscount{{Coupon: &stripe.Coupon{ID: "cp_1"}}},
	}
	payment := &dto.PaymentResponse{ID: "pay_1", Amount: decimal.NewFromInt(100), DestinationID: "inv_1"}
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{payment: payment}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.NoError(t, err)
	require.Equal(t, 1, invoiceSvc.applyDiscountCalls)
	require.NotNil(t, paymentSvc.updatePaymentReq.Amount)
	require.True(t, decimal.NewFromInt(80).Equal(*paymentSvc.updatePaymentReq.Amount))
}

type hostedTestPaymentService struct {
	checkoutTestPaymentService
	listed      []*dto.PaymentResponse
	updateCalls int
}

func (f *hostedTestPaymentService) ListPayments(context.Context, *types.PaymentFilter) (*dto.ListPaymentsResponse, error) {
	return &dto.ListPaymentsResponse{Items: f.listed}, nil
}

func (f *hostedTestPaymentService) UpdatePayment(ctx context.Context, id string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	f.updateCalls++
	return f.checkoutTestPaymentService.UpdatePayment(ctx, id, req)
}

func TestCompleteHostedInvoicePayment_SettlesOnce(t *testing.T) {
	meta := map[string]string{types.GatewayMetadataKeyStripeInvoiceID: "in_1"}
	conflict := ierr.NewError("payment status changed during update").Mark(ierr.ErrVersionConflict)
	tests := []struct {
		name        string
		listed      *dto.PaymentResponse
		current     *dto.PaymentResponse
		getErr      error
		updateErr   error
		wantErr     error
		wantDone    bool
		wantUpdates int
	}{
		{
			name:        "pending payment is claimed",
			listed:      &dto.PaymentResponse{ID: "pay_1", PaymentStatus: types.PaymentStatusPending, GatewayMetadata: meta},
			wantDone:    true,
			wantUpdates: 1,
		},
		{
			name:        "claim lost to a concurrent delivery",
			listed:      &dto.PaymentResponse{ID: "pay_1", PaymentStatus: types.PaymentStatusPending, GatewayMetadata: meta},
			current:     &dto.PaymentResponse{ID: "pay_1", PaymentStatus: types.PaymentStatusSucceeded},
			updateErr:   conflict,
			wantErr:     errSettledByConcurrentDelivery,
			wantUpdates: 1,
		},
		{
			name:        "lost claim with unreadable payment keeps the conflict",
			listed:      &dto.PaymentResponse{ID: "pay_1", PaymentStatus: types.PaymentStatusPending, GatewayMetadata: meta},
			getErr:      ierr.NewError("db down").Mark(ierr.ErrDatabase),
			updateErr:   conflict,
			wantErr:     conflict,
			wantUpdates: 1,
		},
		{
			name: "delivery after the winning claim",
			listed: &dto.PaymentResponse{
				ID: "pay_1", PaymentStatus: types.PaymentStatusSucceeded, GatewayPaymentID: lo.ToPtr("pi_1"), GatewayMetadata: meta,
			},
			wantErr: errSettledByConcurrentDelivery,
		},
		{
			name: "payment settled by another intent is not this delivery",
			listed: &dto.PaymentResponse{
				ID: "pay_1", PaymentStatus: types.PaymentStatusSucceeded, GatewayPaymentID: lo.ToPtr("pi_other"), GatewayMetadata: meta,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &PaymentService{logger: logger.NewNoopLogger()}
			paymentSvc := &hostedTestPaymentService{
				checkoutTestPaymentService: checkoutTestPaymentService{currentPayment: tt.current, getPaymentErr: tt.getErr, updatePaymentErr: tt.updateErr},
				listed:                     []*dto.PaymentResponse{tt.listed},
			}

			done, err := s.completeHostedInvoicePayment(context.Background(), &stripe.PaymentIntent{ID: "pi_1"}, "inv_1", "in_1", paymentSvc)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantDone, done)
			require.Equal(t, tt.wantUpdates, paymentSvc.updateCalls)
			if tt.wantUpdates > 0 {
				require.Equal(t, types.PaymentStatusPending, lo.FromPtr(paymentSvc.updatePaymentReq.ExpectedStatus))
			}
		})
	}
}

type externalTestPaymentService struct {
	interfaces.PaymentService
	createReq *dto.CreatePaymentRequest
	updateReq dto.UpdatePaymentRequest
}

func (f *externalTestPaymentService) CreatePayment(_ context.Context, req *dto.CreatePaymentRequest) (*dto.PaymentResponse, error) {
	f.createReq = req
	return &dto.PaymentResponse{ID: "pay_1"}, nil
}

func (f *externalTestPaymentService) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	f.updateReq = req
	return &dto.PaymentResponse{ID: "pay_1"}, nil
}

func TestCreateExternalPaymentRecord(t *testing.T) {
	tests := []struct {
		name            string
		status          types.PaymentStatus
		lastError       *stripe.Error
		wantIdempotency string
		wantErrorMsg    string
	}{
		{name: "succeeded", status: types.PaymentStatusSucceeded},
		{name: "failed with decline", status: types.PaymentStatusFailed, lastError: &stripe.Error{Msg: "card declined"}, wantIdempotency: "stripe_failed_evt_1", wantErrorMsg: "card declined"},
		{name: "failed without error", status: types.PaymentStatusFailed, wantIdempotency: "stripe_failed_evt_1", wantErrorMsg: "Payment failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &PaymentService{logger: logger.NewNoopLogger()}
			paymentSvc := &externalTestPaymentService{}
			pi := &stripe.PaymentIntent{ID: "pi_1", Amount: 1000, Currency: "usd", LastPaymentError: tt.lastError, LatestCharge: &stripe.Charge{ID: "ch_1"}}

			require.NoError(t, s.CreateExternalPaymentRecord(context.Background(), pi, "inv_1", tt.status, "evt_1", paymentSvc))

			require.Equal(t, tt.wantIdempotency, paymentSvc.createReq.IdempotencyKey)
			require.Equal(t, "ch_1", paymentSvc.createReq.Metadata["stripe_charge_id"])
			require.Equal(t, string(tt.status), lo.FromPtr(paymentSvc.updateReq.PaymentStatus))
			require.Equal(t, "pi_1", lo.FromPtr(paymentSvc.updateReq.GatewayPaymentID))
			require.Equal(t, tt.wantErrorMsg, lo.FromPtr(paymentSvc.updateReq.ErrorMessage))
			require.Equal(t, tt.status == types.PaymentStatusFailed, paymentSvc.updateReq.FailedAt != nil)
			require.Equal(t, tt.status == types.PaymentStatusSucceeded, paymentSvc.updateReq.SucceededAt != nil)
		})
	}
}

// Booking back a Stripe payment (invoice_payment.paid / payment_intent.* for synced invoices).
func TestCreateExternalPaymentRecord_SmallestUnit(t *testing.T) {
	cases := []struct {
		name     string
		amount   int64
		currency stripe.Currency
		want     string
	}{
		{"USD control", 1234, "usd", "12.34"},
		{"JPY zero-decimal", 12000, "jpy", "12000"},
		{"KRW zero-decimal", 50000, "krw", "50000"},
		{"KWD three-decimal", 12345, "kwd", "12.345"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &PaymentService{logger: logger.NewNoopLogger()}
			paymentSvc := &externalTestPaymentService{}
			pi := &stripe.PaymentIntent{ID: "pi_1", Amount: tc.amount, Currency: tc.currency, LatestCharge: &stripe.Charge{ID: "ch_1"}}

			require.NoError(t, s.CreateExternalPaymentRecord(context.Background(), pi, "inv_1", types.PaymentStatusSucceeded, "evt_1", paymentSvc))

			require.True(t, decimal.RequireFromString(tc.want).Equal(paymentSvc.createReq.Amount), "got %s", paymentSvc.createReq.Amount)
		})
	}
}
