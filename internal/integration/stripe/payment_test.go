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

func TestItemizedCheckoutLineItems(t *testing.T) {
	line := func(unitAmount int64) *stripe.CheckoutSessionCreateLineItemParams {
		return &stripe.CheckoutSessionCreateLineItemParams{
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{UnitAmount: stripe.Int64(unitAmount)},
			Quantity:  stripe.Int64(1),
		}
	}
	lines := func(unitAmounts ...int64) []*stripe.CheckoutSessionCreateLineItemParams {
		result := make([]*stripe.CheckoutSessionCreateLineItemParams, 0, len(unitAmounts))
		for _, unitAmount := range unitAmounts {
			result = append(result, line(unitAmount))
		}
		return result
	}
	manyLines := func(count int) []*stripe.CheckoutSessionCreateLineItemParams {
		result := make([]*stripe.CheckoutSessionCreateLineItemParams, 0, count)
		for range count {
			result = append(result, line(100))
		}
		return result
	}

	tests := []struct {
		name      string
		lineItems []*stripe.CheckoutSessionCreateLineItemParams
		totalTax  string
		amount    int64
		wantLines int
		wantTax   int64
	}{
		{name: "untaxed lines match", lineItems: lines(5000, 3000), totalTax: "0", amount: 8000, wantLines: 2},
		{name: "exclusive tax becomes its own line", lineItems: lines(10000), totalTax: "18.50", amount: 11850, wantLines: 2, wantTax: 1850},
		{name: "inclusive tax is not added again", lineItems: lines(11850), totalTax: "18.50", amount: 11850, wantLines: 1},
		{name: "discount or credit makes lines exceed payment", lineItems: lines(10000), totalTax: "0", amount: 8000, wantLines: 0},
		{name: "tax does not close the gap", lineItems: lines(10000), totalTax: "10", amount: 11850, wantLines: 0},
		{name: "no synced lines", lineItems: nil, totalTax: "0", amount: 8000, wantLines: 0},
		{name: "exactly the checkout limit", lineItems: manyLines(100), totalTax: "0", amount: 10000, wantLines: 100},
		{name: "tax line would exceed the checkout limit", lineItems: manyLines(100), totalTax: "1", amount: 10100, wantLines: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := itemizedCheckoutLineItems(tt.lineItems, decimal.RequireFromString(tt.totalTax), tt.amount, "usd")

			require.Len(t, got, tt.wantLines)
			if tt.wantLines == 0 {
				return
			}
			require.Equal(t, tt.amount, checkoutLineItemsTotal(got), "checkout must charge exactly the payment")
			if tt.wantTax > 0 {
				taxLine := got[len(got)-1]
				require.Equal(t, "Tax", *taxLine.PriceData.ProductData.Name)
				require.Equal(t, tt.wantTax, *taxLine.PriceData.UnitAmount)
			}
		})
	}
}

func TestCheckoutLineItemsTotal(t *testing.T) {
	line := func(unitAmount, quantity int64) *stripe.CheckoutSessionCreateLineItemParams {
		return &stripe.CheckoutSessionCreateLineItemParams{
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{UnitAmount: stripe.Int64(unitAmount)},
			Quantity:  stripe.Int64(quantity),
		}
	}
	tests := []struct {
		name      string
		lineItems []*stripe.CheckoutSessionCreateLineItemParams
		want      int64
	}{
		{name: "no lines", lineItems: nil, want: 0},
		{name: "lines and tax", lineItems: []*stripe.CheckoutSessionCreateLineItemParams{line(5000, 1), line(3000, 1), line(1440, 1)}, want: 9440},
		{name: "quantity multiplies", lineItems: []*stripe.CheckoutSessionCreateLineItemParams{line(250, 4)}, want: 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, checkoutLineItemsTotal(tt.lineItems))
		})
	}
}

func TestComputeCheckoutDiscount_SessionMatchesPayment(t *testing.T) {
	tests := []struct {
		name            string
		session         *stripe.CheckoutSession
		requestedAmount decimal.Decimal
		currency        string
	}{
		{name: "exact amount", session: &stripe.CheckoutSession{AmountTotal: 10000, Currency: stripe.CurrencyUSD}, requestedAmount: decimal.NewFromInt(100), currency: "USD"},
		// JPY has zero decimal places: AmountTotal is already the yen amount, not cents.
		{name: "zero decimal currency", session: &stripe.CheckoutSession{AmountTotal: 10000, Currency: stripe.CurrencyJPY}, requestedAmount: decimal.NewFromInt(10000), currency: "JPY"},
		{name: "sub-unit rounding", session: &stripe.CheckoutSession{AmountTotal: 1234, Currency: stripe.CurrencyUSD}, requestedAmount: decimal.RequireFromString("12.345"), currency: "USD"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discount, metadataJSON, err := computeCheckoutDiscount(tt.session, tt.requestedAmount, tt.currency)

			require.NoError(t, err)
			require.True(t, decimal.Zero.Equal(discount))
			require.Empty(t, metadataJSON)
		})
	}
}

func TestComputeCheckoutDiscount_RecordedDiscountCoversShortfall(t *testing.T) {
	tests := []struct {
		name            string
		session         *stripe.CheckoutSession
		requestedAmount decimal.Decimal
		currency        string
		wantDiscount    decimal.Decimal
	}{
		{
			name: "coupon and promotion code",
			session: &stripe.CheckoutSession{
				AmountTotal:  8000,
				Currency:     stripe.CurrencyUSD,
				TotalDetails: &stripe.CheckoutSessionTotalDetails{AmountDiscount: 2000},
				Discounts: []*stripe.CheckoutSessionDiscount{{
					Coupon:        &stripe.Coupon{ID: "cp_1", Name: "20 off", AmountOff: 2000},
					PromotionCode: &stripe.PromotionCode{Code: "SAVE20"},
				}},
			},
			requestedAmount: decimal.NewFromInt(100),
			currency:        "USD",
			wantDiscount:    decimal.NewFromInt(20),
		},
		{
			name: "zero decimal currency",
			session: &stripe.CheckoutSession{
				AmountTotal:  8000,
				Currency:     stripe.CurrencyJPY,
				TotalDetails: &stripe.CheckoutSessionTotalDetails{AmountDiscount: 2000},
				Discounts:    []*stripe.CheckoutSessionDiscount{{Coupon: &stripe.Coupon{ID: "cp_1"}}},
			},
			requestedAmount: decimal.NewFromInt(10000),
			currency:        "JPY",
			wantDiscount:    decimal.NewFromInt(2000),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discount, metadataJSON, err := computeCheckoutDiscount(tt.session, tt.requestedAmount, tt.currency)

			require.NoError(t, err)
			require.True(t, tt.wantDiscount.Equal(discount), "discount %s", discount)

			var entries []stripeCheckoutDiscountEntry
			require.NoError(t, json.Unmarshal([]byte(metadataJSON), &entries))
			require.Len(t, entries, len(tt.session.Discounts))
		})
	}
}

func TestComputeCheckoutDiscount_MismatchIsRejected(t *testing.T) {
	tests := []struct {
		name    string
		session *stripe.CheckoutSession
	}{
		{name: "shortfall with no recorded discount", session: &stripe.CheckoutSession{AmountTotal: 1, Currency: stripe.CurrencyUSD}},
		{name: "discount total without discount entries", session: &stripe.CheckoutSession{
			AmountTotal: 9000, Currency: stripe.CurrencyUSD,
			TotalDetails: &stripe.CheckoutSessionTotalDetails{AmountDiscount: 1000},
		}},
		{name: "discount entries without discount total", session: &stripe.CheckoutSession{
			AmountTotal: 9000, Currency: stripe.CurrencyUSD,
			Discounts: []*stripe.CheckoutSessionDiscount{{Coupon: &stripe.Coupon{ID: "cp_1"}}},
		}},
		{name: "recorded discount smaller than shortfall", session: &stripe.CheckoutSession{
			AmountTotal: 1, Currency: stripe.CurrencyUSD,
			TotalDetails: &stripe.CheckoutSessionTotalDetails{AmountDiscount: 1000},
			Discounts:    []*stripe.CheckoutSessionDiscount{{Coupon: &stripe.Coupon{ID: "cp_1"}}},
		}},
		{name: "captured more than requested", session: &stripe.CheckoutSession{AmountTotal: 10500, Currency: stripe.CurrencyUSD}},
		{name: "different currency", session: &stripe.CheckoutSession{AmountTotal: 10000, Currency: stripe.CurrencyEUR}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discount, metadataJSON, err := computeCheckoutDiscount(tt.session, decimal.NewFromInt(100), "USD")

			require.Error(t, err)
			require.True(t, ierr.IsValidation(err))
			require.True(t, decimal.Zero.Equal(discount))
			require.Empty(t, metadataJSON)
		})
	}
}

func TestComputeCheckoutDiscount_NilCouponOrPromotionCode(t *testing.T) {
	session := &stripe.CheckoutSession{
		AmountTotal:  9000,
		Currency:     stripe.CurrencyUSD,
		TotalDetails: &stripe.CheckoutSessionTotalDetails{AmountDiscount: 1000},
		Discounts: []*stripe.CheckoutSessionDiscount{
			{Coupon: nil, PromotionCode: &stripe.PromotionCode{Code: "NOCOUPON"}},
		},
	}

	_, metadataJSON, err := computeCheckoutDiscount(session, decimal.NewFromInt(100), "USD")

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
	updatePaymentErr   error
	updatePaymentReq   dto.UpdatePaymentRequest
	updatePaymentCalls int
	attemptCalls       int
}

func (f *checkoutTestPaymentService) UpdatePayment(_ context.Context, _ string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	f.updatePaymentReq = req
	f.updatePaymentCalls++
	if f.updatePaymentErr != nil {
		return nil, f.updatePaymentErr
	}
	return &dto.PaymentResponse{}, nil
}

func (f *checkoutTestPaymentService) RecordAttempt(context.Context, string, dto.RecordAttemptRequest) error {
	f.attemptCalls++
	return nil
}

func (f *checkoutTestPaymentService) GetPayment(_ context.Context, _ dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	return f.payment, nil
}

type checkoutTestInvoiceService struct {
	interfaces.InvoiceService
	applyDiscountCalls int
	reconcileCalls     int
	reconciledAmount   decimal.Decimal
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

func (f *checkoutTestInvoiceService) ReconcilePaymentStatus(_ context.Context, req dto.ReconcilePaymentStatusRequest) error {
	f.reconcileCalls++
	if req.Amount != nil {
		f.reconciledAmount = *req.Amount
	}
	return nil
}

func TestHandleFlexPriceCheckoutPayment_DiscountNotAppliedWhenPaymentClaimFails(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := discountedCheckoutSession()
	payment := checkoutTestPayment()
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{payment: payment, updatePaymentErr: errors.New("payment status changed during update")}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.Error(t, err)
	require.Equal(t, 0, invoiceSvc.applyDiscountCalls, "a failed/conflicting payment claim must never apply the discount")
}

func TestHandleFlexPriceCheckoutPayment_DiscountAppliedAfterSuccessfulClaim(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := discountedCheckoutSession()
	payment := checkoutTestPayment()
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{payment: payment}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.NoError(t, err)
	require.Equal(t, 1, invoiceSvc.applyDiscountCalls)
	require.NotNil(t, paymentSvc.updatePaymentReq.Amount)
	require.True(t, decimal.NewFromInt(80).Equal(*paymentSvc.updatePaymentReq.Amount))
	require.True(t, decimal.NewFromInt(80).Equal(invoiceSvc.reconciledAmount))
}

func TestHandleFlexPriceCheckoutPayment_ExactAmountKeepsStoredAmount(t *testing.T) {
	s := &PaymentService{logger: logger.NewNoopLogger()}
	session := &stripe.CheckoutSession{AmountTotal: 10000, Currency: stripe.CurrencyUSD}
	payment := checkoutTestPayment()
	invoiceSvc := &checkoutTestInvoiceService{}
	paymentSvc := &checkoutTestPaymentService{payment: payment}

	err := s.HandleFlexPriceCheckoutPayment(context.Background(), session, nil, payment, nil, invoiceSvc, paymentSvc)

	require.NoError(t, err)
	require.Nil(t, paymentSvc.updatePaymentReq.Amount, "the stored payment amount stays authoritative")
	require.NotNil(t, paymentSvc.updatePaymentReq.PaymentStatus)
	require.Equal(t, string(types.PaymentStatusSucceeded), *paymentSvc.updatePaymentReq.PaymentStatus)
	require.Equal(t, 0, invoiceSvc.applyDiscountCalls)
	require.True(t, decimal.NewFromInt(100).Equal(invoiceSvc.reconciledAmount))
}

func TestHandleFlexPriceCheckoutPayment_MismatchLeavesPaymentAndInvoiceUntouched(t *testing.T) {
	tests := []struct {
		name    string
		session *stripe.CheckoutSession
	}{
		{name: "shortfall with no recorded discount", session: &stripe.CheckoutSession{AmountTotal: 1, Currency: stripe.CurrencyUSD}},
		{name: "different currency", session: &stripe.CheckoutSession{AmountTotal: 10000, Currency: stripe.CurrencyEUR}},
		{name: "captured more than requested", session: &stripe.CheckoutSession{AmountTotal: 20000, Currency: stripe.CurrencyUSD}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &PaymentService{logger: logger.NewNoopLogger()}
			payment := checkoutTestPayment()
			invoiceSvc := &checkoutTestInvoiceService{}
			paymentSvc := &checkoutTestPaymentService{payment: payment}

			err := s.HandleFlexPriceCheckoutPayment(context.Background(), tt.session, nil, payment, nil, invoiceSvc, paymentSvc)

			require.Error(t, err)
			require.Equal(t, 0, paymentSvc.updatePaymentCalls, "a mismatched checkout must not mark the payment succeeded")
			require.Equal(t, 0, paymentSvc.attemptCalls)
			require.Equal(t, 0, invoiceSvc.applyDiscountCalls, "a mismatched checkout must not rewrite the invoice total")
			require.Equal(t, 0, invoiceSvc.reconcileCalls)
		})
	}
}

func discountedCheckoutSession() *stripe.CheckoutSession {
	return &stripe.CheckoutSession{
		AmountTotal:  8000,
		Currency:     stripe.CurrencyUSD,
		TotalDetails: &stripe.CheckoutSessionTotalDetails{AmountDiscount: 2000},
		Discounts:    []*stripe.CheckoutSessionDiscount{{Coupon: &stripe.Coupon{ID: "cp_1"}}},
	}
}

func checkoutTestPayment() *dto.PaymentResponse {
	return &dto.PaymentResponse{ID: "pay_1", Amount: decimal.NewFromInt(100), Currency: "USD", DestinationID: "inv_1"}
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
