package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/payment"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	pdf "github.com/flexprice/flexprice/internal/domain/pdf"
	domainPrice "github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/integration/chargebee"
	integrationevents "github.com/flexprice/flexprice/internal/integration/events"
	"github.com/flexprice/flexprice/internal/integration/moyasar"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/integration/quickbooks"
	"github.com/flexprice/flexprice/internal/integration/razorpay"
	"github.com/flexprice/flexprice/internal/integration/stripe"
	"github.com/flexprice/flexprice/internal/integration/zoho"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type InvoiceService interface {
	// Embed the basic interface from interfaces package
	interfaces.InvoiceService

	// Additional methods specific to this service
	// CheckInvoicePayable returns an invalid-operation error when the customer cannot pay the invoice now.
	CheckInvoicePayable(ctx context.Context, inv *dto.InvoiceResponse) error
	CreateOneOffInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, error)
	CreateEmptyDraftInvoice(ctx context.Context, req dto.CreateDraftInvoiceRequest) (*dto.InvoiceResponse, error)
	CreateComputedDraftInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, bool, error)
	FinalizeInvoice(ctx context.Context, id string, req dto.FinalizeInvoiceRequest) error
	ProcessDraftInvoice(ctx context.Context, id string, paymentParams *dto.PaymentParameters, sub *subscription.Subscription, flowType types.InvoiceFlowType) error
	UpdatePaymentStatus(ctx context.Context, id string, status types.PaymentStatus, amount *decimal.Decimal) error
	CreateSubscriptionInvoice(ctx context.Context, req *dto.CreateSubscriptionInvoiceRequest, paymentParams *dto.PaymentParameters, flowType types.InvoiceFlowType, isDraftSubscription bool) (*dto.InvoiceResponse, *subscription.Subscription, error)
	CreateDraftInvoiceForSubscription(ctx context.Context, req dto.CreateSubscriptionDraftInvoiceRequest) (*dto.InvoiceResponse, error)
	ComputeInvoice(ctx context.Context, invoiceID string, req *dto.InvoiceComputeRequest) (*invoice.Invoice, bool, error)
	GetInvoiceWithoutLineItems(ctx context.Context, id string) (*invoice.Invoice, error)
	// GetOrComputeCurrentPeriodDraft gets or creates the subscription's cycle draft for its current
	// period and computes it. skipped is true when the period is already invoiced or has no charges.
	GetOrComputeCurrentPeriodDraft(ctx context.Context, sub *subscription.Subscription) (inv *invoice.Invoice, skipped bool, err error)
	// ListOpenCycleDrafts returns the subscription's unfinalized cycle drafts for periods starting
	// before startedBefore, oldest first, with their line items.
	ListOpenCycleDrafts(ctx context.Context, subscriptionID string, startedBefore time.Time) ([]*invoice.Invoice, error)
	// MoveCycleDraft moves the subscription's open draft for its current period to end at periodEnd
	// under reason, so a flow that ends the period early bills that draft instead of a new invoice.
	// Returns the moved draft, or nil when there was none.
	MoveCycleDraft(ctx context.Context, sub *subscription.Subscription, periodEnd time.Time, reason types.InvoiceBillingReason) (*invoice.Invoice, error)
	// VoidCycleDraft voids the subscription's open draft for its current period, refunding credits
	// already applied to it. A no-op when there is no open draft.
	VoidCycleDraft(ctx context.Context, sub *subscription.Subscription) error
	GetPreviewInvoice(ctx context.Context, req dto.GetPreviewInvoiceRequest) (*dto.InvoiceResponse, error)
	GetInternalPreviewInvoice(ctx context.Context, req dto.GetPreviewInvoiceRequest) (*dto.InvoiceResponse, error)
	CreatePreviewInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, error)
	GetCustomerInvoiceSummary(ctx context.Context, customerID string, currency string) (*dto.CustomerInvoiceSummary, error)
	GetUnpaidInvoicesToBePaid(ctx context.Context, req dto.GetUnpaidInvoicesToBePaidRequest) (*dto.GetUnpaidInvoicesToBePaidResponse, error)
	GetCustomerMultiCurrencyInvoiceSummary(ctx context.Context, customerID string) (*dto.CustomerMultiCurrencyInvoiceSummary, error)
	AttemptPayment(ctx context.Context, id string) error
	GetInvoicePDF(ctx context.Context, req dto.InvoicePDFRequest) ([]byte, error)
	GetInvoicePDFUrl(ctx context.Context, req dto.InvoicePDFRequest) (string, error)
	// GetInvoiceBillingEntity is the billing entity frozen at finalization, else the customer's entity now; nil means the tenant bills.
	// An issued invoice without a frozen billing entity predates billing entities, so the tenant stays its biller.
	GetInvoiceBillingEntity(ctx context.Context, inv *invoice.Invoice) (*types.InvoiceBillingEntity, error)
	// GetInvoiceIssuerBranding is the invoice issuer's name and branding image keys, read live.
	GetInvoiceIssuerBranding(ctx context.Context, inv *invoice.Invoice) (*issuerBrand, error)
	RecalculateInvoice(ctx context.Context, id string) (*dto.InvoiceResponse, error)
	RecalculateInvoiceV2(ctx context.Context, id string, finalize bool) (*dto.InvoiceResponse, error)
	RecalculateInvoiceAmounts(ctx context.Context, invoiceID string) error
	CalculatePriceBreakdown(ctx context.Context, inv *dto.InvoiceResponse) (map[string][]dto.SourceUsageItem, error)
	CalculateUsageBreakdown(ctx context.Context, inv *dto.InvoiceResponse, groupBy []string, forceRealtimeRecalculation bool) (map[string][]dto.UsageBreakdownItem, error)
	GetInvoiceWithBreakdown(ctx context.Context, req dto.GetInvoiceWithBreakdownRequest) (*dto.InvoiceResponse, error)
	// WithHostedInvoiceURLs sets hosted_invoice_url on responses returned to tenants, customers and webhooks.
	WithHostedInvoiceURLs(ctx context.Context, invoices ...*dto.InvoiceResponse) error
	TriggerCommunication(ctx context.Context, id string) error
	TriggerWebhook(ctx context.Context, invoiceID string, eventName types.WebhookEventName) error
	HandleIncompleteSubscriptionPayment(ctx context.Context, invoice *invoice.Invoice) error

	// Cron methods
	SyncInvoiceToExternalVendors(ctx context.Context, invoiceID string) error
	SyncInvoiceToStripeIfEnabled(ctx context.Context, invoiceID string, collectionMethod string) error
	SyncInvoiceToRazorpayIfEnabled(ctx context.Context, invoiceID string) error
	SyncInvoiceToChargebeeIfEnabled(ctx context.Context, invoiceID string) error
	SyncInvoiceToQuickBooksIfEnabled(ctx context.Context, invoiceID string) error
	SyncInvoiceToZohoBooksIfEnabled(ctx context.Context, invoiceID string) error
	SyncInvoiceToMoyasarIfEnabled(ctx context.Context, inv *invoice.Invoice) error
	PublishInvoiceSyncWebhook(ctx context.Context, invoiceID string, provider types.SecretProvider, syncErr string)
	PublishInvoicePaymentFailed(ctx context.Context, event webhookDto.InternalInvoicePaymentFailedEvent)
	IsFinalizationDue(ctx context.Context, invoiceID string) (bool, error)
	IsAutoProcessingEnabled(ctx context.Context) (bool, error)
	IsInvoiceFinalizationDue(ctx context.Context, inv *invoice.Invoice) (bool, error)
	ListFinalizationCandidates(ctx context.Context, afterID string, limit int) ([]*invoice.Invoice, error)

	// ListSubscriptionsDueForDailyDraftCompute returns subscriptions due for daily processing.
	ListSubscriptionsDueForDailyDraftCompute(ctx context.Context) ([]*subscription.Subscription, error)

	DistributeInvoiceLevelDiscount(ctx context.Context, lineItems []*invoice.InvoiceLineItem, invoiceDiscountAmount decimal.Decimal) error

	// RecalculateTaxesOnInvoice recomputes an invoice's tax and updates total_tax / total /
	// amount_due. Every run replaces the invoice's tax_applied rows.
	RecalculateTaxesOnInvoice(ctx context.Context, inv *invoice.Invoice) (*invoice.Invoice, error)

	UpdateLineItem(ctx context.Context, invoiceID, lineItemID string, req dto.UpdateLineItemRequest) (*dto.InvoiceResponse, error)

	AddBulkLineItem(ctx context.Context, invoiceID string, req dto.AddBulkLineItemRequest) (*dto.InvoiceResponse, error)

	RemoveBulkLineItem(ctx context.Context, invoiceID string, req dto.RemoveBulkLineItemRequest) (*dto.InvoiceResponse, error)

	ModifyInvoice(ctx context.Context, invoiceID string, req dto.ExecuteInvoiceModifyRequest) (*dto.InvoiceModifyResponse, error)
}

type invoiceService struct {
	ServiceParams
	idempGen *idempotency.Generator
}

func NewInvoiceService(params ServiceParams) InvoiceService {
	return &invoiceService{
		ServiceParams: params,
		idempGen:      idempotency.NewGenerator(),
	}
}

func (s *invoiceService) CreateOneOffInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, error) {
	if req.Checkout != nil {
		if err := req.ValidateForCheckout(); err != nil {
			return nil, err
		}
	}

	if err := s.validateInvoiceBillingCurrency(ctx, req); err != nil {
		return nil, err
	}

	// Validate coupons
	couponValidationService := NewCouponValidationService(s.ServiceParams)
	validCoupons := make([]dto.InvoiceCoupon, 0)
	for _, couponID := range req.Coupons {
		coupon, err := s.CouponRepo.Get(ctx, couponID)
		if err != nil {
			s.Logger.Error(ctx, "failed to get coupon", "error", err, "coupon_id", couponID)
			continue
		}
		if err := couponValidationService.ValidateCoupon(ctx, *coupon, nil); err != nil {
			s.Logger.Error(ctx, "failed to validate coupon", "error", err, "coupon_id", couponID)
			continue
		}
		// ValidateCoupon only checks currency when given a subscription, and there is none here.
		if coupon.Currency != "" && !types.IsMatchingCurrency(coupon.Currency, req.Currency) {
			s.Logger.Info(ctx, "skipping coupon - currency mismatch",
				"coupon_id", couponID,
				"coupon_currency", coupon.Currency,
				"invoice_currency", req.Currency)
			continue
		}
		validCoupons = append(validCoupons, dto.InvoiceCoupon{
			CouponID: couponID,
		})
	}
	req.InvoiceCoupons = validCoupons

	// Prepare tax rates
	taxService := NewTaxService(s.ServiceParams)
	preparedTaxRates, err := taxService.PrepareTaxRatesForInvoice(ctx, req)
	if err != nil {
		s.Logger.Error(ctx, "failed to prepare tax rates for invoice", "error", err)
		return nil, err
	}
	req.PreparedTaxRates = preparedTaxRates

	if req.Checkout != nil {
		return s.startCheckoutOnOneOffInvoice(ctx, req)
	}

	// Delegate to CreateInvoice which handles draft-first flow: create draft, compute, finalize, webhook
	resp, err := s.CreateInvoice(ctx, req)
	if err != nil {
		return nil, err
	}

	if req.ForceSyncInvoice {
		if err := s.SyncInvoiceToMoyasarIfEnabled(ctx, &resp.Invoice); err != nil {
			s.Logger.Error(ctx, "force sync to Moyasar failed",
				"error", err, "invoice_id", resp.ID)
			return resp, nil
		}
		inv, err := s.InvoiceRepo.Get(ctx, resp.ID)
		if err != nil {
			s.Logger.Error(ctx, "failed to reload invoice after Moyasar sync",
				"error", err, "invoice_id", resp.ID)
			return resp, nil
		}
		resp = dto.NewInvoiceResponse(inv)
	}

	return resp, nil
}

// CreateEmptyDraftInvoice creates a zero-dollar draft invoice without line items or invoice number.
// The invoice is created with status DRAFT, zero amounts, and no invoice number assigned.
// Use ComputeInvoice to populate line items (for subscription) and apply coupons/taxes.
// Use FinalizeInvoice to assign the invoice number and seal the invoice.
func (s *invoiceService) CreateEmptyDraftInvoice(ctx context.Context, req dto.CreateDraftInvoiceRequest) (*dto.InvoiceResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var resp *dto.InvoiceResponse
	var created *invoice.Invoice

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// 1. Generate idempotency key if not provided
		var idempKey string
		if req.IdempotencyKey == nil {
			if req.SubscriptionID != nil {
				idempKey = s.subscriptionInvoiceKey(ctx, req.CustomerID, *req.SubscriptionID, req.BillingReason, req.PeriodStart, req.PeriodEnd)
			} else {
				// For one-off invoices, a timestamp is required to ensure uniqueness
				idempKey = s.idempGen.GenerateKey(idempotency.ScopeOneOffInvoice, map[string]interface{}{
					"tenant_id":      types.GetTenantID(ctx),
					"environment_id": types.GetEnvironmentID(ctx),
					"customer_id":    req.CustomerID,
					"period_start":   truncatedToMinute(req.PeriodStart),
					"period_end":     truncatedToMinute(req.PeriodEnd),
					"timestamp":      clock.Now(),
				})
			}
		} else {
			idempKey = *req.IdempotencyKey
		}

		// 2. Check for existing invoice with same idempotency key (idempotent draft creation)
		existing, err := s.InvoiceRepo.GetByIdempotencyKey(txCtx, idempKey)
		if err != nil && !ierr.IsNotFound(err) {
			return ierr.WithError(err).WithHint("failed to check idempotency").Mark(ierr.ErrDatabase)
		}
		if existing != nil {
			if existing.InvoiceStatus == types.InvoiceStatusDraft || existing.InvoiceStatus == types.InvoiceStatusSkipped {
				s.Logger.Info(ctx, "draft/skipped invoice already exists for idempotency key, returning existing", "invoice_id", existing.ID)
				resp = dto.NewInvoiceResponse(existing)
				return nil
			}
			s.Logger.Info(ctx, "invoice already exists, returning existing invoice")
			return ierr.NewError("invoice already exists").
				WithHint("invoice already exists").
				WithReportableDetails(map[string]interface{}{
					"invoice_id": existing.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}

		// 3. For subscription invoices, check period uniqueness (when no caller key) and get billing sequence.
		// Callers that supply IdempotencyKey own uniqueness (e.g. mid-cycle one-off proration charges).
		// Period uniqueness remains for cycle/opening invoices that rely on the auto-generated key.
		var billingSeq *int
		if req.SubscriptionID != nil {
			if req.IdempotencyKey == nil {
				existingForPeriod, err := s.InvoiceRepo.GetForPeriod(txCtx, *req.SubscriptionID, *req.PeriodStart, *req.PeriodEnd, string(req.BillingReason))
				if err != nil && !ierr.IsNotFound(err) {
					return err
				}
				if existingForPeriod != nil {
					if existingForPeriod.InvoiceStatus == types.InvoiceStatusDraft || existingForPeriod.InvoiceStatus == types.InvoiceStatusSkipped {
						s.Logger.Info(ctx, "draft/skipped invoice already exists for period, returning existing",
							"invoice_id", existingForPeriod.ID,
							"subscription_id", *req.SubscriptionID,
							"period_start", *req.PeriodStart,
							"period_end", *req.PeriodEnd)
						resp = dto.NewInvoiceResponse(existingForPeriod)
						return nil
					}
					s.Logger.Debug(ctx, "invoice already exists for subscription period",
						"invoice_id", existingForPeriod.ID,
						"subscription_id", *req.SubscriptionID,
						"period_start", *req.PeriodStart,
						"period_end", *req.PeriodEnd)
					return ierr.NewError("invoice already exists").
						WithHint("invoice already exists for this period").
						WithReportableDetails(map[string]interface{}{
							"invoice_id": existingForPeriod.ID,
						}).
						Mark(ierr.ErrAlreadyExists)
				}
			}

			// Get billing sequence
			seq, err := s.InvoiceRepo.GetNextBillingSequence(txCtx, *req.SubscriptionID)
			if err != nil {
				return err
			}
			billingSeq = &seq
		}

		// 4. Create invoice (no invoice number for draft) — ToDraftInvoice returns zero amounts
		inv, err := req.ToDraftInvoice(txCtx)
		if err != nil {
			return err
		}

		inv.IdempotencyKey = &idempKey
		inv.BillingSequence = billingSeq
		inv.InvoiceStatus = types.InvoiceStatusDraft
		cust, err := s.CustomerRepo.Get(txCtx, inv.CustomerID)
		if err != nil {
			return err
		}
		billingEntity, err := NewBillingEntityService(s.ServiceParams).EffectiveEntity(txCtx, cust)
		if err != nil {
			return err
		}
		if billingEntity != nil {
			inv.BillingEntityID = lo.ToPtr(billingEntity.ID)
		}

		// Entities bill in the custom currency, invoices in fiat. Amounts live in
		// custom_currency; the fiat columns are projected from it.
		settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
		ccCfg, err := GetSetting[types.CustomCurrencyConfig](settingsSvc, txCtx, types.SettingKeyCustomCurrencyConfig)
		if err != nil {
			return err
		}
		code := strings.ToLower(req.Currency)
		if ccCfg.IsCustom(code) {
			fiat, rate, err := s.customCurrencyFiatTarget(txCtx, ccCfg, code, req.CustomerID)
			if err != nil {
				return err
			}
			inv.Currency = fiat
			inv.CustomCurrency = &types.CustomCurrency{
				Code: code,
				Rate: rate,
			}
		}

		// Validate invoice
		if err := inv.Validate(); err != nil {
			return err
		}

		// Create invoice with line items (must use txCtx so it participates in this transaction)
		if err := s.InvoiceRepo.Create(txCtx, inv); err != nil {
			return err
		}
		created = inv

		resp = dto.NewInvoiceResponse(inv)
		return nil
	})

	if err != nil {
		s.Logger.Error(ctx, "failed to create invoice",
			"error", err,
			"customer_id", req.CustomerID,
			"subscription_id", req.SubscriptionID)
		return nil, err
	}
	if created != nil {
		recordInvoiceTransition(ctx, created)
	}

	if resp.InvoiceStatus == types.InvoiceStatusFinalized {
		notifyInvoiceFinalized(ctx, s.ServiceParams, resp.ID)
	}

	return resp, nil
}

func recordInvoiceTransition(ctx context.Context, inv *invoice.Invoice) {
	metrics.RecordCounter(ctx, metrics.InvoiceTransitions, 1,
		metrics.L(metrics.KeyInvoiceType, string(inv.InvoiceType)),
		metrics.L(metrics.KeyBillingReason, inv.BillingReason),
		metrics.L(metrics.KeyStatus, string(inv.InvoiceStatus)),
	)
}

// This wrapper delegates to the draft-first flow. Invoice number is assigned during FinalizeInvoice.
func (s *invoiceService) CreateInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Delegate to draft-first flow
	draftReq := req.ToDraftRequest()
	draft, err := s.CreateEmptyDraftInvoice(ctx, draftReq)
	if err != nil {
		return nil, err
	}

	// Compute to assign invoice number and apply coupons/taxes
	computeReq := req.ToComputeRequest()
	inv, skipped, err := s.ComputeInvoice(ctx, draft.ID, &computeReq)
	if err != nil {
		return nil, err
	}

	// If invoice was skipped (zero-dollar), return it without further processing
	if skipped {
		return dto.NewInvoiceResponse(inv), nil
	}

	// Check if we need to finalize (original CreateInvoice would auto-finalize for one-off/credit)
	shouldFinalize := req.InvoiceType == types.InvoiceTypeOneOff || req.InvoiceType == types.InvoiceTypeCredit
	if req.InvoiceStatus != nil && *req.InvoiceStatus == types.InvoiceStatusFinalized {
		shouldFinalize = true
	}

	if shouldFinalize {
		if err := s.FinalizeInvoice(ctx, draft.ID, dto.FinalizeInvoiceRequest{}); err != nil {
			return nil, err
		}
	}

	// Get the updated invoice
	inv, err = s.InvoiceRepo.Get(ctx, draft.ID)
	if err != nil {
		return nil, err
	}

	return dto.NewInvoiceResponse(inv), nil
}

func (s *invoiceService) CreateComputedDraftInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, bool, error) {
	// Compute only falls back to resolving tax for subscription invoices, so resolve it here.
	if req.PreparedTaxRates == nil {
		preparedTaxRates, err := NewTaxService(s.ServiceParams).PrepareTaxRatesForInvoice(ctx, req)
		if err != nil {
			return nil, false, err
		}
		req.PreparedTaxRates = preparedTaxRates
	}

	draftResp, err := s.CreateEmptyDraftInvoice(ctx, req.ToDraftRequest())
	if err != nil {
		return nil, false, err
	}

	computeReq := req.ToComputeRequest()
	inv, skipped, err := s.ComputeInvoice(ctx, draftResp.ID, &computeReq)
	if err != nil {
		return nil, false, err
	}
	if skipped {
		return dto.NewInvoiceResponse(inv), true, nil
	}

	return dto.NewInvoiceResponse(inv), false, nil
}

// subscriptionInvoiceKey is the idempotency key of a subscription invoice for a period and billing
// reason. Period bounds are truncated to the minute so concurrent requests for the same period
// (e.g. simultaneous cancellations) dedupe to one invoice.
func (s *invoiceService) subscriptionInvoiceKey(ctx context.Context, customerID, subscriptionID string, reason types.InvoiceBillingReason, periodStart, periodEnd *time.Time) string {
	return s.idempGen.GenerateKey(idempotency.ScopeSubscriptionInvoice, map[string]interface{}{
		"tenant_id":       types.GetTenantID(ctx),
		"environment_id":  types.GetEnvironmentID(ctx),
		"customer_id":     customerID,
		"subscription_id": subscriptionID,
		"billing_reason":  string(reason),
		"period_start":    truncatedToMinute(periodStart),
		"period_end":      truncatedToMinute(periodEnd),
	})
}

func truncatedToMinute(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return t
	}
	truncated := t.Truncate(time.Minute)
	return &truncated
}

// CreateDraftInvoiceForSubscription creates a zero-dollar draft invoice without line items for a subscription period.
// No invoice number is assigned. Use ComputeInvoice to populate line items and FinalizeInvoice to assign the number.
func (s *invoiceService) CreateDraftInvoiceForSubscription(ctx context.Context, req dto.CreateSubscriptionDraftInvoiceRequest) (*dto.InvoiceResponse, error) {
	sub, _, err := s.SubRepo.GetWithLineItems(ctx, req.SubscriptionID)
	if err != nil {
		return nil, err
	}
	billingPeriodStr := string(sub.BillingPeriod)
	invoicingCustomerID := sub.GetInvoicingCustomerID()
	billingReason := types.InvoiceBillingReasonSubscriptionCycle
	switch req.ReferencePoint {
	case types.ReferencePointPeriodStart:
		billingReason = types.InvoiceBillingReasonSubscriptionCreate
	case types.ReferencePointCancel:
		billingReason = types.InvoiceBillingReasonProration
	}
	if req.BillingReason != "" {
		billingReason = req.BillingReason
	}
	draftReq := dto.CreateDraftInvoiceRequest{
		CustomerID:     invoicingCustomerID,
		SubscriptionID: lo.ToPtr(sub.ID),
		InvoiceType:    types.InvoiceTypeSubscription,
		Currency:       sub.Currency,
		BillingPeriod:  &billingPeriodStr,
		PeriodStart:    &req.PeriodStart,
		PeriodEnd:      &req.PeriodEnd,
		BillingReason:  billingReason,
		SourceType:     req.SourceType,
	}
	draftReq.SubscriptionCustomerID = &sub.CustomerID
	return s.CreateEmptyDraftInvoice(ctx, draftReq)
}

func (s *invoiceService) GetOrComputeCurrentPeriodDraft(ctx context.Context, sub *subscription.Subscription) (*invoice.Invoice, bool, error) {
	// Same key as the period-end billing run, which reuses this draft.
	draft, err := s.CreateDraftInvoiceForSubscription(ctx, dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: sub.ID,
		PeriodStart:    sub.CurrentPeriodStart,
		PeriodEnd:      sub.CurrentPeriodEnd,
		ReferencePoint: types.ReferencePointPeriodEnd,
	})
	if err != nil {
		if ierr.IsAlreadyExists(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return s.ComputeInvoice(ctx, draft.ID, nil)
}

func (s *invoiceService) MoveCycleDraft(ctx context.Context, sub *subscription.Subscription, periodEnd time.Time, reason types.InvoiceBillingReason) (*invoice.Invoice, error) {
	draft, err := s.currentCycleDraft(ctx, sub)
	if err != nil || draft == nil {
		return nil, err
	}
	key := s.subscriptionInvoiceKey(ctx, draft.CustomerID, sub.ID, reason, draft.PeriodStart, &periodEnd)
	issueDate := lo.FromPtrOr(invoice.IssueDateFor(reason, draft.PeriodStart, &periodEnd), lo.FromPtr(draft.IssueDate))

	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Same row lock as ComputeInvoice, so the expiry job can't apply credits mid-move.
		if _, err := s.InvoiceRepo.GetForUpdate(txCtx, draft.ID); err != nil {
			return err
		}
		if err := s.InvoiceRepo.UpdateDraftInvoicePeriod(txCtx, draft.ID, periodEnd, issueDate, string(reason), key); err != nil {
			return err
		}
		s.Logger.Info(ctx, "moved the open draft to the period's new end",
			"invoice_id", draft.ID,
			"subscription_id", sub.ID,
			"period_end", periodEnd,
			"billing_reason", reason,
		)
		return nil
	})
	if err != nil {
		return nil, err
	}
	draft.PeriodEnd = &periodEnd
	draft.IssueDate = &issueDate
	draft.BillingReason = string(reason)
	draft.IdempotencyKey = &key
	return draft, nil
}

func (s *invoiceService) VoidCycleDraft(ctx context.Context, sub *subscription.Subscription) error {
	draft, err := s.currentCycleDraft(ctx, sub)
	if err != nil || draft == nil {
		return err
	}
	if _, err := s.VoidInvoice(ctx, draft.ID, dto.InvoiceVoidRequest{}); err != nil {
		return err
	}
	s.Logger.Info(ctx, "voided the open draft of a period that ended without an invoice",
		"invoice_id", draft.ID,
		"subscription_id", sub.ID,
		"credits_refunded", draft.TotalPrepaidCreditsApplied,
	)
	return nil
}

// currentCycleDraft returns the subscription's open cycle draft for its current period, or nil.
func (s *invoiceService) currentCycleDraft(ctx context.Context, sub *subscription.Subscription) (*invoice.Invoice, error) {
	periodInvoice, err := s.InvoiceRepo.GetForPeriod(ctx, sub.ID, sub.CurrentPeriodStart, sub.CurrentPeriodEnd,
		string(types.InvoiceBillingReasonSubscriptionCycle))
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A paused subscription's invoice is SKIPPED mid-period while its active time bills $0, and is still the period's one invoice.
	skippedWhilePaused := sub.ActivePauseID != nil && periodInvoice.InvoiceStatus == types.InvoiceStatusSkipped
	if periodInvoice.InvoiceStatus != types.InvoiceStatusDraft && !skippedWhilePaused {
		return nil, nil
	}
	return periodInvoice, nil
}

func (s *invoiceService) ListOpenCycleDrafts(ctx context.Context, subscriptionID string, startedBefore time.Time) ([]*invoice.Invoice, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	filter.InvoiceType = types.InvoiceTypeSubscription
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionCycle
	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	// Strictly before startedBefore: the filter's period-start bound is inclusive.
	drafts := lo.Filter(invoices, func(inv *invoice.Invoice, _ int) bool {
		return inv.PeriodStart != nil && inv.PeriodEnd != nil && inv.PeriodStart.Before(startedBefore)
	})
	sort.SliceStable(drafts, func(i, j int) bool { return drafts[i].PeriodStart.Before(*drafts[j].PeriodStart) })
	return drafts, nil
}

// subscriptionReferencePoint is the reference point a subscription invoice with this billing reason is computed at.
func subscriptionReferencePoint(reason types.InvoiceBillingReason) types.InvoiceReferencePoint {
	switch reason {
	case types.InvoiceBillingReasonSubscriptionCreate,
		types.InvoiceBillingReasonSubscriptionTrialEnd,
		types.InvoiceBillingReasonSubscriptionTrialStart,
		types.InvoiceBillingReasonSubscriptionUpdate,
		types.InvoiceBillingReasonSubscriptionResume:
		return types.ReferencePointPeriodStart
	case types.InvoiceBillingReasonProration:
		return types.ReferencePointCancel
	default:
		return types.ReferencePointPeriodEnd
	}
}

// zeroTrialStartInvoiceRequest strips instalments and zeroes amounts on trial-start preview invoices.
func zeroTrialStartInvoiceRequest(reason types.InvoiceBillingReason, req *dto.CreateInvoiceRequest) {
	if reason != types.InvoiceBillingReasonSubscriptionTrialStart {
		return
	}
	req.LineItems = lo.Filter(req.LineItems, func(item dto.CreateInvoiceLineItemRequest, _ int) bool {
		return item.BillingInstalmentID == nil
	})
	req.ZeroOutAmounts()
}

// ComputeInvoice computes a draft (or previously-skipped) invoice: computes line items (subscription),
// applies credits/coupons/taxes, or marks SKIPPED if zero-dollar. Re-runnable on draft and skipped invoices.
// Invoice number is NOT assigned here — it is assigned during FinalizeInvoice.
// For one-off/credit invoices, pass the original request to apply coupons/taxes; for subscription invoices, pass nil.
// Always sets LastComputedAt on successful computation.
//
// Expensive computation (e.g. PrepareSubscriptionInvoiceRequest which queries ClickHouse) is performed
// OUTSIDE the row-level lock to avoid lock timeouts. Only DB writes happen under the lock.
func (s *invoiceService) ComputeInvoice(ctx context.Context, invoiceID string, req *dto.InvoiceComputeRequest) (*invoice.Invoice, bool, error) {
	// 1. Read invoice WITHOUT lock to determine type and gather details for computation.
	//    This avoids holding the row lock during expensive ClickHouse queries.
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, false, err
	}

	// Early return for finalized/voided — no lock needed, these are immutable.
	if inv.InvoiceStatus != types.InvoiceStatusDraft && inv.InvoiceStatus != types.InvoiceStatusSkipped {
		return inv, false, nil
	}

	// A paused period bills nothing: its invoice is marked SKIPPED as is and never computed.
	if types.InvoiceBillingReason(inv.BillingReason) == types.InvoiceBillingReasonSubscriptionPaused {
		if inv.InvoiceStatus == types.InvoiceStatusSkipped {
			return inv, true, nil
		}
		markedSkipped := false
		err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
			locked, lockErr := s.InvoiceRepo.GetForUpdate(txCtx, invoiceID)
			if lockErr != nil {
				return lockErr
			}
			inv = locked
			if inv.InvoiceStatus != types.InvoiceStatusDraft {
				return nil
			}
			now := clock.Now()
			inv.LastComputedAt = &now
			inv.InvoiceStatus = types.InvoiceStatusSkipped
			markedSkipped = true
			return s.InvoiceRepo.Update(txCtx, inv)
		})
		if err != nil {
			return nil, false, err
		}
		if markedSkipped {
			recordInvoiceTransition(ctx, inv)
		}
		return inv, true, nil
	}

	// check if the sub is of type inherited and if so, skip computation
	if inv.SubscriptionID != nil {
		sub, err := s.SubRepo.Get(ctx, *inv.SubscriptionID)
		if err != nil {
			return nil, false, err
		}
		if sub.SubscriptionType == types.SubscriptionTypeInherited ||
			sub.SubscriptionType == types.SubscriptionTypeGroupedInvoicing {
			return inv, true, nil
		}
	}

	// 2. Compute the request OUTSIDE the lock (expensive for subscription invoices).
	var applyReq *dto.InvoiceComputeRequest
	var periodLineItems []*subscription.SubscriptionLineItem

	if inv.InvoiceType == types.InvoiceTypeSubscription && inv.SubscriptionID != nil {
		// Subscription: compute line items from billing service
		if inv.PeriodStart == nil || inv.PeriodEnd == nil {
			return nil, false, ierr.NewError("subscription invoice missing period dates").
				WithHint("PeriodStart and PeriodEnd are required for subscription invoices").
				WithReportableDetails(map[string]interface{}{
					"invoice_id": inv.ID,
				}).
				Mark(ierr.ErrValidation)
		}
		sub, err := s.SubRepo.Get(ctx, *inv.SubscriptionID)
		if err != nil {
			return nil, false, err
		}
		refPoint := subscriptionReferencePoint(types.InvoiceBillingReason(inv.BillingReason))
		if req != nil && req.ProrationBehavior != nil {
			sub.ProrationBehavior = *req.ProrationBehavior
		}
		periodLineItems, err = listActiveLineItems(ctx, s.SubscriptionLineItemRepo, sub.ID, *inv.PeriodStart)
		if err != nil {
			return nil, false, err
		}
		billingService := NewBillingService(s.ServiceParams)
		params := &dto.PrepareSubscriptionInvoiceRequestParams{
			Subscription:     sub,
			PeriodStart:      *inv.PeriodStart,
			PeriodEnd:        *inv.PeriodEnd,
			ReferencePoint:   refPoint,
			ExcludeInvoiceID: inv.ID,
			LineItems:        periodLineItems,
		}

		if req != nil {
			if req.OpeningInvoiceAdjustmentAmount != nil {
				params.OpeningInvoiceAdjustmentAmount = req.OpeningInvoiceAdjustmentAmount
			}
		}
		subInvReq, err := billingService.PrepareSubscriptionInvoiceRequest(ctx, params)
		if err != nil {
			return nil, false, err
		}
		// Trial start invoices preview the first period's charges at $0. Amounts are
		// computed normally so line item structure is accurate, then forced to zero.
		// Instalments wait for the first invoice after the trial, so they are dropped.
		zeroTrialStartInvoiceRequest(types.InvoiceBillingReason(inv.BillingReason), subInvReq)
		computeReq := subInvReq.ToComputeRequest()
		applyReq = &computeReq
		applyReq.OpeningInvoiceAdjustmentAmount = params.OpeningInvoiceAdjustmentAmount
	} else if req != nil {
		// One-off or credit: line items and amounts come from the caller's request
		applyReq = req
	}

	// 3. Take the lock — only for DB writes (line items, credits, coupons, taxes, status update).
	var computed bool
	var skipped, wasSkipped bool
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		var lockErr error
		inv, lockErr = s.InvoiceRepo.GetForUpdate(txCtx, invoiceID)
		if lockErr != nil {
			return lockErr
		}

		gatedSession, sessionOwned, lockErr := s.isInvoiceGatedOnCheckout(txCtx, inv, req.SourceID())
		if lockErr != nil {
			return lockErr
		}
		if gatedSession != nil && !sessionOwned {
			return errInvoiceCheckoutGated(invoiceID, "recompute")
		}

		if inv.IsManuallyEdited {
			return ierr.NewError("invoice has manual line-item edits").
				WithHint("manual line-item edits are not supported for computed invoices").
				Mark(ierr.ErrValidation)
		}

		// Re-check status under lock: allow SKIPPED invoices to be re-computed
		// (usage may have accumulated since the invoice was first marked SKIPPED).
		if inv.InvoiceStatus == types.InvoiceStatusSkipped {
			wasSkipped = true
			inv.InvoiceStatus = types.InvoiceStatusDraft
		} else if inv.InvoiceStatus != types.InvoiceStatusDraft {
			// Finalized/voided between our initial read and the lock — nothing to do.
			return nil
		}
		computed = true

		// The math below runs in the denomination; credits applied at expiry must survive recompute.
		inv.RestoreFromDenomination()
		creditsAppliedToDraft := inv.TotalPrepaidCreditsApplied

		// Populate invoice from the computed request (uniform for all invoice types)
		if applyReq != nil {
			reconciledItems, err := s.reconcileLineItems(txCtx, inv, applyReq.LineItems)
			if err != nil {
				return err
			}

			inv.Subtotal = applyReq.Subtotal
			inv.Total = applyReq.Total
			inv.AmountDue = applyReq.AmountDue
			inv.AmountRemaining = inv.AmountDue.Sub(inv.AmountPaid)
			inv.Description = applyReq.Description
			inv.DueDate = applyReq.DueDate
			inv.LineItems = reconciledItems
		}

		isTrialStart := types.InvoiceBillingReason(inv.BillingReason) == types.InvoiceBillingReasonSubscriptionTrialStart
		if inv.InvoiceType == types.InvoiceTypeSubscription && inv.Subtotal.IsZero() && !lo.SomeBy(inv.LineItems, func(item *invoice.InvoiceLineItem) bool {
			return item != nil && !item.Amount.IsZero()
		}) && !isTrialStart && !creditsAppliedToDraft.IsPositive() {
			now := clock.Now()
			inv.LastComputedAt = &now
			inv.InvoiceStatus = types.InvoiceStatusSkipped
			// A closed period with nothing to bill is never finalized, so its paused advance credit is given here.
			if err := s.creditPausedAdvanceCharges(txCtx, inv); err != nil {
				return err
			}
			if err := s.InvoiceRepo.Update(txCtx, inv); err != nil {
				return err
			}
			skipped = true
			return nil
		}

		// Apply coupons/discounts. For one-off and credit invoices, also apply
		// credits and taxes here so a computed draft carries a total. Finalization
		// recalculates the tax again. For subscription invoices, credits and taxes
		// are deferred to the finalization step so wallet debits only happen when
		// the invoice is actually sealed.
		applyTaxes := false
		if applyReq != nil {
			if inv.InvoiceType == types.InvoiceTypeOneOff || inv.InvoiceType == types.InvoiceTypeCredit {
				// One-off / credit: apply coupons + credits now, taxes after the conversion
				if err := s.applyCreditsAndCouponsToInvoice(txCtx, inv, *applyReq); err != nil {
					return err
				}
				applyTaxes = true
			} else {
				// Subscription: coupons only — credits and taxes deferred to finalization
				if err := s.applyCouponsToInvoice(txCtx, inv, *applyReq); err != nil {
					return err
				}
				inv.TotalPrepaidCreditsApplied = creditsAppliedToDraft
				if creditsAppliedToDraft.IsPositive() {
					inv.Total = decimal.Max(inv.Subtotal.Sub(inv.TotalDiscount).Sub(creditsAppliedToDraft), decimal.Zero)
					inv.AmountDue = inv.Total
				}
			}
		}

		// The pipeline above ran in the subscription's currency. Snapshot it as the
		// denomination, then write the fiat columns back from it.
		inv.CaptureCustomCurrencyDenomination()
		inv.ProjectCustomCurrency()

		// Tax runs after the conversion: it writes tax_applied rows that go to external
		// integrations, so they have to be fiat.
		if applyTaxes {
			if err := s.applyTaxesToInvoice(txCtx, inv, *applyReq); err != nil {
				return err
			}
		}

		inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)
		// Negative usage can lower a paid draft below what was already collected.
		if inv.AmountPaid.GreaterThan(inv.AmountDue) {
			inv.PaymentStatus = types.PaymentStatusOverpaid
		}
		for _, item := range inv.LineItems {
			if err := s.InvoiceLineItemRepo.Update(txCtx, item); err != nil {
				return err
			}
		}

		now := clock.Now()
		inv.LastComputedAt = &now

		return s.InvoiceRepo.Update(txCtx, inv)
	})
	if err != nil {
		return nil, skipped, err
	}

	// Period-end computation also runs for zero-value invoices and after rollover has advanced the subscription.
	if computed {
		if err := s.saveCompletedCycleUsageCheckpoints(ctx, inv, periodLineItems); err != nil {
			s.Logger.Error(ctx, "saving usage checkpoints failed; reads use the preceding checkpoint",
				"subscription_id", *inv.SubscriptionID, "invoice_id", inv.ID, "error", err)
		}
	}

	// Notify draft-stage listeners (currently just Tabs sync) that the invoice changed. Skip when
	// nothing actually happened (concurrent finalize/void raced us) or when the invoice landed on
	// SKIPPED — zero-amount invoices are never synced downstream, so there's nothing to notify.
	if computed && !skipped {
		s.publishSystemEvent(ctx, types.WebhookEventInvoiceUpdate, invoiceID)
	}
	if computed && skipped != wasSkipped {
		recordInvoiceTransition(ctx, inv)
	}

	// A skipped renewal owes nothing, so release the new period's held grants now.
	if skipped && types.InvoiceBillingReason(inv.BillingReason) == types.InvoiceBillingReasonSubscriptionCycle {
		if err := s.HandleIncompleteSubscriptionPayment(ctx, inv); err != nil {
			s.Logger.Error(ctx, "failed to release grants for skipped renewal invoice",
				"error", err,
				"invoice_id", inv.ID)
		}
	}

	return inv, skipped, nil
}

// periodItems, when set, are the active line items at inv.PeriodStart.
func (s *invoiceService) saveCompletedCycleUsageCheckpoints(ctx context.Context, inv *invoice.Invoice, periodItems []*subscription.SubscriptionLineItem) error {
	if s.MeterUsageCheckpointRepo == nil || inv == nil || inv.InvoiceType != types.InvoiceTypeSubscription ||
		inv.SubscriptionID == nil || inv.PeriodStart == nil || inv.PeriodEnd == nil ||
		inv.PeriodEnd.After(clock.Now()) || types.InvoiceBillingReason(inv.BillingReason) != types.InvoiceBillingReasonSubscriptionCycle {
		return nil
	}
	sub, err := s.SubRepo.Get(ctx, *inv.SubscriptionID)
	if err != nil {
		return err
	}
	if !usesCheckpoints(sub) {
		return nil
	}
	subscriptionForInvoicePeriod := *sub
	subscriptionForInvoicePeriod.CurrentPeriodStart = *inv.PeriodStart
	items := periodItems
	if len(items) == 0 {
		items, err = listActiveLineItems(ctx, s.SubscriptionLineItemRepo, sub.ID, *inv.PeriodStart)
		if err != nil {
			return err
		}
	}
	subscriptionForInvoicePeriod.LineItems = items
	return NewMeterUsageService(s.ServiceParams).SaveUsageCheckpointsForSubscription(ctx, &subscriptionForInvoicePeriod, *inv.PeriodEnd, lo.ToPtr(inv.ID))
}

// getInvoiceWithLineItems fetches an invoice and populates its LineItems from the dedicated repo.
func (s *invoiceService) getInvoiceWithLineItems(ctx context.Context, id string) (*invoice.Invoice, error) {
	inv, err := s.InvoiceRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	lineItems, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, id)
	if err != nil {
		return nil, err
	}
	inv.LineItems = lineItems
	return inv, nil
}

func (s *invoiceService) GetInvoiceWithoutLineItems(ctx context.Context, id string) (*invoice.Invoice, error) {
	return s.InvoiceRepo.GetWithoutLineItems(ctx, id)
}

func (s *invoiceService) GetInvoice(ctx context.Context, id string) (*dto.InvoiceResponse, error) {
	inv, err := s.getInvoiceWithLineItems(ctx, id)
	if err != nil {
		return nil, err
	}

	for _, lineItem := range inv.LineItems {
		s.Logger.Debug(ctx, "got invoice line item", "id", lineItem.ID, "display_name", lineItem.DisplayName)
	}

	// expand subscription
	subscriptionService := NewSubscriptionService(s.ServiceParams)

	response := dto.NewInvoiceResponse(inv)

	if inv.InvoiceType == types.InvoiceTypeSubscription {
		// An abandoned checkout archives its draft subscription; the invoice is still readable without it.
		subscription, err := subscriptionService.GetSubscription(ctx, *inv.SubscriptionID)
		if err != nil && !ierr.IsNotFound(err) {
			return nil, err
		}
		if subscription != nil {
			response.WithSubscription(subscription)
			if subscription.Customer != nil {
				response.WithCustomer(subscription.Customer)
			}
		}
	}

	// Get customer information if not already set
	if response.Customer == nil {
		customer, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
		if err != nil {
			return nil, err
		}
		response.WithCustomer(&dto.CustomerResponse{Customer: customer})
	}

	// get tax applied records
	taxService := NewTaxService(s.ServiceParams)
	filter := types.NewNoLimitTaxAppliedFilter()
	filter.EntityType = types.TaxRateEntityTypeInvoice
	filter.EntityID = inv.ID
	appliedTaxes, err := taxService.ListTaxApplied(ctx, filter)
	if err != nil {
		return nil, err
	}

	response.WithTaxes(appliedTaxes.Items)

	if err := s.attachInFlightCharges(ctx, []*dto.InvoiceResponse{response}); err != nil {
		return nil, err
	}
	if err := s.attachLinkedWalletTransactions(ctx, []*dto.InvoiceResponse{response}); err != nil {
		return nil, err
	}

	s.formatInvoicesForDisplay(ctx, response)
	return response, nil
}

// attachInFlightCharges marks each invoice with the saved-method debit still waiting on the gateway, if any.
func (s *invoiceService) attachInFlightCharges(ctx context.Context, items []*dto.InvoiceResponse) error {
	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
	filter.DestinationIDs = lo.Map(items, func(r *dto.InvoiceResponse, _ int) string { return r.ID })
	pymnts, err := s.PaymentRepo.List(ctx, filter)
	if err != nil {
		return err
	}

	inFlight := lo.KeyBy(lo.Filter(pymnts, func(p *payment.Payment, _ int) bool { return p.IsChargeInFlight() }),
		func(p *payment.Payment) string { return p.DestinationID })
	for _, r := range items {
		if p, ok := inFlight[r.ID]; ok {
			r.WithInFlightCharge(p)
		}
	}
	return nil
}

// attachLinkedWalletTransactions adds the wallet credit transaction a top-up invoice pays for.
func (s *invoiceService) attachLinkedWalletTransactions(ctx context.Context, items []*dto.InvoiceResponse) error {
	for _, r := range items {
		txID := r.Metadata["wallet_transaction_id"]
		if txID == "" {
			continue
		}
		tx, err := s.WalletRepo.GetTransactionByID(ctx, txID)
		if ierr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		r.LinkedWalletTransactions = []*dto.LinkedWalletTransaction{{
			ID:                tx.ID,
			WalletID:          tx.WalletID,
			CreditAmount:      tx.CreditAmount,
			TransactionStatus: tx.TxStatus,
			TransactionReason: tx.TransactionReason,
		}}
	}
	return nil
}

// getBulkUsageAnalyticsForInvoice fetches analytics for all line items in a single ClickHouse call
// This replaces the previous approach of making N separate calls per line item
func (s *invoiceService) getBulkUsageAnalyticsForInvoice(ctx context.Context, usageBasedLineItems []*dto.InvoiceLineItemResponse, inv *dto.InvoiceResponse) (map[string][]dto.SourceUsageItem, error) {
	// Step 1: Collect all feature IDs and build line item metadata
	featureIDs := make([]string, 0, len(usageBasedLineItems))
	lineItemToFeatureMap := make(map[string]string)                   // lineItemID -> featureID
	lineItemMetadata := make(map[string]*dto.InvoiceLineItemResponse) // lineItemID -> lineItem

	for _, lineItem := range usageBasedLineItems {
		// Skip if essential fields are missing
		if lineItem.PriceID == nil || lineItem.MeterID == nil {
			s.Logger.Info(ctx, "skipping line item with missing price_id or meter_id",
				"line_item_id", lineItem.ID,
				"price_id", lineItem.PriceID,
				"meter_id", lineItem.MeterID)
			continue
		}

		// Get feature ID from meter
		featureFilter := types.NewNoLimitFeatureFilter()
		featureFilter.MeterIDs = []string{*lineItem.MeterID}
		features, err := s.FeatureRepo.List(ctx, featureFilter)
		if err != nil || len(features) == 0 {
			s.Logger.Info(ctx, "no feature found for meter",
				"meter_id", *lineItem.MeterID,
				"line_item_id", lineItem.ID)
			continue
		}

		featureID := features[0].ID
		featureIDs = append(featureIDs, featureID)
		lineItemToFeatureMap[lineItem.ID] = featureID
		lineItemMetadata[lineItem.ID] = lineItem
	}

	if len(featureIDs) == 0 {
		s.Logger.Info(ctx, "no valid feature IDs found for any line items")
		return make(map[string][]dto.SourceUsageItem), nil
	}

	// Step 2: Get customer external ID
	customer, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get customer for usage analytics",
			"customer_id", inv.CustomerID,
			"error", err)
		return nil, err
	}

	// Step 3: Use invoice period for usage calculation
	periodStart := inv.PeriodStart
	periodEnd := inv.PeriodEnd

	if periodStart == nil || periodEnd == nil {
		s.Logger.Info(ctx, "missing period information in invoice",
			"invoice_id", inv.ID,
			"period_start", periodStart,
			"period_end", periodEnd)
		return make(map[string][]dto.SourceUsageItem), nil
	}

	// Step 4: Make SINGLE analytics request for ALL feature IDs, grouped by source AND feature_id
	analyticsReq := &dto.GetUsageAnalyticsRequest{
		ExternalCustomerID: customer.ExternalID,
		FeatureIDs:         featureIDs, // All feature IDs at once!
		StartTime:          *periodStart,
		EndTime:            *periodEnd,
		GroupBy:            []string{"source", "feature_id"}, // Group by BOTH source and feature_id
	}

	s.Logger.Info(ctx, "making bulk analytics request",
		"invoice_id", inv.ID,
		"feature_ids_count", len(featureIDs),
		"customer_id", customer.ExternalID)

	meterUsageService := NewMeterUsageService(s.ServiceParams)
	analyticsResponse, err := meterUsageService.GetDetailedUsageAnalytics(ctx, analyticsReq)
	if err != nil {
		s.Logger.Error(ctx, "failed to get bulk usage analytics",
			"invoice_id", inv.ID,
			"error", err)
		return nil, err
	}

	s.Logger.Info(ctx, "retrieved bulk usage analytics",
		"invoice_id", inv.ID,
		"analytics_items_count", len(analyticsResponse.Items))

	// Step 5: Map results back to line items and calculate costs
	return s.mapBulkAnalyticsToLineItems(ctx, analyticsResponse, lineItemToFeatureMap, lineItemMetadata)
}

// mapBulkAnalyticsToLineItems maps the bulk analytics response back to individual line items
// and calculates proportional costs for each source within each line item
func (s *invoiceService) mapBulkAnalyticsToLineItems(ctx context.Context, analyticsResponse *dto.GetUsageAnalyticsResponse, lineItemToFeatureMap map[string]string, lineItemMetadata map[string]*dto.InvoiceLineItemResponse) (map[string][]dto.SourceUsageItem, error) {
	usageAnalyticsResponse := make(map[string][]dto.SourceUsageItem)

	// Step 1: Group analytics by feature_id and source
	featureAnalyticsMap := make(map[string]map[string]dto.UsageAnalyticItem) // featureID -> source -> analytics

	for _, analyticsItem := range analyticsResponse.Items {
		if featureAnalyticsMap[analyticsItem.FeatureID] == nil {
			featureAnalyticsMap[analyticsItem.FeatureID] = make(map[string]dto.UsageAnalyticItem)
		}
		featureAnalyticsMap[analyticsItem.FeatureID][analyticsItem.Source] = analyticsItem
	}

	// Step 2: Process each line item
	for lineItemID, featureID := range lineItemToFeatureMap {
		lineItem := lineItemMetadata[lineItemID]
		sourceAnalytics, exists := featureAnalyticsMap[featureID]

		if !exists || len(sourceAnalytics) == 0 {
			// No usage data for this line item
			s.Logger.Debug(ctx, "no usage analytics found for line item",
				"line_item_id", lineItemID,
				"feature_id", featureID)
			usageAnalyticsResponse[lineItemID] = []dto.SourceUsageItem{}
			continue
		}

		// Step 3: Calculate total usage for this line item across all sources
		totalUsageForLineItem := decimal.Zero
		for _, analyticsItem := range sourceAnalytics {
			totalUsageForLineItem = totalUsageForLineItem.Add(analyticsItem.TotalUsage)
		}

		// Step 4: Calculate proportional costs for each source
		lineItemUsageAnalytics := make([]dto.SourceUsageItem, 0, len(sourceAnalytics))
		totalLineItemCost := lineItem.Amount

		for source, analyticsItem := range sourceAnalytics {
			// Calculate proportional cost based on usage
			var cost string
			if !totalLineItemCost.IsZero() && !totalUsageForLineItem.IsZero() {
				proportionalCost := analyticsItem.TotalUsage.Div(totalUsageForLineItem).Mul(totalLineItemCost)
				cost = proportionalCost.StringFixed(2)
			} else {
				cost = "0"
			}

			// Calculate percentage
			var percentage string
			if !totalUsageForLineItem.IsZero() {
				pct := analyticsItem.TotalUsage.Div(totalUsageForLineItem).Mul(decimal.NewFromInt(100))
				percentage = pct.StringFixed(2)
			} else {
				percentage = "0"
			}

			// Create usage analytics item
			usageItem := dto.SourceUsageItem{
				Source: source,
				Cost:   cost,
			}

			// Add optional fields
			if !analyticsItem.TotalUsage.IsZero() {
				usageStr := analyticsItem.TotalUsage.StringFixed(2)
				usageItem.Usage = &usageStr
			}

			if percentage != "0" {
				usageItem.Percentage = &percentage
			}

			if analyticsItem.EventCount > 0 {
				if analyticsItem.EventCount > math.MaxInt {
					return nil, ierr.NewError("event count exceeds int range").
						WithHint("Event count exceeds supported range").
						WithReportableDetails(map[string]any{"event_count": analyticsItem.EventCount}).
						Mark(ierr.ErrValidation)
				}
				eventCount := int(analyticsItem.EventCount) // #nosec G115 -- bounded above before cast
				usageItem.EventCount = &eventCount
			}

			lineItemUsageAnalytics = append(lineItemUsageAnalytics, usageItem)
		}

		usageAnalyticsResponse[lineItemID] = lineItemUsageAnalytics

		s.Logger.Debug(ctx, "mapped usage analytics for line item",
			"line_item_id", lineItemID,
			"feature_id", featureID,
			"sources_count", len(lineItemUsageAnalytics),
			"total_usage", totalUsageForLineItem.StringFixed(2))
	}

	return usageAnalyticsResponse, nil
}

func (s *invoiceService) CalculatePriceBreakdown(ctx context.Context, inv *dto.InvoiceResponse) (map[string][]dto.SourceUsageItem, error) {
	s.Logger.Info(ctx, "calculating price breakdown for invoice",
		"invoice_id", inv.ID,
		"period_start", inv.PeriodStart,
		"period_end", inv.PeriodEnd,
		"line_items_count", len(inv.LineItems))

	// Step 1: Get the line items which are metered (usage-based)
	usageBasedLineItems := make([]*dto.InvoiceLineItemResponse, 0)
	for _, lineItem := range inv.LineItems {
		if lineItem.PriceType != nil && *lineItem.PriceType == string(types.PRICE_TYPE_USAGE) {
			usageBasedLineItems = append(usageBasedLineItems, lineItem)
		}
	}

	s.Logger.Info(ctx, "found usage-based line items",
		"total_line_items", len(inv.LineItems),
		"usage_based_line_items", len(usageBasedLineItems))

	if len(usageBasedLineItems) == 0 {
		// No usage-based line items, return empty analytics
		return make(map[string][]dto.SourceUsageItem), nil
	}

	// OPTIMIZED: Use single ClickHouse call to get all analytics data grouped by source and feature_id
	return s.getBulkUsageAnalyticsForInvoice(ctx, usageBasedLineItems, inv)
}

func (s *invoiceService) ListInvoices(ctx context.Context, filter *types.InvoiceFilter) (*dto.ListInvoicesResponse, error) {
	if filter.GetLimit() == 0 {
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}
	if filter.ExternalCustomerID != "" {
		customer, err := s.CustomerRepo.GetByLookupKey(ctx, filter.ExternalCustomerID)
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("failed to get customer by external customer id").
				Mark(ierr.ErrNotFound)
		}
		filter.CustomerID = customer.ID
	}

	if err := NewBillingEntityService(s.ServiceParams).ValidateFilter(ctx, filter.BillingEntityID); err != nil {
		return nil, err
	}

	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	count, err := s.InvoiceRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Skip the whole expansion block when the page is empty. Everything below
	// iterates over invoices; nothing to do if there aren't any.
	if len(invoices) == 0 {
		return &dto.ListInvoicesResponse{
			Items: []*dto.InvoiceResponse{},
			Pagination: types.PaginationResponse{
				Total:  count,
				Limit:  filter.GetLimit(),
				Offset: filter.GetOffset(),
			},
		}, nil
	}

	customerMap := make(map[string]*customer.Customer)
	items := make([]*dto.InvoiceResponse, len(invoices))
	for i, inv := range invoices {
		items[i] = dto.NewInvoiceResponse(inv)
		customerMap[inv.CustomerID] = nil
	}

	// Fetch customers for expansion. Drop empty IDs and skip when none remain —
	// the customer repo treats an empty `CustomerIDs` slice as "no filter" and,
	// combined with NewNoLimitCustomerFilter, would load every customer in the
	// tenant/env. On customers with zero invoices this used to stream millions
	// of rows per wallet balance compute (`include_real_time_balance=true`).
	validCustomerIDs := lo.Compact(lo.Keys(customerMap))
	if len(validCustomerIDs) > 0 {
		customerFilter := types.NewNoLimitCustomerFilter()
		customerFilter.CustomerIDs = validCustomerIDs
		customers, err := s.CustomerRepo.List(ctx, customerFilter)
		if err != nil {
			return nil, err
		}

		for _, cust := range customers {
			customerMap[cust.ID] = cust
		}

		// Get customer information for each invoice
		for _, inv := range items {
			customer, ok := customerMap[inv.CustomerID]
			if !ok || customer == nil {
				continue
			}
			inv.WithCustomer(&dto.CustomerResponse{Customer: customer})
		}
	}

	// Taxes for the whole page in one query, so a listed invoice carries the same tax_summary
	// as the detail endpoint. Empty EntityIDs means "no filter" to the repo, hence the guard.
	invoiceIDs := lo.Compact(lo.Map(items, func(inv *dto.InvoiceResponse, _ int) string { return inv.ID }))
	if len(invoiceIDs) > 0 {
		taxService := NewTaxService(s.ServiceParams)
		taxFilter := types.NewNoLimitTaxAppliedFilter()
		taxFilter.EntityType = types.TaxRateEntityTypeInvoice
		taxFilter.EntityIDs = invoiceIDs
		appliedTaxes, err := taxService.ListTaxApplied(ctx, taxFilter)
		if err != nil {
			return nil, err
		}

		taxesByInvoice := lo.GroupBy(appliedTaxes.Items, func(tax *dto.TaxAppliedResponse) string { return tax.EntityID })
		for _, inv := range items {
			inv.WithTaxes(taxesByInvoice[inv.ID])
		}
	}

	if err := s.attachInFlightCharges(ctx, items); err != nil {
		return nil, err
	}
	if err := s.attachLinkedWalletTransactions(ctx, items); err != nil {
		return nil, err
	}

	s.formatInvoicesForDisplay(ctx, items...)
	return &dto.ListInvoicesResponse{
		Items: items,
		Pagination: types.PaginationResponse{
			Total:  count,
			Limit:  filter.GetLimit(),
			Offset: filter.GetOffset(),
		},
	}, nil
}

func (s *invoiceService) FinalizeInvoice(ctx context.Context, id string, req dto.FinalizeInvoiceRequest) error {
	inv, err := s.InvoiceRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	if err := s.refreshStaleDraft(ctx, inv, req.InvoiceStateChangeSource); err != nil {
		return err
	}

	if err := s.performFinalizeInvoiceActions(ctx, inv, req.SourceID()); err != nil {
		return err
	}

	// The invoice is already sealed, so a failed read is logged and filing proceeds as before.
	cust, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "customer could not be read before filing tax",
			"error", err,
			"invoice_id", inv.ID,
			"customer_id", inv.CustomerID)
	}

	// An exempt customer is never taxed, so there is nothing to file.
	if cust == nil || cust.TaxTreatment != types.TaxTreatmentExempt {
		taxService := NewTaxService(s.ServiceParams)

		// Tax is filed only once the invoice is sealed, so this runs after finalization rather
		// than inside it. A failure to file is logged there and never fails the finalize.
		taxService.CommitTaxToProvider(ctx, inv)
	}

	return nil
}

// issueSubscriptionInvoice caps the issue date at finalization; a subscription invoice is dated on its billing
// boundary and its due date counts from it. Manually edited copies keep their dates.
func issueSubscriptionInvoice(ctx context.Context, params ServiceParams, inv *invoice.Invoice, finalizedAt time.Time) error {
	if inv.IssueDate != nil && inv.IssueDate.After(finalizedAt) {
		inv.IssueDate = &finalizedAt
	}
	if inv.InvoiceType != types.InvoiceTypeSubscription || inv.SubscriptionID == nil || inv.IsManuallyEdited {
		return nil
	}
	issueDate := lo.FromPtrOr(lo.CoalesceOrEmpty(invoice.IssueDateFor(types.InvoiceBillingReason(inv.BillingReason), inv.PeriodStart, inv.PeriodEnd), inv.IssueDate), finalizedAt)
	dueFrom := issueDate
	if issueDate.After(finalizedAt) {
		// An early cycle invoice is issued when finalized, but stays due as its renewal at period end is.
		isEarlyCycleDue := false
		if inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCycle) {
			subscriptionService := NewSubscriptionService(params)
			var err error
			isEarlyCycleDue, err = subscriptionService.IsEarlyCycleDue(ctx, *inv.SubscriptionID)
			if err != nil {
				return err
			}
		}
		issueDate = finalizedAt
		if !isEarlyCycleDue {
			dueFrom = finalizedAt
		}
	}

	sub, err := params.SubRepo.Get(ctx, *inv.SubscriptionID)
	if err != nil {
		return err
	}
	settingsSvc := NewSettingsService(params).(*settingsService)
	invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to get invoice configuration").Mark(ierr.ErrValidation)
	}
	inv.IssueDate = &issueDate
	inv.DueDate = lo.ToPtr(subscriptionInvoiceDueDate(sub, invoiceConfig, dueFrom))
	return nil
}

func (s *invoiceService) performFinalizeInvoiceActions(ctx context.Context, inv *invoice.Invoice, callerSessionID string) error {
	if inv.InvoiceStatus == types.InvoiceStatusSkipped {
		// No-op: skipped invoices are not finalized
		return nil
	}
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return ierr.NewError("invoice is not in draft status").WithHint("invoice must be in draft status to be finalized").Mark(ierr.ErrValidation)
	}

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		txCtx = activity.WithAction(txCtx, inv.ID, activity.InvoiceFinalized)
		// Lock invoice to prevent concurrent finalization
		lockedInv, err := s.InvoiceRepo.GetForUpdate(txCtx, inv.ID)
		if err != nil {
			return err
		}

		gatedSession, sessionOwned, err := s.isInvoiceGatedOnCheckout(txCtx, lockedInv, callerSessionID)
		if err != nil {
			return err
		}
		if gatedSession != nil && !sessionOwned {
			return errInvoiceCheckoutGated(inv.ID, "finalize")
		}

		// Taken after the invoice row lock and before the gate read, so a
		// deletion guard reading the other way round cannot pass at the same time.
		if err := s.lockInvoiceCustomersForEventDeletion(txCtx, lockedInv); err != nil {
			return err
		}
		gatedDeletion, err := s.isInvoiceGatedOnEventDeletion(txCtx, lockedInv)
		if err != nil {
			return err
		}
		if gatedDeletion != nil {
			return errInvoiceEventDeletionGated(inv.ID, gatedDeletion.RequestID)
		}

		// Re-check status after acquiring lock
		if lockedInv.InvoiceStatus != types.InvoiceStatusDraft {
			return ierr.NewError("invoice is not in draft status").WithHint("invoice was finalized concurrently").Mark(ierr.ErrValidation)
		}

		// Freeze the rate first so every fiat column below uses the sealed rate.
		if cc := lockedInv.CustomCurrency; cc != nil {
			settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
			ccCfg, err := GetSetting[types.CustomCurrencyConfig](settingsSvc, txCtx, types.SettingKeyCustomCurrencyConfig)
			if err != nil {
				return err
			}
			rate := ccCfg.RateFor(cc.Code, lockedInv.Currency)
			// No rate means no correct fiat amount; refuse rather than seal a wrong one.
			if !rate.IsPositive() {
				return ierr.NewErrorf("no conversion factor from %s to %s", cc.Code, lockedInv.Currency).
					WithHintf("custom_currency_config must define a %s to %s conversion factor", cc.Code, lockedInv.Currency).
					Mark(ierr.ErrValidation)
			}
			cc.Rate = rate
		}

		// ====================================================================
		// Apply prepaid credits and taxes for subscription invoices.
		// One-off and credit invoices already have credits and taxes applied
		// during ComputeInvoice, so we skip them here.
		// For subscription invoices, credits and taxes are deferred to this
		// step so wallet debits only happen when the invoice is sealed. Drafts
		// converted at checkout are skipped; their paid amount is final.
		// ====================================================================

		taxSubscriptionInvoice := false
		if lockedInv.InvoiceType == types.InvoiceTypeSubscription && lockedInv.FxConversion == nil {
			// Load line items — ApplyCreditsToInvoice needs them
			lineItems, err := s.InvoiceLineItemRepo.ListByInvoiceID(txCtx, lockedInv.ID)
			if err != nil {
				return err
			}
			lockedInv.LineItems = lineItems

			// Everything below operates in the custom currency; capture and project at
			// the end convert it exactly once, at the rate frozen above.
			lockedInv.RestoreFromDenomination()

			if len(lockedInv.LineItems) > 0 {
				// Apply credits — this debits wallets and updates line items
				// Writes the applied total into whichever denomination it debited.
				creditAdjustmentService := NewCreditAdjustmentService(s.ServiceParams)
				if _, err := creditAdjustmentService.ApplyCreditsToInvoice(txCtx, lockedInv); err != nil {
					return err
				}

				// Recalculate total with credits applied
				newTotal := lockedInv.Subtotal.Sub(lockedInv.TotalDiscount).Sub(lockedInv.TotalPrepaidCreditsApplied)
				lockedInv.Total = decimal.Max(newTotal, decimal.Zero)
				lockedInv.AmountDue = lockedInv.Total

				// Back to fiat: one conversion, at the frozen rate.
				lockedInv.CaptureCustomCurrencyDenomination()
				lockedInv.ProjectCustomCurrency()
				lockedInv.AmountRemaining = decimal.Max(lockedInv.AmountDue.Sub(lockedInv.AmountPaid), decimal.Zero)
				for _, item := range lockedInv.LineItems {
					if err := s.InvoiceLineItemRepo.Update(txCtx, item); err != nil {
						return err
					}
				}

				// Persist credit-adjusted totals before tax recalculation
				if err := s.InvoiceRepo.Update(txCtx, lockedInv); err != nil {
					return err
				}
				taxSubscriptionInvoice = true
			}
		}

		// ====================================================================
		// Convert to the billing currency and re-tax. A missing rate leaves the
		// invoice DRAFT.
		// ====================================================================
		if err := s.convertToBillingCurrency(txCtx, lockedInv); err != nil {
			return err
		}

		// A converted invoice was already taxed in the billing currency above; tax the rest here.
		if taxSubscriptionInvoice && lockedInv.FxConversion == nil {
			if _, err := s.RecalculateTaxesOnInvoice(txCtx, lockedInv); err != nil {
				return err
			}
			// Tax was produced in fiat, so it is divided back into the denomination.
			lockedInv.MirrorTaxIntoDenomination()
		}

		// ====================================================================
		// Finalize the invoice
		// ====================================================================

		// Assign invoice number if not already assigned (idempotent)
		if lockedInv.InvoiceNumber == nil || *lockedInv.InvoiceNumber == "" {
			settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
			invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, txCtx, types.SettingKeyInvoiceConfig)
			if err != nil {
				return ierr.WithError(err).WithHint("Failed to get invoice configuration").Mark(ierr.ErrValidation)
			}
			prefix, err := s.numberPrefixFor(txCtx, lockedInv, &invoiceConfig)
			if err != nil {
				return err
			}
			invoiceNumber, err := s.InvoiceRepo.GetNextInvoiceNumber(txCtx, &invoiceConfig, prefix)
			if err != nil {
				return err
			}
			lockedInv.InvoiceNumber = &invoiceNumber
		}

		if err := s.freezeBillingEntity(txCtx, lockedInv); err != nil {
			return err
		}

		// Trial-start invoices are always $0 but must NOT be auto-succeeded here.
		// attemptPaymentForSubscriptionInvoice will set the correct status based on
		// collection method: SUCCEEDED for charge_automatically, PENDING for send_invoice.
		isTrialStart := types.InvoiceBillingReason(lockedInv.BillingReason) == types.InvoiceBillingReasonSubscriptionTrialStart
		if lockedInv.Total.IsZero() && !isTrialStart && !lockedInv.AmountPaid.GreaterThan(lockedInv.AmountDue) {
			lockedInv.PaymentStatus = types.PaymentStatusSucceeded
		}

		// Handle auto_complete_purchased_credit_transaction: if the wallet service
		// flagged this invoice as auto-completed via metadata, mark it as paid.
		if lockedInv.Metadata != nil && lockedInv.Metadata["auto_completed"] == "true" {
			lockedInv.PaymentStatus = types.PaymentStatusSucceeded
			lockedInv.AmountPaid = lockedInv.AmountDue
			lockedInv.AmountRemaining = decimal.Zero
		}

		now := clock.Now()
		lockedInv.InvoiceStatus = types.InvoiceStatusFinalized
		lockedInv.FinalizedAt = &now
		if err := issueSubscriptionInvoice(txCtx, s.ServiceParams, lockedInv, now); err != nil {
			return err
		}
		// An instalment cancelled or claimed since the draft was refreshed fails the finalize, so it is never billed twice.
		unclaimed, err := s.claimInstalments(txCtx, lockedInv)
		if err != nil {
			return err
		}
		if len(unclaimed) > 0 {
			return staleDraftError(lockedInv.ID, unclaimed, "Recompute the invoice and finalize again")
		}
		if err := s.creditPausedAdvanceCharges(txCtx, lockedInv); err != nil {
			return err
		}

		if err := s.InvoiceRepo.Update(txCtx, lockedInv); err != nil {
			return err
		}
		if err := NewHostedInvoiceTokenService(s.ServiceParams).Issue(txCtx, lockedInv); err != nil {
			return err
		}

		// Update the caller's reference so downstream code sees the finalized state
		*inv = *lockedInv
		return nil
	})
	if err != nil {
		return err
	}
	recordInvoiceTransition(ctx, inv)

	notifyInvoiceFinalized(ctx, s.ServiceParams, inv.ID)

	if inv.PaymentStatus == types.PaymentStatusSucceeded {
		if err := s.HandleIncompleteSubscriptionPayment(ctx, inv); err != nil {
			s.Logger.Error(ctx, "failed to handle subscription invoice payment",
				"invoice_id", inv.ID,
				"error", err)
		}
	}

	return nil
}

func (s *invoiceService) getInvoiceConfig(ctx context.Context) (types.InvoiceConfig, error) {
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	config, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	if err != nil {
		return config, ierr.WithError(err).WithHint("failed to load invoice config").Mark(ierr.ErrDatabase)
	}
	return config, nil
}

// IsAutoProcessingEnabled reports whether period-end drafts start ProcessInvoiceWorkflow.
func (s *invoiceService) IsAutoProcessingEnabled(ctx context.Context) (bool, error) {
	config, err := s.getInvoiceConfig(ctx)
	return config.AutoProcess, err
}

// IsFinalizationDue checks whether a draft invoice's finalization delay has elapsed.
// Returns true if the invoice should be finalized now (delay elapsed or no delay configured).
// Returns false if the invoice is not a draft, auto finalization is off, or the delay has not yet elapsed.
func (s *invoiceService) IsFinalizationDue(ctx context.Context, invoiceID string) (bool, error) {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return false, err
	}
	return s.IsInvoiceFinalizationDue(ctx, inv)
}

// IsInvoiceFinalizationDue is IsFinalizationDue for an already-loaded invoice,
// so scans over many drafts skip the per-invoice reload.
func (s *invoiceService) IsInvoiceFinalizationDue(ctx context.Context, inv *invoice.Invoice) (bool, error) {
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return false, nil
	}

	// Only finalize invoices that have been computed (LastComputedAt set by ComputeInvoice)
	if inv.LastComputedAt == nil {
		return false, nil
	}

	// Opening invoices stay draft until payment (checkout) or ProcessDraftInvoice.
	if inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCreate) {
		return false, nil
	}

	// A cycle invoice computed before its period end waits for the period to close, unless it is billed early.
	earlyCycle := false
	if inv.LastComputedAt != nil && inv.PeriodEnd != nil && inv.LastComputedAt.Before(*inv.PeriodEnd) && inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCycle) {
		if inv.SubscriptionID == nil {
			return false, nil
		}
		subscriptionService := NewSubscriptionService(s.ServiceParams)
		isEarlyCycleDue, err := subscriptionService.IsEarlyCycleDue(ctx, *inv.SubscriptionID)
		if err != nil || !isEarlyCycleDue {
			return false, err
		}
		earlyCycle = true
	}

	// Fail-closed: if we can't load config, don't finalize — the cron will retry next cycle
	invoiceConfig, err := s.getInvoiceConfig(ctx)
	if err != nil {
		return false, err
	}

	// Without auto finalization the draft waits for the user to finalize it manually.
	if !invoiceConfig.AutoFinalize {
		return false, nil
	}

	// Cheap check before the gate queries.
	// An early cycle invoice is finalized when it is created, so the customer pays before the next period.
	if invoiceConfig.FinalizationDelaySeconds > 0 && !earlyCycle {
		// Cycle delay counts from period close.
		anchor := *inv.LastComputedAt
		if inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCycle) && inv.PeriodEnd != nil {
			anchor = lo.Latest(inv.CreatedAt, *inv.PeriodEnd)
		}
		dueAt := anchor.Add(time.Duration(invoiceConfig.FinalizationDelaySeconds) * time.Second)
		if !clock.Now().After(dueAt) {
			return false, nil
		}
	}

	// A draft under an open checkout is the customer's to pay, not the cron's to finalize.
	// Completion finalizes it; expiry voids it.
	gatedSession, _, err := s.isInvoiceGatedOnCheckout(ctx, inv, "")
	if err != nil {
		return false, err
	}
	if gatedSession != nil {
		return false, nil
	}

	// A draft whose period is being deleted is not the cron's to finalize. This is
	// the cheap pre-filter: the authoritative gate is inside
	// performFinalizeInvoiceActions, under the invoice row lock.
	gatedDeletion, err := s.isInvoiceGatedOnEventDeletion(ctx, inv)
	if err != nil {
		return false, err
	}
	if gatedDeletion != nil {
		s.Logger.Info(ctx, "skipping finalization while an event deletion is in progress",
			"invoice_id", inv.ID,
			"request_id", gatedDeletion.RequestID,
		)
		return false, nil
	}

	if inv.InvoiceType == types.InvoiceTypeSubscription && inv.PeriodStart != nil && inv.PeriodEnd != nil {
		pending, err := NewWalletService(s.ServiceParams).HasPendingExpiringCredit(ctx, inv.CustomerID, inv.DenominationCurrency(), *inv.PeriodStart, *inv.PeriodEnd)
		if err != nil {
			return false, err
		}
		if pending {
			return false, nil
		}
	}

	return true, nil
}

// ListFinalizationCandidates pages computed drafts across all tenants by id for the finalization cron.
func (s *invoiceService) ListFinalizationCandidates(ctx context.Context, afterID string, limit int) ([]*invoice.Invoice, error) {
	return s.InvoiceRepo.ListFinalizationCandidates(ctx, afterID, limit)
}

// ListSubscriptionsDueForDailyDraftCompute skips invalid tenant environments.
func (s *invoiceService) ListSubscriptionsDueForDailyDraftCompute(
	ctx context.Context,
) ([]*subscription.Subscription, error) {
	tenantEnvConfigs, err := s.SettingsRepo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeyDraftInvoiceRecomputeConfig)
	if err != nil {
		return nil, err
	}

	const batchSize = 1000
	var due []*subscription.Subscription

	for _, tenantEnvConfig := range tenantEnvConfigs {
		cfg, err := utils.ToStruct[types.DraftInvoiceRecomputeConfig](tenantEnvConfig.Config)
		if err != nil {
			s.Logger.Info(ctx, "skipping tenant with malformed draft_invoice_recompute_config",
				"tenant_id", tenantEnvConfig.TenantID,
				"environment_id", tenantEnvConfig.EnvironmentID,
				"error", err)
			continue
		}
		if !cfg.Enabled {
			continue
		}

		tenantCtx := types.SetTenantID(ctx, tenantEnvConfig.TenantID)
		tenantCtx = types.SetEnvironmentID(tenantCtx, tenantEnvConfig.EnvironmentID)

		offset := 0
		for {
			filter := types.NewSubscriptionFilter()
			filter.Limit = lo.ToPtr(batchSize)
			filter.Offset = lo.ToPtr(offset)
			filter.Status = lo.ToPtr(types.StatusPublished)
			filter.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusActive}
			subs, err := s.SubRepo.List(tenantCtx, filter)
			if err != nil {
				s.Logger.Error(ctx, "failed to list subscriptions for daily draft-and-compute",
					"tenant_id", tenantEnvConfig.TenantID,
					"environment_id", tenantEnvConfig.EnvironmentID,
					"error", err)
				break
			}
			if len(subs) == 0 {
				break
			}

			due = append(due, lo.Filter(subs, func(sub *subscription.Subscription, _ int) bool {
				return !sub.CurrentPeriodStart.IsZero() && !sub.CurrentPeriodEnd.IsZero()
			})...)

			if len(subs) < batchSize {
				break
			}
			offset += batchSize
		}
	}

	return due, nil
}

// updateMetadata merges the request metadata with the existing invoice metadata.
// This function performs a selective update where:
// - Existing metadata keys not mentioned in the request are preserved
// - Keys present in both existing and request metadata are updated with request values
// - New keys from the request are added to the metadata
// - If the invoice has no existing metadata, a new metadata map is created
func (s *invoiceService) updateMetadata(inv *invoice.Invoice, req dto.InvoiceVoidRequest) error {

	// Start with existing metadata
	metadata := inv.Metadata
	if metadata == nil {
		metadata = make(types.Metadata)
	}

	// Merge request metadata into existing metadata
	// Request values will override existing values
	for key, value := range req.Metadata {
		metadata[key] = value
	}

	inv.Metadata = metadata
	return nil
}

// validateInvoiceVoidable checks the invoice and payment statuses that allow voiding.
// It runs both before the transaction and again on the row-locked invoice inside it.
func validateInvoiceVoidable(inv *invoice.Invoice) error {
	allowedInvoiceStatuses := []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusSkipped,
	}
	if !lo.Contains(allowedInvoiceStatuses, inv.InvoiceStatus) {
		return ierr.NewError("invoice status is not allowed").
			WithHintf("invoice status - %s is not allowed", inv.InvoiceStatus).
			WithReportableDetails(map[string]any{
				"allowed_statuses": allowedInvoiceStatuses,
			}).
			Mark(ierr.ErrValidation)
	}

	allowedPaymentStatuses := []types.PaymentStatus{
		types.PaymentStatusPending,
		types.PaymentStatusFailed,
		types.PaymentStatusSucceeded,
		types.PaymentStatusPartiallyRefunded,
		types.PaymentStatusOverpaid,
	}
	if !lo.Contains(allowedPaymentStatuses, inv.PaymentStatus) {
		return ierr.NewError("invoice payment status is not allowed").
			WithHintf("invoice payment status - %s is not allowed", inv.PaymentStatus).
			WithReportableDetails(map[string]any{
				"allowed_statuses": allowedPaymentStatuses,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

func (s *invoiceService) VoidInvoice(ctx context.Context, id string, req dto.InvoiceVoidRequest) (*invoice.Invoice, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var inv *invoice.Invoice
	err := s.DB.WithTx(ctx, func(tx context.Context) error {
		tx = activity.WithAction(tx, id, activity.InvoiceVoided)
		// Re-read under a row lock so a concurrent refund cannot make RefundedAmount
		// stale between the pre-check and the refund calculation below.
		var err error
		inv, err = s.InvoiceRepo.GetForUpdate(tx, id)
		if err != nil {
			return err
		}

		gatedSession, ownedByCaller, err := s.isInvoiceGatedOnCheckout(tx, inv, req.SourceID())
		if err != nil {
			return err
		}
		if gatedSession != nil && !ownedByCaller {
			return errInvoiceCheckoutGated(id, "void")
		}

		inFlight, err := payments.ChargeInFlight(tx, s.PaymentRepo, id, "")
		if err != nil {
			return err
		}
		if inFlight {
			return payments.ErrChargeInFlight(id)
		}

		if err := validateInvoiceVoidable(inv); err != nil {
			return err
		}

		now := clock.Now()
		inv.InvoiceStatus = types.InvoiceStatusVoided
		inv.VoidedAt = &now
		if req.Metadata != nil {
			if err := s.updateMetadata(inv, req); err != nil {
				return err
			}
		}

		// Refund only the remaining customer value that has not already been returned.
		// RefundedAmount tracks prior refunds (e.g. refund credit notes), so voiding must
		// not credit more than the total value provided for the invoice.
		fundedAmount := inv.AmountPaid.Add(inv.TotalPrepaidCreditsApplied)
		refundAmount := fundedAmount.Sub(inv.RefundedAmount)
		if refundAmount.IsNegative() {
			refundAmount = decimal.Zero
		}
		if refundAmount.IsPositive() {
			refundService := NewRefundService(s.ServiceParams)

			refunds, err := refundService.PrepareRefundsForVoidedInvoice(tx, inv, refundAmount)
			if err != nil {
				return err
			}

			// A void never refunds to a gateway, so these rows settle to the wallet with no
			// external I/O and can be dispatched inside this transaction.
			for _, row := range refunds {
				if err := refundService.Dispatch(tx, row.ID); err != nil {
					return err
				}
			}

			inv.RefundedAmount = inv.RefundedAmount.Add(refundAmount)
		}

		// Once voided, any invoice whose funded value has been fully returned is
		// terminally REFUNDED — including the case where prior refunds already
		// covered it and this void issued no additional credit.
		if fundedAmount.IsPositive() && inv.RefundedAmount.GreaterThanOrEqual(fundedAmount) {
			tx = activity.WithAction(tx, id, activity.InvoiceRefunded)
			inv.PaymentStatus = types.PaymentStatusRefunded
		}

		if err := s.rescheduleInstalments(tx, inv.ID); err != nil {
			return err
		}
		return s.InvoiceRepo.Update(tx, inv)
	})
	if err != nil {
		return nil, err
	}
	recordInvoiceTransition(ctx, inv)

	NewPaymentService(s.ServiceParams).VoidOpenPaymentLinks(ctx, inv.ID, linkVoidReasonInvoiceVoided)
	providerCtx := types.WithoutDBTransaction(ctx)
	voidOnProviders := func() { s.voidInvoiceOnProviders(providerCtx, inv.ID) }
	if !types.RegisterPostCommit(ctx, voidOnProviders) {
		voidOnProviders()
	}

	// A voided invoice will never be paid, so a purchased-credit transaction still
	// waiting on it must not stay pending: it blocks the wallet's auto-topup guard
	// indefinitely and is unrecoverable without a manual DB edit.
	if inv.Metadata != nil {
		if walletTransactionID, ok := inv.Metadata["wallet_transaction_id"]; ok && walletTransactionID != "" {
			walletService := NewWalletService(s.ServiceParams)
			failErr := walletService.FailPurchasedCreditTransaction(ctx, walletTransactionID,
				fmt.Sprintf("invoice %s voided", inv.ID))
			switch {
			case failErr == nil:
			case ierr.IsInvalidOperation(failErr):
				// Already settled — a paid invoice being voided is refunded, not un-credited.
				s.Logger.Info(ctx, "purchased credit transaction not pending on void, left unchanged",
					"invoice_id", inv.ID,
					"wallet_transaction_id", walletTransactionID,
				)
			default:
				s.Logger.Error(ctx, "failed to fail purchased credit transaction on void",
					"error", failErr,
					"invoice_id", inv.ID,
					"wallet_transaction_id", walletTransactionID,
				)
			}
		}
	}

	// A void says the supply never happened, so the whole filing is undone rather than any
	// part of it. Outside the void transaction, and a failure is logged rather than failing the
	// void: the invoice is already void by now, so an unreversed tax is an operator's to chase.
	taxService := NewTaxService(s.ServiceParams)
	if err := taxService.ReverseTaxOnProvider(ctx, dto.TaxReversalRequest{
		EntityType: types.TaxRateEntityTypeInvoice,
		EntityID:   inv.ID,
		InvoiceID:  inv.ID,
		Mode:       types.TaxReversalModeFull,
		Reference:  types.TaxReferenceVoidPrefix + inv.ID,
		Currency:   inv.Currency,
	}); err != nil {
		s.Logger.Error(ctx, "invoice is voided with its tax still filed",
			"error", err,
			"invoice_id", inv.ID,
			"invoice_number", lo.FromPtr(inv.InvoiceNumber))
	}

	notifyInvoiceVoided(ctx, s.ServiceParams, inv.ID)

	return inv, nil
}

func (s *invoiceService) ProcessDraftInvoice(ctx context.Context, id string, paymentParams *dto.PaymentParameters, sub *subscription.Subscription, flowType types.InvoiceFlowType) error {
	inv, err := s.InvoiceRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return ierr.NewError("invoice is not in draft status").WithHint("invoice must be in draft status to be processed").Mark(ierr.ErrValidation)
	}

	if inv.LastComputedAt == nil {
		return ierr.NewError("invoice has not been computed").WithHint("Invoice must be computed before processing").Mark(ierr.ErrValidation)
	}

	if err := s.refreshStaleDraft(ctx, inv, dto.InvoiceStateChangeSource{}); err != nil {
		return err
	}

	// Recomputing can leave the draft nothing to bill.
	if inv.InvoiceStatus == types.InvoiceStatusSkipped {
		return nil
	}

	// Without auto finalization a subscription invoice stays a draft for the user to finalize.
	if inv.InvoiceType == types.InvoiceTypeSubscription {
		settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
		invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
		if err != nil {
			return err
		}
		if !invoiceConfig.AutoFinalize {
			return nil
		}
	}

	// try to finalize the invoice
	if err := s.performFinalizeInvoiceActions(ctx, inv, ""); err != nil {
		return err
	}

	// The invoice is already sealed, so a failed read is logged and filing proceeds as before.
	cust, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "customer could not be read before filing tax",
			"error", err,
			"invoice_id", inv.ID,
			"customer_id", inv.CustomerID)
	}

	// An exempt customer is never taxed, so there is nothing to file.
	if cust == nil || cust.TaxTreatment != types.TaxTreatmentExempt {
		taxService := NewTaxService(s.ServiceParams)

		// Tax is filed only once the invoice is sealed, so this runs after finalization rather
		// than inside it. A failure to file is logged there and never stops the payment below.
		taxService.CommitTaxToProvider(ctx, inv)
	}

	// Integration invoice sync is triggered by the shared system event
	// invoice.update.finalized (published from performFinalizeInvoiceActions).

	// try to process payment for the invoice based on behavior and log any errors
	// Pass the subscription object to avoid extra DB call
	// Error handling logic is properly handled in attemptPaymentForSubscriptionInvoice
	if err := s.attemptPaymentForSubscriptionInvoice(ctx, inv, paymentParams, sub, flowType); err != nil {
		// Only return error if it's a blocking error (e.g., subscription creation with error_if_incomplete)
		return err
	}

	return nil
}

// SyncInvoiceToStripeIfEnabled syncs the invoice to Stripe if Stripe connection is enabled.
func (s *invoiceService) SyncInvoiceToStripeIfEnabled(ctx context.Context, invoiceID string, collectionMethod string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	// The marketplace collects for its subscriptions, so pushing to Stripe would charge the buyer twice.
	if inv.SubscriptionID != nil {
		mapped, err := NewSubscriptionService(s.ServiceParams).HasMarketplaceMapping(ctx, *inv.SubscriptionID)
		if err != nil {
			return err
		}
		if mapped {
			s.Logger.Info(ctx, "marketplace subscription, skipping Stripe invoice sync",
				"invoice_id", inv.ID,
				"subscription_id", *inv.SubscriptionID)
			return nil
		}
	}

	// Keep Stripe sync working for both subscription and non-subscription invoices.
	// For invoices without subscription context, default to send_invoice.
	sub := &subscription.Subscription{
		CollectionMethod: collectionMethod,
	}
	if inv.SubscriptionID != nil {
		sub.ID = *inv.SubscriptionID
		if sub.CollectionMethod == "" {
			storedSub, err := s.SubRepo.Get(ctx, *inv.SubscriptionID)
			if err != nil {
				return err
			}
			sub = storedSub
		}
	} else if sub.CollectionMethod == "" {
		sub.CollectionMethod = string(types.CollectionMethodSendInvoice)
	}

	// Check if Stripe connection exists
	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderStripe)
	if err != nil || conn == nil {
		s.Logger.Debug(ctx, "Stripe connection not available, skipping invoice sync",
			"invoice_id", inv.ID,
			"error", err)
		return nil // Not an error, just skip sync
	}

	// Check if invoice sync is enabled for this connection
	if !conn.IsInvoiceOutboundEnabled() {
		s.Logger.Debug(ctx, "invoice sync disabled for Stripe connection, skipping invoice sync",
			"invoice_id", inv.ID,
			"connection_id", conn.ID)
		return nil // Not an error, just skip sync
	}

	// Get Stripe integration
	stripeIntegration, err := s.IntegrationFactory.GetStripeIntegration(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to get Stripe integration, skipping invoice sync",
			"invoice_id", inv.ID,
			"error", err)
		return nil // Don't fail the entire process, just skip invoice sync
	}

	// Ensure customer is synced to Stripe before syncing invoice
	customerService := NewCustomerService(s.ServiceParams)
	customerResp, err := stripeIntegration.CustomerSvc.EnsureCustomerSyncedToStripe(ctx, inv.CustomerID, customerService)
	if err != nil {
		s.Logger.Error(ctx, "failed to ensure customer is synced to Stripe, skipping invoice sync",
			"invoice_id", inv.ID,
			"customer_id", inv.CustomerID,
			"error", err)
		return nil // Don't fail the entire process, just skip invoice sync
	}

	s.Logger.Info(ctx, "customer synced to Stripe, proceeding with invoice sync",
		"invoice_id", inv.ID,
		"customer_id", inv.CustomerID,
		"stripe_customer_id", customerResp.Customer.Metadata["stripe_customer_id"])

	s.Logger.Info(ctx, "syncing invoice to Stripe",
		"invoice_id", inv.ID,
		"subscription_id", sub.ID,
		"collection_method", sub.CollectionMethod)

	// Determine collection method from subscription
	stripeCollectionMethod := types.CollectionMethod(sub.CollectionMethod)

	syncSettings := conn.GetSyncConfig().InvoiceSyncSettings
	autoAdvance := syncSettings.StripeAutoAdvance()
	if autoAdvance == nil {
		autoAdvance = lo.ToPtr(true)
		if stripeCollectionMethod == types.CollectionMethodChargeAutomatically {
			hasPaymentMethod, err := stripeIntegration.CustomerSvc.HasDefaultPaymentMethod(ctx, inv.CustomerID, customerService)
			if err != nil {
				s.Logger.Info(ctx, "could not read Stripe default payment method, keeping auto advance on",
					"invoice_id", inv.ID,
					"customer_id", inv.CustomerID,
					"error", err)
			} else {
				autoAdvance = lo.ToPtr(hasPaymentMethod)
			}
		}
	}

	// Create sync request using the integration package's DTO
	syncRequest := stripe.StripeInvoiceSyncRequest{
		InvoiceID:         inv.ID,
		CollectionMethod:  string(stripeCollectionMethod),
		LinkStripeProduct: conn.IsPriceOutboundEnabled(),
		AutoAdvance:       *autoAdvance,
		SendInvoiceEmail:  syncSettings.IsStripeSendInvoiceEmailEnabled(),
	}

	// Perform the sync
	syncResponse, err := stripeIntegration.InvoiceSyncSvc.SyncInvoiceToStripe(ctx, syncRequest, customerService)
	if err != nil {
		return err
	}

	s.Logger.Info(ctx, "successfully synced invoice to Stripe",
		"invoice_id", inv.ID,
		"stripe_invoice_id", syncResponse.StripeInvoiceID,
		"status", syncResponse.Status)

	// Stripe now hosts the invoice, so the Flexprice link stops working.
	if syncResponse.InvoiceURL != "" {
		if err := NewHostedInvoiceTokenService(s.ServiceParams).Revoke(ctx, inv.ID); err != nil {
			s.Logger.Error(ctx, "failed to revoke hosted invoice token after Stripe sync",
				"error", err,
				"invoice_id", inv.ID)
		}
	}

	return nil
}

// SyncInvoiceToRazorpayIfEnabled auto-charges the saved mandate for charge_automatically
// subscriptions, then syncs the invoice to Razorpay if outbound sync is enabled.
func (s *invoiceService) SyncInvoiceToRazorpayIfEnabled(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	if inv.AmountRemaining.IsZero() {
		s.Logger.Debug(ctx, "invoice amount remaining is zero, skipping Razorpay sync",
			"invoice_id", inv.ID)
		return nil
	}

	if inv.PaymentStatus == types.PaymentStatusSucceeded ||
		inv.PaymentStatus == types.PaymentStatusOverpaid {
		s.Logger.Debug(ctx, "invoice already paid, skipping Razorpay sync",
			"invoice_id", inv.ID, "payment_status", inv.PaymentStatus)
		return nil
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderRazorpay)
	if err != nil || conn == nil {
		s.Logger.Debug(ctx, "Razorpay connection not available, skipping invoice sync",
			"invoice_id", inv.ID, "error", err)
		return nil
	}

	razorpayIntegration, err := s.IntegrationFactory.GetRazorpayIntegration(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to get Razorpay integration, skipping invoice sync",
			"invoice_id", inv.ID, "error", err)
		return nil
	}

	// A submitted auto-charge skips the sync so the customer gets no payable link for it.
	charged, err := s.autoChargeRazorpayInvoice(ctx, inv, razorpayIntegration.PaymentSvc)
	if err != nil || charged {
		return err
	}

	if !conn.IsInvoiceOutboundEnabled() {
		return nil
	}

	customerService := NewCustomerService(s.ServiceParams)
	result, err := razorpayIntegration.InvoiceSyncSvc.SyncInvoiceToRazorpay(ctx, razorpay.RazorpayInvoiceSyncRequest{InvoiceID: inv.ID}, customerService)
	if err != nil {
		return err
	}

	if result.ShortURL != "" {
		metadata := inv.Metadata
		if metadata == nil {
			metadata = types.Metadata{}
		}
		metadata["razorpay_invoice_id"] = result.RazorpayInvoiceID
		metadata["razorpay_payment_url"] = result.ShortURL

		_, updateErr := s.UpdateInvoice(ctx, inv.ID, dto.UpdateInvoiceRequest{Metadata: &metadata})
		if updateErr != nil {
			s.Logger.Error(ctx, "failed to update invoice metadata with Razorpay URLs (non-fatal)",
				"error", updateErr, "invoice_id", inv.ID)
		}
	}

	return nil
}

// autoChargeRazorpayInvoice charges the saved Razorpay mandate when the invoice's subscription collects automatically.
// It returns true when nothing is left for the invoice sync to do.
func (s *invoiceService) autoChargeRazorpayInvoice(ctx context.Context, inv *invoice.Invoice, razorpaySvc *razorpay.PaymentService) (bool, error) {
	if inv.SubscriptionID == nil {
		return false, nil
	}

	sub, err := s.SubRepo.Get(ctx, *inv.SubscriptionID)
	if err != nil {
		return false, err
	}
	if sub.CollectionMethod != string(types.CollectionMethodChargeAutomatically) {
		return false, nil
	}

	failedEvent := webhookDto.InternalInvoicePaymentFailedEvent{
		InvoiceID:           inv.ID,
		Provider:            types.SecretProviderRazorpay,
		IsAutoChargeAttempt: true,
	}

	razorpayCustomerID, token, err := razorpaySvc.SelectSavedToken(ctx, inv.CustomerID, inv.AmountRemaining, "", "")
	if err != nil {
		s.Logger.Info(ctx, "list Razorpay tokens failed, sending the invoice instead",
			"invoice_id", inv.ID, "customer_id", inv.CustomerID, "error", err)
		return false, nil
	}
	if token == nil {
		failedEvent.Reason = types.InvoicePaymentFailureReasonPaymentMethodUnavailable
		s.PublishInvoicePaymentFailed(ctx, failedEvent)
		return false, nil
	}

	if s.Locker != nil {
		lock, err := payments.LockInvoiceCharge(ctx, s.Locker, s.PaymentRepo, inv.EnvironmentID, inv.ID, "")
		if ierr.IsAlreadyExists(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		defer func() {
			if releaseErr := lock.Release(ctx); releaseErr != nil {
				s.Logger.Error(ctx, "failed to release auto-charge lock", "error", releaseErr, "invoice_id", inv.ID)
			}
		}()
	}

	freshInv, err := s.InvoiceRepo.Get(ctx, inv.ID)
	if err != nil {
		return false, err
	}
	if freshInv.PaymentStatus == types.PaymentStatusSucceeded || freshInv.PaymentStatus == types.PaymentStatusOverpaid {
		return true, nil
	}

	cust, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		return false, err
	}

	paymentSvc := NewPaymentService(s.ServiceParams)
	pymnt, err := paymentSvc.CreatePayment(ctx, &dto.CreatePaymentRequest{
		IdempotencyKey:    "autocharge:" + inv.ID,
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     inv.ID,
		PaymentMethodType: token.Method,
		PaymentMethodID:   token.GatewayMethodID,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeRazorpay),
		Amount:            freshInv.AmountRemaining,
		Currency:          freshInv.Currency,
		PaymentTrigger:    types.PaymentTriggerInvoiceAutoCharge,
	})
	if err != nil {
		return false, err
	}
	// A reused payment that already moved on was charged or reported by an earlier run.
	if pymnt.PaymentStatus != types.PaymentStatusInitiated {
		return true, nil
	}

	result, err := razorpaySvc.AutoCharge(ctx, razorpay.AutoChargeRequest{
		InvoiceID:          inv.ID,
		RazorpayCustomerID: razorpayCustomerID,
		TokenID:            token.GatewayMethodID,
		Amount:             freshInv.AmountRemaining,
		Currency:           freshInv.Currency,
		FlexPricePaymentID: pymnt.ID,
		Contact:            lo.FromPtr(cust.Contact),
		Email:              cust.Email,
	})
	if err != nil {
		// TODO: a timeout can still capture at Razorpay after this; refund a capture that lands on this FAILED payment.
		failed := string(types.PaymentStatusFailed)
		errMsg := err.Error()
		if _, updateErr := paymentSvc.UpdatePayment(ctx, pymnt.ID, dto.UpdatePaymentRequest{
			PaymentStatus: &failed,
			FailedAt:      lo.ToPtr(clock.Now()),
			ErrorMessage:  &errMsg,
		}); updateErr != nil {
			s.Logger.Error(ctx, "failed to mark auto-charge payment as failed",
				"error", updateErr,
				"invoice_id", inv.ID,
				"payment_id", pymnt.ID)
		}
		return false, nil
	}

	pending := string(types.PaymentStatusPending)
	if _, err := paymentSvc.UpdatePayment(ctx, pymnt.ID, dto.UpdatePaymentRequest{
		PaymentStatus:    &pending,
		GatewayPaymentID: lo.EmptyableToPtr(result.RazorpayPaymentID),
		Amount:           &freshInv.AmountRemaining,
	}); err != nil {
		// The charge is submitted; the Razorpay webhook reconciles via flexprice_payment_id.
		s.Logger.Error(ctx, "failed to mark auto-charge payment as pending",
			"error", err,
			"invoice_id", inv.ID,
			"payment_id", pymnt.ID)
	}
	return true, nil
}

// SyncInvoiceToChargebeeIfEnabled syncs the invoice to Chargebee if Chargebee connection is enabled.
func (s *invoiceService) SyncInvoiceToChargebeeIfEnabled(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	// Check if Chargebee connection exists
	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderChargebee)
	if err != nil || conn == nil {
		s.Logger.Debug(ctx, "Chargebee connection not available, skipping invoice sync",
			"invoice_id", inv.ID,
			"error", err)
		return nil // Not an error, just skip sync
	}

	// Check if invoice sync is enabled for this connection
	if !conn.IsInvoiceOutboundEnabled() {
		s.Logger.Debug(ctx, "invoice sync disabled for Chargebee connection, skipping invoice sync",
			"invoice_id", inv.ID,
			"connection_id", conn.ID)
		return nil // Not an error, just skip sync
	}

	// Get Chargebee integration
	chargebeeIntegration, err := s.IntegrationFactory.GetChargebeeIntegration(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to get Chargebee integration, skipping invoice sync",
			"invoice_id", inv.ID,
			"error", err)
		return nil // Don't fail the entire process, just skip invoice sync
	}

	s.Logger.Info(ctx, "syncing invoice to Chargebee",
		"invoice_id", inv.ID,
		"customer_id", inv.CustomerID)

	// Create sync request
	syncRequest := chargebee.ChargebeeInvoiceSyncRequest{
		InvoiceID: inv.ID,
	}

	// Perform the sync
	syncResponse, err := chargebeeIntegration.InvoiceSvc.SyncInvoiceToChargebee(ctx, syncRequest)
	if err != nil {
		return err
	}

	s.Logger.Info(ctx, "successfully synced invoice to Chargebee",
		"invoice_id", inv.ID,
		"chargebee_invoice_id", syncResponse.ChargebeeInvoiceID,
		"status", syncResponse.Status,
		"total", syncResponse.Total,
		"amount_due", syncResponse.AmountDue)

	return nil
}

// SyncInvoiceToQuickBooksIfEnabled syncs the invoice to QuickBooks if QuickBooks connection is enabled.
func (s *invoiceService) SyncInvoiceToQuickBooksIfEnabled(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	// Check if QuickBooks connection exists
	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderQuickBooks)
	if err != nil || conn == nil {
		// If connection doesn't exist (not found), this is expected - just skip sync
		if err != nil && !ierr.IsNotFound(err) {
			// Actual error occurred (not just missing connection)
			s.Logger.Error(ctx, "failed to check QuickBooks connection, skipping invoice sync",
				"invoice_id", inv.ID,
				"error", err)
			return nil // Don't fail invoice creation, just skip sync
		}
		// Connection not found - this is expected, log at debug level
		s.Logger.Debug(ctx, "QuickBooks connection not available, skipping invoice sync",
			"invoice_id", inv.ID)
		return nil // Not an error, just skip sync
	}

	// Check if invoice sync is enabled - only proceed if outbound is true
	if !conn.IsInvoiceOutboundEnabled() {
		s.Logger.Debug(ctx, "invoice sync disabled, skipping",
			"invoice_id", inv.ID)
		return nil
	}

	// Get QuickBooks integration
	qbIntegration, err := s.IntegrationFactory.GetQuickBooksIntegration(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to get QuickBooks integration, skipping invoice sync",
			"invoice_id", inv.ID,
			"error", err)
		return nil // Don't fail the entire process, just skip invoice sync
	}

	s.Logger.Info(ctx, "syncing invoice to QuickBooks",
		"invoice_id", inv.ID,
		"customer_id", inv.CustomerID)

	// Create sync request
	syncRequest := quickbooks.QuickBooksInvoiceSyncRequest{
		InvoiceID: inv.ID,
	}

	// Perform the sync
	syncResponse, err := qbIntegration.InvoiceSvc.SyncInvoiceToQuickBooks(ctx, syncRequest)
	if err != nil {
		return err
	}

	s.Logger.Info(ctx, "successfully synced invoice to QuickBooks",
		"invoice_id", inv.ID,
		"quickbooks_invoice_id", syncResponse.QuickBooksInvoiceID)

	return nil
}

// SyncInvoiceToZohoBooksIfEnabled syncs the invoice to Zoho Books if Zoho Books connection is enabled.
func (s *invoiceService) SyncInvoiceToZohoBooksIfEnabled(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderZohoBooks)
	if err != nil || conn == nil {
		if err != nil && !ierr.IsNotFound(err) {
			s.Logger.Error(ctx, "failed to check Zoho Books connection, skipping invoice sync",
				"invoice_id", inv.ID,
				"error", err)
		}
		return nil
	}
	if !conn.IsInvoiceOutboundEnabled() {
		s.Logger.Debug(ctx, "Zoho Books invoice sync disabled, skipping", "invoice_id", inv.ID)
		return nil
	}

	zohoIntegration, err := s.IntegrationFactory.GetZohoBooksIntegration(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to get Zoho Books integration, skipping invoice sync",
			"invoice_id", inv.ID,
			"error", err)
		return nil
	}

	resp, err := zohoIntegration.InvoiceSvc.SyncInvoiceToZoho(ctx, zoho.ZohoInvoiceSyncRequest{
		InvoiceID: inv.ID,
	})
	if err != nil {
		return err
	}

	if resp.Skipped {
		return nil
	}

	s.Logger.Info(ctx, "successfully synced invoice to Zoho Books",
		"invoice_id", inv.ID,
		"zoho_invoice_id", resp.ZohoInvoiceID,
		"zoho_status", resp.Status)
	return nil
}

// SyncInvoiceToMoyasarIfEnabled syncs the invoice to Moyasar if a Moyasar connection
// is configured with outbound invoice sync enabled. If the customer has an active
// saved payment method (token), the invoice is also charged automatically; otherwise
// the invoice is synced as a Moyasar invoice link so the customer can pay manually.
func (s *invoiceService) SyncInvoiceToMoyasarIfEnabled(ctx context.Context, inv *invoice.Invoice) error {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderMoyasar)
	if err != nil {
		if ierr.IsNotFound(err) {
			s.Logger.Debug(ctx, "Moyasar connection not available, skipping invoice sync",
				"invoice_id", inv.ID)
			return nil // Not an error, just skip sync
		}
		return err // Genuine failure (DB error, etc.) — let the caller retry
	}
	if conn == nil {
		s.Logger.Debug(ctx, "Moyasar connection not available, skipping invoice sync",
			"invoice_id", inv.ID)
		return nil // Not an error, just skip sync
	}
	if !conn.IsInvoiceOutboundEnabled() {
		s.Logger.Debug(ctx, "invoice sync disabled for Moyasar connection, skipping invoice sync",
			"invoice_id", inv.ID, "connection_id", conn.ID)
		return nil // Not an error, just skip sync
	}

	moyasarIntegration, err := s.IntegrationFactory.GetMoyasarIntegration(ctx)
	if err != nil {
		return err // Genuine failure — let the caller retry
	}

	customerService := NewCustomerService(s.ServiceParams)
	syncResp, err := moyasarIntegration.InvoiceSyncSvc.SyncInvoiceToMoyasar(
		ctx,
		moyasar.MoyasarInvoiceSyncRequest{InvoiceID: inv.ID},
		customerService,
	)
	if err != nil {
		return err
	}

	s.Logger.Info(ctx, "successfully synced invoice to Moyasar",
		"invoice_id", inv.ID,
		"moyasar_invoice_id", syncResp.MoyasarInvoiceID)

	if inv.AmountDue.IsZero() {
		s.Logger.Debug(ctx, "invoice amount is zero, skipping Moyasar autopay",
			"invoice_id", inv.ID)
		return nil
	}

	charged, err := moyasarIntegration.ChargeInvoiceWithToken(
		ctx, inv.ID, inv.CustomerID, inv.AmountDue, inv.Currency, syncResp.MoyasarInvoiceID,
	)
	if err != nil {
		return err
	}
	if charged {
		s.Logger.Info(ctx, "invoice charged via saved Moyasar token, webhook will confirm",
			"invoice_id", inv.ID, "moyasar_invoice_id", syncResp.MoyasarInvoiceID)
	}

	return nil
}

// withInvoicePaid declares invoice.paid for id when status settles the invoice.
func withInvoicePaid(ctx context.Context, id string, status types.PaymentStatus) context.Context {
	if status == types.PaymentStatusSucceeded || status == types.PaymentStatusOverpaid {
		return activity.WithAction(ctx, id, activity.InvoicePaid)
	}
	return ctx
}

func (s *invoiceService) UpdatePaymentStatus(ctx context.Context, id string, status types.PaymentStatus, amount *decimal.Decimal) error {
	var inv *invoice.Invoice
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		var err error
		inv, err = s.InvoiceRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}

		gatedSession, _, err := s.isInvoiceGatedOnCheckout(txCtx, inv, "")
		if err != nil {
			return err
		}
		if gatedSession != nil {
			return errInvoiceCheckoutGated(id, "update the payment status of")
		}

		// Validate the invoice status
		allowedInvoiceStatuses := []types.InvoiceStatus{
			types.InvoiceStatusDraft,
			types.InvoiceStatusFinalized,
		}
		if !lo.Contains(allowedInvoiceStatuses, inv.InvoiceStatus) {
			return ierr.NewError("invoice status is not allowed").
				WithHintf("invoice status - %s is not allowed", inv.InvoiceStatus).
				WithReportableDetails(map[string]any{
					"allowed_statuses": allowedInvoiceStatuses,
				}).
				Mark(ierr.ErrValidation)
		}

		// Validate that there shouldnt be any payments for this invoice (for manual updates)
		paymentService := NewPaymentService(s.ServiceParams)
		filter := types.NewNoLimitPaymentFilter()
		filter.DestinationID = lo.ToPtr(id)
		filter.Status = lo.ToPtr(types.StatusPublished)
		filter.PaymentStatus = lo.ToPtr(string(types.PaymentStatusSucceeded))
		filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
		filter.Limit = lo.ToPtr(1)
		payments, err := paymentService.ListPayments(ctx, filter)
		if err != nil {
			return err
		}

		if len(payments.Items) > 0 {
			return ierr.NewError("invoice has active payment records").
				WithHint("Manual payment status updates are disabled for payment-based invoices.").
				Mark(ierr.ErrInvalidOperation)
		}

		// Validate the payment status transition
		if err := s.validatePaymentStatusTransition(inv.PaymentStatus, status); err != nil {
			return err
		}

		// Validate the request amount
		if amount != nil && amount.IsNegative() {
			return ierr.NewError("amount must be non-negative").
				WithHint("amount must be non-negative").
				Mark(ierr.ErrValidation)
		}

		now := clock.Now()
		inv.PaymentStatus = status

		switch status {
		case types.PaymentStatusPending:
			if amount != nil {
				inv.AmountPaid = *amount
				inv.AmountRemaining = inv.AmountDue.Sub(*amount)
			}
		case types.PaymentStatusSucceeded:
			inv.AmountPaid = inv.AmountDue
			inv.AmountRemaining = decimal.Zero
			inv.PaidAt = &now
		case types.PaymentStatusFailed:
			inv.AmountPaid = decimal.Zero
			inv.AmountRemaining = inv.AmountDue
			inv.PaidAt = nil
		}

		// Validate the final state
		if err := inv.Validate(); err != nil {
			return err
		}

		txCtx = withInvoicePaid(txCtx, id, status)
		if err := s.InvoiceRepo.Update(txCtx, inv); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	// If invoice is for a purchased credit (has wallet_transaction_id in metadata) and the payment status transitioned to succeeded,
	// complete the wallet transaction to credit the wallet
	if status == types.PaymentStatusSucceeded {
		// Check if this invoice is for a purchased credit (has wallet_transaction_id in metadata)
		if inv.Metadata != nil {
			if walletTransactionID, ok := inv.Metadata["wallet_transaction_id"]; ok && walletTransactionID != "" {
				walletService := NewWalletService(s.ServiceParams)
				if err := walletService.CompletePurchasedCreditTransactionWithRetry(ctx, walletTransactionID, inv.ID); err != nil {
					s.Logger.Error(ctx, "failed to complete purchased credit transaction",
						"error", err,
						"invoice_id", inv.ID,
						"wallet_transaction_id", walletTransactionID,
					)
				} else {
					s.Logger.Debug(ctx, "successfully completed purchased credit transaction",
						"invoice_id", inv.ID,
						"wallet_transaction_id", walletTransactionID,
					)
				}
			}
		}
	}

	if status == types.PaymentStatusSucceeded {
		if err := s.HandleIncompleteSubscriptionPayment(ctx, inv); err != nil {
			s.Logger.Error(ctx, "failed to handle subscription invoice payment",
				"invoice_id", inv.ID,
				"error", err)
		}
	}

	// Invoice is fully paid — dispatch mark-paid to whichever providers are connected.
	if status == types.PaymentStatusSucceeded {
		paymentProcessorService := NewPaymentProcessorService(s.ServiceParams)
		paymentProcessorService.DispatchMarkPaid(ctx, inv.ID)
		NewPaymentService(s.ServiceParams).VoidOpenPaymentLinks(ctx, inv.ID, linkVoidReasonInvoicePaid)
	}

	// Publish webhook events
	s.publishSystemEvent(ctx, types.WebhookEventInvoiceUpdatePayment, inv.ID)

	return nil
}

// ReconcilePaymentStatus updates the invoice payment status and amounts for payment reconciliation
// This method bypasses the payment record validation since it's called during payment processing
func (s *invoiceService) ReconcilePaymentStatus(ctx context.Context, req dto.ReconcilePaymentStatusRequest) error {
	inv, err := s.InvoiceRepo.Get(ctx, req.InvoiceID)
	if err != nil {
		return err
	}

	// Validate the invoice status
	allowedInvoiceStatuses := []types.InvoiceStatus{
		types.InvoiceStatusDraft, //check should we allow draft status as we dont allow payment to be take for draft invoices oayment can only be done for finzalized invoices
		types.InvoiceStatusFinalized,
	}
	if !lo.Contains(allowedInvoiceStatuses, inv.InvoiceStatus) {
		return ierr.NewError("invoice status is not allowed").
			WithHintf("invoice status - %s is not allowed", inv.InvoiceStatus).
			WithReportableDetails(map[string]any{
				"allowed_statuses": allowedInvoiceStatuses,
			}).
			Mark(ierr.ErrValidation)
	}

	// Validate the payment status transition
	if err := s.validatePaymentStatusTransition(inv.PaymentStatus, req.PaymentStatus); err != nil {
		return err
	}

	// Validate the request amount
	if req.Amount != nil && req.Amount.IsNegative() {
		return ierr.NewError("amount must be non-negative").
			WithHint("amount must be non-negative").
			Mark(ierr.ErrValidation)
	}

	paidAt := lo.FromPtrOr(req.PaidAt, clock.Now())
	inv.PaymentStatus = req.PaymentStatus

	switch req.PaymentStatus {
	case types.PaymentStatusPending:
		if req.Amount != nil {
			inv.AmountPaid = inv.AmountPaid.Add(*req.Amount)
			inv.AmountRemaining = inv.AmountDue.Sub(inv.AmountPaid)
		}
	case types.PaymentStatusSucceeded:
		if req.Amount != nil {
			inv.AmountPaid = inv.AmountPaid.Add(*req.Amount)
		} else {
			inv.AmountPaid = inv.AmountDue
		}

		// Check if invoice is overpaid
		if inv.AmountPaid.GreaterThan(inv.AmountDue) {
			inv.PaymentStatus = types.PaymentStatusOverpaid
			// For overpaid invoices, amount_remaining is always 0
			inv.AmountRemaining = decimal.Zero
		} else {
			inv.AmountRemaining = inv.AmountDue.Sub(inv.AmountPaid)
		}

		inv.PaidAt = &paidAt

	case types.PaymentStatusOverpaid:
		// Handle additional payments to an already overpaid invoice
		if req.Amount != nil {
			inv.AmountPaid = inv.AmountPaid.Add(*req.Amount)
		}
		// For overpaid invoices, amount_remaining is always 0
		inv.AmountRemaining = decimal.Zero
		// Status remains OVERPAID
		if inv.PaidAt == nil {
			inv.PaidAt = &paidAt
		}
	case types.PaymentStatusFailed:
		// Don't change amount_paid for failed payments
		inv.PaidAt = nil
	}

	// Validate the final state
	if err := inv.Validate(); err != nil {
		return err
	}

	ctx = withInvoicePaid(ctx, req.InvoiceID, inv.PaymentStatus)
	if err := s.InvoiceRepo.Update(ctx, inv); err != nil {
		return err
	}

	if req.PaymentStatus == types.PaymentStatusSucceeded || req.PaymentStatus == types.PaymentStatusOverpaid {
		if err := s.HandleIncompleteSubscriptionPayment(ctx, inv); err != nil {
			s.Logger.Error(ctx, "failed to handle subscription invoice payment",
				"invoice_id", inv.ID,
				"error", err)
		}
	}

	// Check if this invoice is for a purchased credit (has wallet_transaction_id in metadata)
	// If so, complete the wallet transaction to credit the wallet
	if inv.Metadata != nil {
		if walletTransactionID, ok := inv.Metadata["wallet_transaction_id"]; ok && walletTransactionID != "" {
			// Only complete the transaction if payment is fully succeeded
			if req.PaymentStatus == types.PaymentStatusSucceeded || req.PaymentStatus == types.PaymentStatusOverpaid {
				walletService := NewWalletService(s.ServiceParams)
				if err := walletService.CompletePurchasedCreditTransactionWithRetry(ctx, walletTransactionID, inv.ID); err != nil {
					s.Logger.Error(ctx, "failed to complete purchased credit transaction",
						"error", err,
						"invoice_id", inv.ID,
						"wallet_transaction_id", walletTransactionID,
					)
					// Don't fail the payment, but log the error
					// The transaction can be manually completed later
				} else {
					s.Logger.Info(ctx, "successfully completed purchased credit transaction",
						"invoice_id", inv.ID,
						"wallet_transaction_id", walletTransactionID,
					)
				}
			}
		}
	}

	// Invoice is fully paid — dispatch mark-paid to whichever providers are connected.
	// This is the reconciliation path used by checkout and every payment gateway integration,
	// separate from ProcessPayment's own invoice-update logic which dispatches independently.
	if req.PaymentStatus == types.PaymentStatusSucceeded || req.PaymentStatus == types.PaymentStatusOverpaid {
		paymentProcessorService := NewPaymentProcessorService(s.ServiceParams)
		paymentProcessorService.DispatchMarkPaid(ctx, inv.ID)
	}
	if inv.AmountRemaining.IsZero() {
		NewPaymentService(s.ServiceParams).VoidOpenPaymentLinks(ctx, inv.ID, linkVoidReasonInvoicePaid)
	}

	// Publish webhook events
	s.publishSystemEvent(ctx, types.WebhookEventInvoiceUpdatePayment, inv.ID)

	return nil
}

func (s *invoiceService) CreateSubscriptionInvoice(ctx context.Context, req *dto.CreateSubscriptionInvoiceRequest, paymentParams *dto.PaymentParameters, flowType types.InvoiceFlowType, isDraftSubscription bool) (*dto.InvoiceResponse, *subscription.Subscription, error) {
	s.Logger.Info(ctx, "creating subscription invoice",
		"subscription_id", req.SubscriptionID,
		"period_start", req.PeriodStart,
		"period_end", req.PeriodEnd,
		"reference_point", req.ReferencePoint)

	if err := req.Validate(); err != nil {
		return nil, nil, err
	}

	// Get subscription with line items
	subscription, _, err := s.SubRepo.GetWithLineItems(ctx, req.SubscriptionID)
	if err != nil {
		return nil, nil, err
	}

	// Reject invoice creation for draft subscriptions (unless isDraftSubscription is true)
	if !isDraftSubscription && subscription.SubscriptionStatus == types.SubscriptionStatusDraft {
		return nil, nil, ierr.NewError("cannot create invoice for draft subscription").
			WithHint("Draft subscriptions must be activated before invoice creation").
			WithReportableDetails(map[string]interface{}{
				"subscription_id":     req.SubscriptionID,
				"subscription_status": subscription.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// Draft-first: create zero-dollar draft (idempotent; returns existing if same period)
	// Use ToDraftRequest to build from pre-fetched subscription, avoiding redundant DB fetch
	draftReq := req.ToDraftRequest(
		subscription.GetInvoicingCustomerID(),
		subscription.ID,
		subscription.Currency,
		string(subscription.BillingPeriod),
	)

	// If the flow type is subscription creation, set the billing reason to the request billing reason
	// or default to subscription create
	if flowType == types.InvoiceFlowSubscriptionCreation {
		if req.BillingReason != "" {
			draftReq.BillingReason = req.BillingReason
		} else {
			draftReq.BillingReason = types.InvoiceBillingReasonSubscriptionCreate
		}
	}

	draftReq.SubscriptionCustomerID = &subscription.CustomerID
	draft, err := s.CreateEmptyDraftInvoice(ctx, draftReq)
	if err != nil {
		return nil, nil, err
	}

	// Populate draft with usage and line items; if zero-dollar, marked SKIPPED
	var computeOverride *dto.InvoiceComputeRequest
	if req.OpeningInvoiceAdjustmentAmount != nil && req.OpeningInvoiceAdjustmentAmount.GreaterThan(decimal.Zero) {
		computeOverride = &dto.InvoiceComputeRequest{OpeningInvoiceAdjustmentAmount: req.OpeningInvoiceAdjustmentAmount}
	}
	if req.ProrationBehavior != nil {
		if computeOverride == nil {
			computeOverride = &dto.InvoiceComputeRequest{}
		}
		computeOverride.ProrationBehavior = req.ProrationBehavior
	}
	_, skipped, err := s.ComputeInvoice(ctx, draft.ID, computeOverride)
	if err != nil {
		return nil, nil, err
	}
	if skipped {
		return nil, subscription, nil
	}

	// Process: finalize, sync, attempt payment
	if err := s.ProcessDraftInvoice(ctx, draft.ID, paymentParams, subscription, flowType); err != nil {
		return nil, nil, err
	}

	// Return populated invoice (re-fetch for final state)
	inv, err := s.InvoiceRepo.Get(ctx, draft.ID)
	if err != nil {
		return nil, nil, err
	}
	return dto.NewInvoiceResponse(inv), subscription, nil
}

// CreatePreviewInvoice builds the invoice a CreateInvoice request would produce —
// taxes resolved against the customer, totals computed — and writes nothing. Quote
// and charge stay in step by construction: callers build one request and send it
// here to preview it and to CreateInvoice to raise it.
//
// Tax is best effort: a customer whose rates cannot be resolved is quoted untaxed
// rather than refused a quote.
func (s *invoiceService) CreatePreviewInvoice(ctx context.Context, req dto.CreateInvoiceRequest) (*dto.InvoiceResponse, error) {
	if err := s.setLineProducts(ctx, req.LineItems); err != nil {
		return nil, err
	}

	inv, err := req.ToInvoice(ctx)
	if err != nil {
		return nil, err
	}

	if _, err := s.applyPreviewCoupons(ctx, inv, &req); err != nil {
		return nil, err
	}

	inv.Total = decimal.Max(inv.Subtotal.Sub(inv.TotalDiscount).Sub(inv.TotalPrepaidCreditsApplied), decimal.Zero)
	inv.AmountDue = inv.Total
	inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)
	if inv.Subtotal.IsZero() && !lo.SomeBy(inv.LineItems, func(item *invoice.InvoiceLineItem) bool {
		return item != nil && !item.Amount.IsZero()
	}) {
		response := dto.NewInvoiceResponse(inv)
		s.formatInvoicesForDisplay(ctx, response)
		return response, nil
	}

	taxSvc := NewTaxService(s.ServiceParams)
	rates, err := taxSvc.PrepareTaxRatesForInvoice(ctx, req)
	if err != nil {
		// Nothing-configured returns a nil error, so anything here is a real failure.
		s.Logger.Error(ctx, "could not resolve tax rates for invoice preview; quoting untaxed",
			"error", err, "customer_id", req.CustomerID)
		response := dto.NewInvoiceResponse(inv)
		s.formatInvoicesForDisplay(ctx, response)
		return response, nil
	}

	// Amounts were built in the request's currency; a real invoice is fiat from here on,
	// so tax is computed on the same amounts finalization would use.
	if err := s.projectPreviewToFiat(ctx, inv); err != nil {
		return nil, err
	}
	// Calculate, never apply: applying writes a tax_applied record per rate, and this
	// invoice is never created.
	taxes := s.previewTax(ctx, inv, rates)

	response := dto.NewInvoiceResponse(inv)
	response.WithTaxes(taxes)
	s.formatInvoicesForDisplay(ctx, response)
	return response, nil
}

// applyPreviewCoupons computes the coupon discounts a preview invoice would carry and sets
// inv.TotalDiscount. Nothing is persisted and no redemption is counted — previewing an
// invoice must not consume a coupon. Tax is computed separately, by the caller, once
// TotalDiscount here is final, since discounts apply before tax.
//
// Returns the per-coupon breakdown for the response.
func (s *invoiceService) applyPreviewCoupons(ctx context.Context, inv *invoice.Invoice, invReq *dto.CreateInvoiceRequest) ([]*dto.CouponApplicationResponse, error) {
	if inv == nil || invReq == nil {
		return nil, nil
	}
	if len(invReq.InvoiceCoupons) == 0 && len(invReq.LineItemCoupons) == 0 {
		return nil, nil
	}

	couponApplicationService := NewCouponApplicationService(s.ServiceParams)
	result, err := couponApplicationService.CalculateCouponsForInvoice(ctx, dto.ApplyCouponsToInvoiceRequest{
		Invoice:         inv,
		InvoiceCoupons:  invReq.InvoiceCoupons,
		LineItemCoupons: invReq.LineItemCoupons,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}

	inv.TotalDiscount = result.TotalDiscountAmount
	return result.AppliedCoupons, nil
}

func (s *invoiceService) GetPreviewInvoice(ctx context.Context, req dto.GetPreviewInvoiceRequest) (*dto.InvoiceResponse, error) {
	billingService := NewBillingService(s.ServiceParams)

	sub, err := s.SubRepo.Get(ctx, req.SubscriptionID)
	if err != nil {
		return nil, err
	}

	if req.PeriodStart == nil {
		req.PeriodStart = &sub.CurrentPeriodStart
	}

	if req.PeriodEnd == nil {
		req.PeriodEnd = &sub.CurrentPeriodEnd
	}

	// Prepare invoice request using billing service with the preview reference point
	invReq, err := billingService.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription:   sub,
		PeriodStart:    *req.PeriodStart,
		PeriodEnd:      *req.PeriodEnd,
		ReferencePoint: types.ReferencePointPreview,
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "prepared invoice request for preview", "invoice_request", invReq)

	if req.HideZeroChargesLineItems {
		invReq.LineItems = lo.Filter(invReq.LineItems, func(item dto.CreateInvoiceLineItemRequest, _ int) bool {
			return !item.Amount.IsZero() || item.Metadata[metadataKeySubscriptionEntitlementGrantAllowance] != ""
		})
	}

	if err := s.setLineProducts(ctx, invReq.LineItems); err != nil {
		return nil, err
	}

	// Create a draft invoice object for preview; ToInvoice does not resolve discounts or tax
	inv, err := invReq.ToInvoice(ctx)
	if err != nil {
		return nil, err
	}

	// Coupons first: discounts apply before tax, and the tax step below reads inv.TotalDiscount.
	couponApplications, err := s.applyPreviewCoupons(ctx, inv, invReq)
	if err != nil {
		return nil, err
	}

	// Coupons ran in the subscription's currency; a real invoice is fiat from here on,
	// so tax is computed on the same amounts finalization would use.
	if err := s.projectPreviewToFiat(ctx, inv); err != nil {
		return nil, err
	}

	// Calculate, never apply: applying writes a tax_applied record per rate, and this
	// invoice is never created.
	taxes := s.previewTax(ctx, inv, invReq.PreparedTaxRates)

	// Create preview response
	response := dto.NewInvoiceResponse(inv)
	response.WithTaxes(taxes)
	if len(couponApplications) > 0 {
		response.CouponApplications = couponApplications
	}
	s.formatInvoicesForDisplay(ctx, response)

	// Get customer information
	customer, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		return nil, err
	}
	response.WithCustomer(&dto.CustomerResponse{Customer: customer})

	return response, nil
}

func (s *invoiceService) GetInternalPreviewInvoice(ctx context.Context, req dto.GetPreviewInvoiceRequest) (*dto.InvoiceResponse, error) {
	billingService := NewBillingService(s.ServiceParams)

	sub, _, err := s.SubRepo.GetWithLineItems(ctx, req.SubscriptionID)
	if err != nil {
		return nil, err
	}

	if req.PeriodStart == nil {
		req.PeriodStart = &sub.CurrentPeriodStart
	}

	if req.PeriodEnd == nil {
		req.PeriodEnd = &sub.CurrentPeriodEnd
	}

	// Prepare invoice request using billing service with the internal preview reference point
	invReq, err := billingService.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription:   sub,
		PeriodStart:    *req.PeriodStart,
		PeriodEnd:      *req.PeriodEnd,
		ReferencePoint: types.ReferencePointInternalPreview,
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "prepared invoice request for internal preview",
		"invoice_request", invReq)

	if req.HideZeroChargesLineItems {
		invReq.LineItems = lo.Filter(invReq.LineItems, func(item dto.CreateInvoiceLineItemRequest, _ int) bool {
			return !item.Amount.IsZero() || item.Metadata[metadataKeySubscriptionEntitlementGrantAllowance] != ""
		})
	}

	if err := s.setLineProducts(ctx, invReq.LineItems); err != nil {
		return nil, err
	}

	// Create a draft invoice object for preview; ToInvoice does not resolve discounts or tax
	inv, err := invReq.ToInvoice(ctx)
	if err != nil {
		return nil, err
	}

	// Coupons first: discounts apply before tax, and the tax step below reads inv.TotalDiscount.
	couponApplications, err := s.applyPreviewCoupons(ctx, inv, invReq)
	if err != nil {
		return nil, err
	}

	// Coupons ran in the subscription's currency; a real invoice is fiat from here on,
	// so tax is computed on the same amounts finalization would use.
	if err := s.projectPreviewToFiat(ctx, inv); err != nil {
		return nil, err
	}

	// Calculate, never apply: applying writes a tax_applied record per rate, and this
	// invoice is never created.
	taxes := s.previewTax(ctx, inv, invReq.PreparedTaxRates)

	// Create preview response
	response := dto.NewInvoiceResponse(inv)
	response.WithTaxes(taxes)
	if len(couponApplications) > 0 {
		response.CouponApplications = couponApplications
	}
	s.formatInvoicesForDisplay(ctx, response)

	// Get customer information
	customer, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		return nil, err
	}
	response.WithCustomer(&dto.CustomerResponse{Customer: customer})

	return response, nil
}

func (s *invoiceService) GetCustomerInvoiceSummary(ctx context.Context, customerID, currency string) (*dto.CustomerInvoiceSummary, error) {
	s.Logger.Debug(ctx, "getting customer invoice summary",
		"customer_id", customerID,
		"currency", currency,
	)

	// Get all non-voided invoices for the customer
	filter := types.NewNoLimitInvoiceFilter()
	filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	filter.CustomerID = customerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft, types.InvoiceStatusFinalized}

	invoicesResp, err := s.ListInvoices(ctx, filter)
	if err != nil {
		return nil, err
	}

	filter.CustomerID = "" // clear customer id to get all invoices
	filter.SubscriptionCustomerIDs = []string{customerID}
	invoicesInvoicedToParent, err := s.ListInvoices(ctx, filter)
	if err != nil {
		return nil, err
	}

	merged := append(invoicesResp.Items, invoicesInvoicedToParent.Items...)
	// The same invoice can match both direct CustomerID and SubscriptionCustomerIDs (e.g. parent
	// billing); count each invoice once.
	mergedInvoices := lo.UniqBy(merged, func(inv *dto.InvoiceResponse) string { return inv.ID })

	summary := &dto.CustomerInvoiceSummary{
		CustomerID:          customerID,
		Currency:            currency,
		TotalRevenueAmount:  decimal.Zero,
		TotalUnpaidAmount:   decimal.Zero,
		TotalOverdueAmount:  decimal.Zero,
		TotalInvoiceCount:   0,
		UnpaidInvoiceCount:  0,
		OverdueInvoiceCount: 0,
		UnpaidUsageCharges:  decimal.Zero,
		UnpaidFixedCharges:  decimal.Zero,
	}

	now := clock.Now()

	// Process each invoice
	for _, inv := range mergedInvoices {
		// Skip invoices with different currency
		if !types.IsMatchingCurrency(inv.Currency, currency) {
			continue
		}

		summary.TotalRevenueAmount = summary.TotalRevenueAmount.Add(inv.AmountDue)
		summary.TotalInvoiceCount++

		// Skip paid and void invoices
		if inv.PaymentStatus == types.PaymentStatusSucceeded {
			continue
		}

		summary.TotalUnpaidAmount = summary.TotalUnpaidAmount.Add(inv.AmountRemaining)
		summary.UnpaidInvoiceCount++

		// Check if invoice is overdue
		if types.IsOverdue(inv.DueDate, now) {
			summary.TotalOverdueAmount = summary.TotalOverdueAmount.Add(inv.AmountRemaining)
			summary.OverdueInvoiceCount++

			// Publish webhook event
			s.publishSystemEvent(ctx, types.WebhookEventInvoicePaymentOverdue, inv.ID)
		}

		// Split charges by type
		for _, item := range inv.LineItems {
			if lo.FromPtr(item.PriceType) == string(types.PRICE_TYPE_USAGE) {
				summary.UnpaidUsageCharges = summary.UnpaidUsageCharges.Add(item.Amount)
			} else {
				summary.UnpaidFixedCharges = summary.UnpaidFixedCharges.Add(item.Amount)
			}
		}
	}

	s.Logger.Debug(ctx, "customer invoice summary calculated",
		"customer_id", customerID,
		"currency", currency,
		"total_revenue", summary.TotalRevenueAmount,
		"total_unpaid", summary.TotalUnpaidAmount,
		"total_overdue", summary.TotalOverdueAmount,
		"total_invoice_count", summary.TotalInvoiceCount,
		"unpaid_invoice_count", summary.UnpaidInvoiceCount,
		"overdue_invoice_count", summary.OverdueInvoiceCount,
		"unpaid_usage_charges", summary.UnpaidUsageCharges,
		"unpaid_fixed_charges", summary.UnpaidFixedCharges,
	)

	return summary, nil
}

func (s *invoiceService) GetUnpaidInvoicesToBePaid(ctx context.Context, req dto.GetUnpaidInvoicesToBePaidRequest) (*dto.GetUnpaidInvoicesToBePaidResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	unpaidInvoices := make([]*dto.InvoiceResponse, 0)
	currentPeriodCredits := make(map[string]decimal.Decimal)
	unpaidAmount := decimal.Zero
	unpaidUsageCharges := decimal.Zero
	unpaidFixedCharges := decimal.Zero
	totalInvoiceAmountPaid := decimal.Zero

	// Include both Draft and Finalized invoices. With the draft-first flow and
	// finalization delay, computed drafts already have committed charges (credits applied,
	// line items populated). Excluding them would overstate the wallet's available balance.
	// Empty/uncomputed drafts are harmless — they have zero AmountRemaining and are
	// skipped by the AmountRemaining.IsZero() check below.
	filter := types.NewNoLimitInvoiceFilter()
	filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	filter.CustomerID = req.CustomerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft, types.InvoiceStatusFinalized}
	// Same newest-page limit as ListInvoices.
	filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)

	invoices, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	for _, record := range invoices {
		inv := dto.NewInvoiceResponse(record)

		// A custom-currency invoice also matches a wallet in that custom currency.
		inCustomCurrency := inv.CustomCurrency != nil && types.IsMatchingCurrency(inv.CustomCurrency.Code, req.Currency)
		matchesCurrency := inCustomCurrency || types.IsMatchingCurrency(inv.Currency, req.Currency)

		// The caller counts this period's usage live, so skip its draft (also between period end and
		// rollover) and report the credits applied to it for netting.
		if isCurrentPeriodDraft(inv, req.CurrentPeriodStarts) {
			if matchesCurrency && inv.TotalPrepaidCreditsApplied.IsPositive() {
				applied := inv.TotalPrepaidCreditsApplied
				if inCustomCurrency {
					applied = inv.CustomCurrency.TotalPrepaidCreditsApplied
				}
				currentPeriodCredits[*inv.SubscriptionID] = currentPeriodCredits[*inv.SubscriptionID].Add(applied)
			}
			continue
		}

		// Skip draft invoices whose billing period hasn't ended yet —
		// their charges are not yet due and should not reduce wallet balance.
		if inv.InvoiceStatus == types.InvoiceStatusDraft && inv.PeriodEnd != nil && inv.PeriodEnd.After(clock.Now()) {
			continue
		}

		if !matchesCurrency {
			continue
		}

		// An uncomputed past draft has zero AmountRemaining and would be skipped, overstating the
		// balance. Computed only here, after the skips above, so a read never computes a draft it drops.
		if inv.InvoiceStatus == types.InvoiceStatusDraft && inv.LastComputedAt == nil {
			computedInv, _, computeErr := s.ComputeInvoice(ctx, inv.ID, nil)
			if computeErr != nil {
				s.Logger.Error(ctx, "failed to compute draft invoice for wallet balance",
					"invoice_id", inv.ID, "error", computeErr)
				continue
			}
			inv = dto.NewInvoiceResponse(computedInv)
		}

		if inv.AmountRemaining.IsZero() {
			continue
		}

		// Skip paid and void invoices
		if inv.PaymentStatus == types.PaymentStatusSucceeded {
			continue
		}

		unpaidInvoices = append(unpaidInvoices, inv)

		remaining, paid := inv.AmountRemaining, inv.AmountPaid
		if inCustomCurrency {
			// Restated from the invoice, not read off the denomination: credit notes and
			// external discounts reduce amount_due and amount_remaining after finalization
			// without touching the denomination, so its amount_due can be stale.
			remaining = inv.CustomCurrency.FromFiat(inv.AmountRemaining)
			paid = inv.CustomCurrency.FromFiat(inv.AmountPaid)
		}
		unpaidAmount = unpaidAmount.Add(remaining)
		totalInvoiceAmountPaid = totalInvoiceAmountPaid.Add(paid)

		invUsageCharges, creditsOnLines := decimal.Zero, decimal.Zero
		for _, item := range inv.LineItems {
			denomination := item.Denomination()
			if lo.FromPtr(item.PriceType) == string(types.PRICE_TYPE_USAGE) {
				invUsageCharges = invUsageCharges.Add(denomination.Amount).Sub(denomination.PrepaidCreditsApplied).Sub(denomination.LineItemDiscount)
				creditsOnLines = creditsOnLines.Add(denomination.PrepaidCreditsApplied)
			} else {
				unpaidFixedCharges = unpaidFixedCharges.Add(denomination.Amount)
			}
		}
		// A draft carries credits applied at expiry only at invoice level until finalization places
		// them on the lines; subtract the part not on the lines yet.
		appliedCredits := inv.TotalPrepaidCreditsApplied
		if inCustomCurrency {
			appliedCredits = inv.CustomCurrency.TotalPrepaidCreditsApplied
		}
		if notOnLines := appliedCredits.Sub(creditsOnLines); notOnLines.IsPositive() {
			invUsageCharges = invUsageCharges.Sub(notOnLines)
		}
		// Net-negative usage on one invoice is not wallet credit.
		unpaidUsageCharges = unpaidUsageCharges.Add(decimal.Max(invUsageCharges, decimal.Zero))
	}

	return &dto.GetUnpaidInvoicesToBePaidResponse{
		Invoices:                    unpaidInvoices,
		TotalUnpaidAmount:           unpaidAmount,
		TotalUnpaidUsageCharges:     unpaidUsageCharges,
		TotalUnpaidFixedCharges:     unpaidFixedCharges,
		TotalPaidInvoiceAmount:      totalInvoiceAmountPaid,
		CurrentPeriodCreditsApplied: currentPeriodCredits,
	}, nil
}

// isCurrentPeriodDraft reports whether inv is the draft for the period starting at its
// subscription's entry in currentPeriodStarts.
func isCurrentPeriodDraft(inv *dto.InvoiceResponse, currentPeriodStarts map[string]time.Time) bool {
	if inv.InvoiceStatus != types.InvoiceStatusDraft || inv.SubscriptionID == nil || inv.PeriodStart == nil ||
		inv.BillingReason != string(types.InvoiceBillingReasonSubscriptionCycle) {
		return false
	}
	start, ok := currentPeriodStarts[*inv.SubscriptionID]
	return ok && inv.PeriodStart.Equal(start)
}

func (s *invoiceService) GetCustomerMultiCurrencyInvoiceSummary(ctx context.Context, customerID string) (*dto.CustomerMultiCurrencyInvoiceSummary, error) {
	subscriptionFilter := types.NewNoLimitSubscriptionFilter()
	subscriptionFilter.CustomerID = customerID
	subscriptionFilter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	subscriptionFilter.SubscriptionStatusNotIn = []types.SubscriptionStatus{types.SubscriptionStatusCancelled}

	subs, err := s.SubRepo.List(ctx, subscriptionFilter)
	if err != nil {
		return nil, err
	}

	currencies := make([]string, 0, len(subs))
	for _, sub := range subs {
		currencies = append(currencies, sub.Currency)

	}
	currencies = lo.Uniq(currencies)

	if len(currencies) == 0 {
		return &dto.CustomerMultiCurrencyInvoiceSummary{
			CustomerID: customerID,
			Summaries:  []*dto.CustomerInvoiceSummary{},
		}, nil
	}

	defaultCurrency := currencies[0] // fallback to first currency

	summaries := make([]*dto.CustomerInvoiceSummary, 0, len(currencies))
	for _, currency := range currencies {
		summary, err := s.GetCustomerInvoiceSummary(ctx, customerID, currency)
		if err != nil {
			s.Logger.Error(ctx, "failed to get customer invoice summary",
				"error", err,
				"customer_id", customerID,
				"currency", currency)
			continue
		}

		summaries = append(summaries, summary)
	}

	return &dto.CustomerMultiCurrencyInvoiceSummary{
		CustomerID:      customerID,
		DefaultCurrency: defaultCurrency,
		Summaries:       summaries,
	}, nil
}

func (s *invoiceService) validatePaymentStatusTransition(from, to types.PaymentStatus) error {
	// Define allowed transitions
	allowedTransitions := map[types.PaymentStatus][]types.PaymentStatus{
		types.PaymentStatusPending: {
			types.PaymentStatusPending,
			types.PaymentStatusSucceeded,
			types.PaymentStatusOverpaid,
			types.PaymentStatusFailed,
		},
		types.PaymentStatusSucceeded: {
			types.PaymentStatusSucceeded,
			types.PaymentStatusOverpaid,
		},
		types.PaymentStatusOverpaid: {
			types.PaymentStatusOverpaid,
		},
		types.PaymentStatusFailed: {
			types.PaymentStatusPending,
			types.PaymentStatusFailed,
			types.PaymentStatusSucceeded,
			types.PaymentStatusOverpaid,
		},
	}

	allowed, ok := allowedTransitions[from]
	if !ok {
		return ierr.NewError("invalid current payment status").
			WithHintf("invalid current payment status: %s", from).
			WithReportableDetails(map[string]any{
				"allowed_statuses": allowedTransitions[from],
			}).
			Mark(ierr.ErrValidation)
	}

	for _, status := range allowed {
		if status == to {
			return nil
		}
	}

	return ierr.NewError("invalid payment status transition").
		WithHintf("invalid payment status transition from %s to %s", from, to).
		WithReportableDetails(map[string]any{
			"allowed_statuses": allowedTransitions[from],
		}).
		Mark(ierr.ErrValidation)
}

// AttemptPayment attempts to pay an invoice using available wallets
func (s *invoiceService) AttemptPayment(ctx context.Context, id string) error {

	// Get invoice
	inv, err := s.InvoiceRepo.Get(ctx, id)
	if err != nil {
		return err
	}
	if inv.InvoiceStatus == types.InvoiceStatusSkipped {
		return nil // No-op for zero-dollar skipped invoices
	}

	// A payment must only be attempted against a finalized invoice: finalization
	// is what applies credits, tax, and discounts. The subscription payment path
	// below does not re-check this, so a DRAFT subscription invoice would
	// otherwise be charged pre-finalization (the non-subscription path already
	// enforces the same rule). Internal subscription-creation/renewal flows that
	// legitimately process a DRAFT invoice call attemptPaymentForSubscriptionInvoice
	// directly and do not go through this entry point.
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		return ierr.NewError("invoice must be finalized").
			WithHint("Invoice must be finalized before attempting payment").
			WithReportableDetails(map[string]any{
				"invoice_id":     inv.ID,
				"invoice_status": inv.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// Use the new payment function with nil parameters to use subscription defaults
	return s.attemptPaymentForSubscriptionInvoice(ctx, inv, nil, nil, types.InvoiceFlowManual)
}

func (s *invoiceService) attemptPaymentForSubscriptionInvoice(ctx context.Context, inv *invoice.Invoice, paymentParams *dto.PaymentParameters, sub *subscription.Subscription, flowType types.InvoiceFlowType) error {
	// Get subscription to access payment settings if not provided
	if sub == nil && inv.SubscriptionID != nil {
		var err error
		sub, err = s.SubRepo.Get(ctx, *inv.SubscriptionID)
		if err != nil {
			s.Logger.Error(ctx, "failed to get subscription for payment processing",
				"error", err,
				"subscription_id", *inv.SubscriptionID,
				"invoice_id", inv.ID)
			return err
		}
	}

	// Trial-start invoices are always $0 — skip the normal payment pipeline entirely.
	// charge_automatically: mark succeeded immediately (payment method is on file but nothing to collect).
	// send_invoice: leave PENDING so the finalized invoice syncs to downstream integrations
	// (Stripe, Paddle, etc.) and triggers their card-capture checkout flow.
	// Subscription stays TRIALING in both cases.
	if inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionTrialStart) {
		if sub != nil && types.CollectionMethod(sub.CollectionMethod) == types.CollectionMethodChargeAutomatically {
			zero := decimal.Zero
			return s.UpdatePaymentStatus(ctx, inv.ID, types.PaymentStatusSucceeded, &zero)
		}
		// send_invoice: invoice stays PENDING — nothing more to do.
		return nil
	}

	// An entity without a gateway connection finds none below, so only wallets pay.
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	// If Stripe outbound invoice sync is enabled for this tenant/environment,
	// skip automatic payment and let Stripe/record-payment flows be the source of truth.
	conn, connErr := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderStripe)
	if connErr == nil && conn != nil && conn.IsInvoiceOutboundEnabled() {
		s.Logger.Info(ctx, "stripe invoice sync enabled, skipping automatic payment processing",
			"invoice_id", inv.ID,
			"subscription_id", lo.FromPtr(inv.SubscriptionID),
			"flow_type", flowType)
		return nil
	}

	// Fallback guard: if mapping already exists in Stripe, also skip automatic payment.
	stripeIntegration, err := s.IntegrationFactory.GetStripeIntegration(ctx)
	if err == nil && stripeIntegration.InvoiceSyncSvc.IsInvoiceSyncedToStripe(ctx, inv.ID) {
		s.Logger.Info(ctx, "invoice is synced to Stripe, skipping automatic payment processing",
			"invoice_id", inv.ID,
			"subscription_id", lo.FromPtr(inv.SubscriptionID),
			"flow_type", flowType)
		return nil
	}

	// Use parameters if provided, otherwise get from subscription
	var finalPaymentBehavior types.PaymentBehavior

	if paymentParams != nil && paymentParams.PaymentBehavior != nil {
		finalPaymentBehavior = *paymentParams.PaymentBehavior
	} else if sub != nil {
		finalPaymentBehavior = types.PaymentBehavior(sub.PaymentBehavior)
	} else {
		finalPaymentBehavior = types.PaymentBehaviorDefaultActive // default
	}

	// Handle payment based on collection method and payment behavior
	if sub != nil {
		paymentProcessor := NewSubscriptionPaymentProcessor(&s.ServiceParams)

		// Create invoice response for payment processing
		invoiceResponse := &dto.InvoiceResponse{
			Invoice: lo.FromPtr(inv),
		}

		// Delegate all payment behavior handling to the payment processor
		err := paymentProcessor.HandlePaymentBehavior(ctx, sub, invoiceResponse, finalPaymentBehavior, flowType)
		NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)
		if err != nil {
			s.Logger.Error(ctx, "failed to process payment for subscription invoice",
				"error", err.Error(),
				"invoice_id", inv.ID,
				"subscription_id", sub.ID,
				"flow_type", flowType)

			// For subscription creation flow, apply full payment behavior logic
			if flowType == types.InvoiceFlowSubscriptionCreation {
				// For error_if_incomplete behavior, payment failure should block invoice processing
				shouldReturnError := false
				if paymentParams != nil && paymentParams.PaymentBehavior != nil &&
					*paymentParams.PaymentBehavior == types.PaymentBehaviorErrorIfIncomplete {
					shouldReturnError = true
				} else if sub.PaymentBehavior == string(types.PaymentBehaviorErrorIfIncomplete) {
					shouldReturnError = true
				}

				if shouldReturnError {
					return err
				}
			}

			// For renewal flows (InvoiceFlowRenewal), manual flows, or cancel flows, payment failure is not a blocker
			// The invoice will remain in pending state and can be retried later
			s.Logger.Info(ctx, "payment failed but continuing with invoice processing for flow type",
				"invoice_id", inv.ID,
				"subscription_id", sub.ID,
				"flow_type", flowType,
				"error", err.Error())
		}
	} else if inv.AmountDue.GreaterThan(decimal.Zero) {
		// For non-subscription invoices, validate and use credits payment logic
		// Validate invoice status
		if inv.InvoiceStatus != types.InvoiceStatusFinalized {
			return ierr.NewError("invoice must be finalized").
				WithHint("Invoice must be finalized before attempting payment").
				Mark(ierr.ErrValidation)
		}

		// Validate payment status
		if inv.PaymentStatus == types.PaymentStatusSucceeded {
			return ierr.NewError("invoice is already paid by payment status").
				WithHint("Invoice is already paid").
				WithReportableDetails(map[string]any{
					"invoice_id":     inv.ID,
					"payment_status": inv.PaymentStatus,
				}).
				Mark(ierr.ErrInvalidOperation)
		}

		// Check if there's any amount remaining to pay
		if inv.AmountRemaining.LessThanOrEqual(decimal.Zero) {
			return ierr.NewError("invoice has no remaining amount to pay").
				WithHint("Invoice has no remaining amount to pay").
				Mark(ierr.ErrValidation)
		}

		// Use credits payment logic
		paymentProcessor := NewSubscriptionPaymentProcessor(&s.ServiceParams)

		// Create invoice response for payment processing
		invoiceResponse := &dto.InvoiceResponse{
			Invoice: lo.FromPtr(inv),
		}

		amountPaid := paymentProcessor.ProcessCreditsPaymentForInvoice(ctx, invoiceResponse, nil)
		if amountPaid.GreaterThan(decimal.Zero) {
			s.Logger.Info(ctx, "credits payment successful for non-subscription invoice",
				"invoice_id", inv.ID,
				"amount_paid", amountPaid)
		} else {
			s.Logger.Info(ctx, "no credits payment made for non-subscription invoice",
				"invoice_id", inv.ID,
				"amount_due", inv.AmountDue)
		}
	}

	return nil
}

func (s *invoiceService) GetInvoicePDFUrl(ctx context.Context, req dto.InvoicePDFRequest) (string, error) {
	inv, err := s.InvoiceRepo.Get(ctx, req.InvoiceID)
	if err != nil {
		return "", err
	}

	src, err := s.pdfSource(ctx, inv, req.ForceGenerate)
	if err != nil {
		return "", err
	}
	if src.url != "" {
		return src.url, nil
	}
	return src.store.PresignGet(ctx, src.key, src.presignExpiry)
}

// invoicePDFSource is where an invoice's PDF lives: a link from the invoice or its billing
// provider, or Flexprice's stored copy at key (data is set when it was just rendered).
type invoicePDFSource struct {
	url           string
	store         storage.Storage
	key           string
	presignExpiry time.Duration
	data          []byte
}

// pdfSource resolves the invoice's PDF in order: its own link, its billing provider's, then
// Flexprice's stored copy, rendered and uploaded only when missing or forced.
func (s *invoiceService) pdfSource(ctx context.Context, inv *invoice.Invoice, forceGenerate bool) (*invoicePDFSource, error) {
	if url := lo.FromPtr(inv.InvoicePDFURL); url != "" {
		return &invoicePDFSource{url: url}, nil
	}

	if url, err := s.billingProviderPDFURL(ctx, inv.ID); err == nil && url != "" {
		return &invoicePDFSource{url: url}, nil
	}

	store, err := s.StorageResolver.ForPlatform(ctx, storage.PurposeInvoice)
	if err != nil {
		return nil, err
	}

	bc, err := s.StorageResolver.BucketConfigFor(storage.PurposeInvoice)
	if err != nil {
		return nil, err
	}

	presignExpiry, parseErr := time.ParseDuration(bc.PresignExpiryDuration)
	if parseErr != nil {
		return nil, ierr.WithError(parseErr).
			WithHint("Invalid invoice PDF presign expiry duration").
			Mark(ierr.ErrValidation)
	}

	src := &invoicePDFSource{
		store:         store,
		key:           storage.ObjectKey(bc.KeyPrefix, "", fmt.Sprintf("%s/%s", inv.TenantID, inv.ID), "pdf", false),
		presignExpiry: presignExpiry,
	}

	if !forceGenerate {
		exists, err := store.Exists(ctx, src.key)
		if err != nil {
			return nil, err
		}
		if exists {
			return src, nil
		}
	}

	src.data, err = s.renderStoredInvoicePDF(ctx, inv.ID)
	if err != nil {
		return nil, err
	}

	_, err = store.Upload(ctx, &storage.UploadRequest{
		Key:    src.key,
		Data:   src.data,
		Format: storage.UploadFormatPDF,
	})
	if err != nil {
		return nil, err
	}
	return src, nil
}

// billingProviderPDFURL returns the enabled billing provider's own rendering of
// this invoice, or "" when none applies. The first connection with outbound
// invoice sync enabled wins.
func (s *invoiceService) billingProviderPDFURL(ctx context.Context, invoiceID string) (string, error) {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, invoiceID)
	if err != nil {
		return "", err
	}

	providers, err := NewBillingProviderResolver(s.ServiceParams).ListProviders(ctx)
	if err != nil || len(providers) == 0 {
		return "", err
	}

	provider := providers[0].Provider
	url, err := s.providerInvoicePDFURL(ctx, provider, invoiceID)
	if err != nil {
		s.Logger.Info(ctx, "billing provider has no pdf for this invoice, rendering our own",
			"provider", provider, "invoice_id", invoiceID, "reason", err.Error())
		return "", nil
	}
	return url, nil
}

// voidInvoiceOnProviders voids the invoice's synced copy at each billing provider in scope. Failures are logged: the void already stands.
func (s *invoiceService) voidInvoiceOnProviders(ctx context.Context, invoiceID string) {
	if s.ConnectionRepo == nil {
		return
	}
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, invoiceID)
	if err != nil {
		s.Logger.Error(ctx, "failed to scope invoice for provider void", "error", err, "invoice_id", invoiceID)
		return
	}
	providers, err := NewBillingProviderResolver(s.ServiceParams).ListProviders(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to list billing providers for void", "error", err, "invoice_id", invoiceID)
		return
	}

	for _, p := range providers {
		voided, err := s.providerVoidInvoice(ctx, p.Provider, invoiceID)
		if ierr.IsNotImplemented(err) {
			continue
		}
		if err != nil {
			s.Logger.Error(ctx, "failed to void invoice on provider", "error", err, "invoice_id", invoiceID, "provider", p.Provider)
			continue
		}
		if !voided {
			s.Logger.Info(ctx, "provider invoice is already paid, left unvoided", "invoice_id", invoiceID, "provider", p.Provider)
		}
	}
}

// providerVoidInvoice voids the provider's copy of the invoice; false means the provider already has it paid.
func (s *invoiceService) providerVoidInvoice(ctx context.Context, provider types.SecretProvider, invoiceID string) (bool, error) {
	switch provider {
	case types.SecretProviderStripe:
		integration, err := s.IntegrationFactory.GetStripeIntegration(ctx)
		if err != nil {
			return false, err
		}

		return integration.InvoiceSyncSvc.VoidInvoice(ctx, invoiceID)
	default:
		return false, ierr.NewErrorf("provider %s cannot void invoices", provider).
			WithHint("This provider has no invoice void").
			WithReportableDetails(map[string]any{"provider": provider, "invoice_id": invoiceID}).
			Mark(ierr.ErrNotImplemented)
	}
}

func (s *invoiceService) providerInvoicePDFURL(ctx context.Context, provider types.SecretProvider, invoiceID string) (string, error) {
	switch provider {
	case types.SecretProviderChargebee:
		integration, err := s.IntegrationFactory.GetChargebeeIntegration(ctx)
		if err != nil {
			return "", err
		}

		return integration.InvoiceSvc.GetInvoicePDFURL(ctx, invoiceID)
	case types.SecretProviderStripe:
		integration, err := s.IntegrationFactory.GetStripeIntegration(ctx)
		if err != nil {
			return "", err
		}

		return integration.InvoiceSyncSvc.GetInvoicePDFURL(ctx, invoiceID)
	default:
		return "", ierr.NewErrorf("provider %s cannot serve invoice PDFs", provider).
			WithHint("This provider has no on-demand invoice PDF").
			WithReportableDetails(map[string]any{"provider": provider, "invoice_id": invoiceID}).
			Mark(ierr.ErrNotImplemented)
	}
}

// GetInvoicePDF renders the PDF without storing it, so a failed branding read only costs this
// copy its logo.
func (s *invoiceService) GetInvoicePDF(ctx context.Context, req dto.InvoicePDFRequest) ([]byte, error) {
	data, templateName, inv, err := s.invoicePDFData(ctx, req.InvoiceID)
	if err != nil {
		return nil, err
	}

	data.Logo, data.Icon, err = s.brandingImagesForPDF(ctx, inv)
	if err != nil {
		s.Logger.Error(ctx, "branding unavailable, rendering invoice pdf without it", "error", err, "invoice_id", inv.ID)
	}
	return s.PDFGenerator.RenderInvoicePdf(ctx, data, lo.ToPtr(templateName))
}

// renderStoredInvoicePDF renders the copy pdfSource stores. That copy is never re-rendered, so a
// failed branding read fails the render and the next request retries.
func (s *invoiceService) renderStoredInvoicePDF(ctx context.Context, invoiceID string) ([]byte, error) {
	data, templateName, inv, err := s.invoicePDFData(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	data.Logo, data.Icon, err = s.brandingImagesForPDF(ctx, inv)
	if err != nil {
		return nil, err
	}
	return s.PDFGenerator.RenderInvoicePdf(ctx, data, lo.ToPtr(templateName))
}

// invoicePDFData gathers everything the PDF shows except the issuer's images.
func (s *invoiceService) invoicePDFData(ctx context.Context, invoiceID string) (*pdf.InvoiceData, types.TemplateName, *invoice.Invoice, error) {
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	pdfConfig, err := GetSetting[types.InvoicePDFConfig](
		settingsSvc,
		ctx,
		types.SettingKeyInvoicePDFConfig,
	)
	if err != nil {
		return nil, "", nil, err
	}

	breakdownReq := dto.GetInvoiceWithBreakdownRequest{ID: invoiceID, GroupBy: pdfConfig.GroupBy}
	if err := breakdownReq.Validate(); err != nil {
		return nil, "", nil, err
	}

	inv, err := s.GetInvoiceWithBreakdown(ctx, breakdownReq)
	if err != nil {
		return nil, "", nil, err
	}

	customer, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		return nil, "", nil, err
	}

	tenant, err := s.TenantRepo.GetByID(ctx, inv.TenantID)
	if err != nil {
		return nil, "", nil, err
	}

	data, err := s.getInvoiceDataForPDFGen(ctx, inv, customer, tenant)
	if err != nil {
		return nil, "", nil, err
	}
	return data, pdfConfig.TemplateName, &inv.Invoice, nil
}

// brandingImagesForPDF returns the invoice issuer's logo, else its icon.
func (s *invoiceService) brandingImagesForPDF(ctx context.Context, inv *invoice.Invoice) (logo, icon *pdf.Image, err error) {
	brand, err := s.GetInvoiceIssuerBranding(ctx, inv)
	if err != nil {
		return nil, nil, err
	}
	return pdfBrandingImages(ctx, s.ServiceParams, brand)
}

func (s *invoiceService) getInvoiceDataForPDFGen(
	ctx context.Context,
	inv *dto.InvoiceResponse,
	customer *customer.Customer,
	tenant *tenant.Tenant,
) (*pdf.InvoiceData, error) {
	invoiceNum := ""
	if inv.InvoiceNumber != nil {
		invoiceNum = *inv.InvoiceNumber
	}

	// Round to currency precision before converting to float64
	precision := types.GetCurrencyPrecision(inv.Currency)
	subtotal, _ := inv.Subtotal.Round(precision).Float64()
	totalDiscount, _ := inv.TotalDiscount.Round(precision).Float64()
	totalPrepaidCreditsApplied, _ := inv.TotalPrepaidCreditsApplied.Round(precision).Float64()
	totalTax, _ := inv.TotalTax.Round(precision).Float64()
	total, _ := inv.Total.Round(precision).Float64()
	amountPaid, _ := inv.AmountPaid.Round(precision).Float64()
	amountRemaining, _ := inv.AmountRemaining.Round(precision).Float64()

	// Read at render rather than stored: the rendered PDF is kept, so it freezes them itself.
	// A failure costs the invoice its tax numbers, not the invoice, so it is logged and the
	// document is produced without them.
	billerTaxIDs, customerTaxIDs, err := s.taxIdentifiersForPDF(ctx, inv.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "tax numbers could not be read, the invoice will render without them",
			"error", err,
			"invoice_id", inv.ID,
			"customer_id", inv.CustomerID)
	}

	billingEntity, err := s.GetInvoiceBillingEntity(ctx, &inv.Invoice)
	if err != nil {
		return nil, err
	}
	biller := tenant
	if billingEntity != nil {
		biller = billingEntityAsTenant(tenant, billingEntity)
	}

	// Convert to InvoiceData
	data := &pdf.InvoiceData{
		ID:                         inv.ID,
		InvoiceNumber:              invoiceNum,
		InvoiceStatus:              string(inv.InvoiceStatus),
		Currency:                   types.GetCurrencySymbol(inv.Currency),
		Precision:                  types.GetCurrencyPrecision(inv.Currency),
		AmountDue:                  total,
		Subtotal:                   subtotal,
		TotalDiscount:              totalDiscount,
		TotalPrepaidCreditsApplied: totalPrepaidCreditsApplied,
		TotalTax:                   totalTax,
		BillingReason:              inv.BillingReason,
		Notes:                      "",  // resolved from invoice metadata
		VAT:                        0.0, // resolved from invoice metadata
		Biller:                     s.getBillerInfo(biller, billerTaxIDs),
		PeriodStart:                pdf.CustomTime{Time: lo.FromPtr(inv.PeriodStart)},
		PeriodEnd:                  pdf.CustomTime{Time: lo.FromPtr(inv.PeriodEnd)},
		Recipient:                  s.getRecipientInfo(customer, customerTaxIDs),
		BillingPeriod:              lo.FromPtrOr(inv.BillingPeriod, ""),
		Description:                inv.Description,
		AmountPaid:                 amountPaid,
		AmountRemaining:            amountRemaining,
		PaymentStatus:              string(inv.PaymentStatus),
		InvoiceType:                string(inv.InvoiceType),
	}

	// Convert dates
	if inv.DueDate != nil {
		data.DueDate = pdf.CustomTime{Time: *inv.DueDate}
	}

	if inv.IssueDate != nil {
		data.IssuingDate = pdf.CustomTime{Time: *inv.IssueDate}
	} else if inv.FinalizedAt != nil {
		data.IssuingDate = pdf.CustomTime{Time: *inv.FinalizedAt}
	}

	// Parse metadata if available
	if inv.Metadata != nil {
		// Try to extract notes from metadata
		if notes, ok := inv.Metadata["notes"]; ok {
			data.Notes = notes
		}

		// PO number for templates that display it (e.g. cost_breakdown)
		if po, ok := inv.Metadata["po_number"]; ok {
			data.PONumber = po
		}

		// Try to extract VAT from metadata
		if vat, ok := inv.Metadata["vat"]; ok {
			vatValue, err := strconv.ParseFloat(vat, 64)
			if err != nil {
				return nil, ierr.WithError(err).WithHintf("failed to parse VAT %s", vat).Mark(ierr.ErrDatabase)
			}
			data.VAT = vatValue
		}
	}

	// Fall back to the customer's po_number when the invoice carries none; some
	// tenants record the PO on the customer record rather than per invoice.
	if data.PONumber == "" && customer != nil && customer.Metadata != nil {
		if po, ok := customer.Metadata["po_number"]; ok {
			data.PONumber = po
		}
	}

	// Prepare line items
	var lineItems []pdf.LineItemData

	// Batch fetch prices and groups to avoid N+1 queries
	var priceMap map[string]*domainPrice.Price
	var groupMap map[string]string // groupID -> groupName

	// Collect all price IDs
	priceIDs := make([]string, 0)
	for _, item := range inv.LineItems {
		if item.PriceID != nil && *item.PriceID != "" {
			priceIDs = append(priceIDs, *item.PriceID)
		}
	}

	// Batch fetch all prices
	if len(priceIDs) > 0 {
		prices, err := s.PriceRepo.ListByIDs(ctx, priceIDs)
		if err == nil {
			priceMap = make(map[string]*domainPrice.Price, len(prices))
			for _, p := range prices {
				priceMap[p.ID] = p
			}

			// Collect unique group IDs from prices
			groupIDs := make([]string, 0)
			for _, p := range prices {
				if p.GroupID != "" {
					groupIDs = append(groupIDs, p.GroupID)
				}
			}

			// Batch fetch all groups
			if len(groupIDs) > 0 {
				groupIDs = lo.Uniq(groupIDs)
				groupService := NewGroupService(s.ServiceParams)
				groupFilter := &types.GroupFilter{
					QueryFilter: types.NewNoLimitQueryFilter(),
					GroupIDs:    groupIDs,
				}
				groupsResponse, err := groupService.ListGroups(ctx, groupFilter)
				if err == nil && groupsResponse != nil {
					groupMap = make(map[string]string, len(groupsResponse.Items))
					for _, g := range groupsResponse.Items {
						groupMap[g.ID] = g.Name
					}
				}
			}
		}
	}

	priceIDByLineID := make(map[string]string, len(inv.LineItems))
	for _, item := range inv.LineItems {
		priceIDByLineID[item.ID] = lo.FromPtr(item.PriceID)
	}

	// Process line items - filter out zero-amount items for PDF
	for _, item := range inv.DisplayLineItems() {
		// Skip line items with zero amount for PDF generation
		if item.Amount.IsZero() {
			s.Logger.Debug(ctx, "skipping zero-amount line item for PDF",
				"line_item_id", item.ID,
				"plan_display_name", lo.FromPtrOr(item.PlanDisplayName, ""),
				"amount", item.Amount.String())
			continue
		}

		planDisplayName := ""
		if item.PlanDisplayName != nil {
			planDisplayName = *item.PlanDisplayName
		}
		displayName := ""
		if item.DisplayName != nil {
			displayName = *item.DisplayName
		}

		// Round to currency precision before converting to float64
		precision := types.GetCurrencyPrecision(item.Currency)
		amount, _ := item.Amount.Round(precision).Float64()

		description := ""
		if item.Metadata != nil {
			if desc, ok := item.Metadata["description"]; ok {
				description = desc
			}
		}

		// Determine item type based on EntityType (source of truth)
		itemType := "subscription" // default fallback

		if item.EntityType != nil {
			switch *item.EntityType {
			case "addon":
				itemType = "addon"
			case "plan":
				itemType = "subscription"
			default:
				itemType = *item.EntityType
			}
		}

		// Get group name from batch-fetched maps. A combined row carries its latest line's id, so it
		// groups by that line's price even when the row itself has several.
		groupName := ""
		if price, ok := priceMap[priceIDByLineID[item.ID]]; ok && price != nil && price.GroupID != "" {
			if name, ok := groupMap[price.GroupID]; ok && name != "" {
				groupName = name
			}
		}

		lineItem := pdf.LineItemData{
			PlanDisplayName: planDisplayName,
			DisplayName:     displayName,
			Description:     description,
			Group:           groupName,
			Amount:          amount, // Keep original sign
			Quantity:        item.Quantity.InexactFloat64(),
			QuantityDisplay: item.QuantityDisplay,
			Currency:        types.GetCurrencySymbol(item.Currency),
			Type:            itemType,
		}

		if lineItem.PlanDisplayName == "" {
			lineItem.PlanDisplayName = lineItem.DisplayName
		}

		if item.PeriodStart != nil {
			lineItem.PeriodStart = pdf.CustomTime{Time: *item.PeriodStart}
		}
		if item.PeriodEnd != nil {
			lineItem.PeriodEnd = pdf.CustomTime{Time: *item.PeriodEnd}
		}

		if item.UsageBreakdown != nil {
			lineItem.UsageBreakdown = item.UsageBreakdown
		}

		lineItems = append(lineItems, lineItem)
	}

	// The template prints a heading when the group changes and none above ungrouped rows, so those go first.
	// A one-off invoice keeps the order its lines were added in.
	if inv.InvoiceType != types.InvoiceTypeOneOff {
		slices.SortStableFunc(lineItems, func(a, b pdf.LineItemData) int {
			return strings.Compare(a.Group, b.Group)
		})
	}

	// Line items contain only actual billable items (subscriptions, addons)
	// Taxes and discounts are shown in the summary section, not as line items

	data.LineItems = lineItems

	// Get applied taxes for detailed breakdown
	appliedTaxes, err := s.getAppliedTaxesForPDF(ctx, inv.ID)
	if err != nil {
		s.Logger.Info(context.Background(), "failed to get applied taxes for PDF", "error", err, "invoice_id", inv.ID)
		// Don't fail PDF generation, just skip applied taxes section
		appliedTaxes = []pdf.AppliedTaxData{}
	}
	data.AppliedTaxes = appliedTaxes

	// A reverse charge invoice is not compliant on a zero alone: it has to say that the
	// buyer accounts for the tax.
	if inv.TaxExemptionReasonCode != nil && inv.TaxExemptionReasonCode.RequiresReverseChargeStatement() {
		data.TaxNotice = types.ReverseChargeStatement
	}

	// No need to process usage breakdown here as it's already handled in LineItemData

	appliedDiscounts, err := s.getAppliedDiscountsForPDF(ctx, inv)
	if err != nil {
		s.Logger.Info(context.Background(), "failed to get applied discounts for PDF", "error", err, "invoice_id", inv.ID)
		// Don't fail PDF generation, just skip applied discounts section
		appliedDiscounts = []pdf.AppliedDiscountData{}
	}
	data.AppliedDiscounts = appliedDiscounts

	return data, nil
}

// taxIdentifiersForPDF asks the configured engine for both parties' registered tax numbers.
// The native engine holds none, so a natively taxed invoice renders without them.
func (s *invoiceService) taxIdentifiersForPDF(ctx context.Context, customerID string) ([]types.TaxIdentifier, []types.TaxIdentifier, error) {
	engine, err := NewTaxEngine(ctx, s.ServiceParams)
	if err != nil {
		return nil, nil, err
	}

	return engine.TaxIdentifiers(ctx, customerID)
}

func toPDFTaxIDs(taxIDs []types.TaxIdentifier) []pdf.TaxIDData {
	return lo.Map(taxIDs, func(id types.TaxIdentifier, _ int) pdf.TaxIDData {
		return pdf.TaxIDData{Type: id.Type, Value: id.Value}
	})
}

func (s *invoiceService) getRecipientInfo(c *customer.Customer, taxIDs []types.TaxIdentifier) *pdf.RecipientInfo {
	if c == nil {
		return nil
	}

	name := fmt.Sprintf("Customer %s", c.ID)
	if c.Name != "" {
		name = c.Name
	}

	result := &pdf.RecipientInfo{
		Name:    name,
		Address: pdf.AddressInfo{},
		TaxIDs:  toPDFTaxIDs(taxIDs),
	}

	if c.Email != "" {
		result.Email = c.Email
	}

	if c.AddressLine1 != "" {
		result.Address.Street = c.AddressLine1
	}
	if c.AddressLine2 != "" {
		result.Address.Street += "\n" + c.AddressLine2
	}
	if c.AddressCity != "" {
		result.Address.City = c.AddressCity
	}
	if c.AddressState != "" {
		result.Address.State = c.AddressState
	}
	if c.AddressPostalCode != "" {
		result.Address.PostalCode = c.AddressPostalCode
	}
	if c.AddressCountry != "" {
		result.Address.Country = c.AddressCountry
	}

	return result
}

func (s *invoiceService) getBillerInfo(t *tenant.Tenant, taxIDs []types.TaxIdentifier) *pdf.BillerInfo {
	if t == nil {
		return nil
	}

	billerInfo := pdf.BillerInfo{
		Name:    t.Name,
		Address: pdf.AddressInfo{},
		TaxIDs:  toPDFTaxIDs(taxIDs),
	}

	if t.BillingDetails != (tenant.TenantBillingDetails{}) {
		billingDetails := t.BillingDetails
		billerInfo.Email = billingDetails.Email
		// billerInfo.Website = billingDetails.Website //TODO: Add this
		billerInfo.HelpEmail = billingDetails.HelpEmail
		// billerInfo.PaymentInstructions = billingDetails.PaymentInstructions //TODO: Add this

		billerInfo.Address = pdf.AddressInfo{
			Street:     billingDetails.Address.FormatAddressLines(),
			City:       billingDetails.Address.City,
			PostalCode: billingDetails.Address.PostalCode,
			Country:    billingDetails.Address.Country,
			State:      billingDetails.Address.State,
		}
	}

	return &billerInfo
}

func (s *invoiceService) RecalculateInvoiceAmounts(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	// Validate invoice status
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		s.Logger.Info(ctx, "invoice is not finalized, skipping recalculation", "invoice_id", invoiceID)
		return nil
	}

	// Get all adjustment credit notes for the invoice
	filter := &types.CreditNoteFilter{
		InvoiceID:        inv.ID,
		CreditNoteStatus: []types.CreditNoteStatus{types.CreditNoteStatusFinalized},
		QueryFilter:      types.NewNoLimitPublishedQueryFilter(),
	}

	creditNotes, err := s.CreditNoteRepo.List(ctx, filter)
	if err != nil {
		return err
	}

	totalAdjustmentAmount := decimal.Zero
	totalRefundAmount := decimal.Zero
	for _, creditNote := range creditNotes {
		if creditNote.CreditNoteType == types.CreditNoteTypeRefund {
			totalRefundAmount = totalRefundAmount.Add(creditNote.TotalAmount)
		} else {
			totalAdjustmentAmount = totalAdjustmentAmount.Add(creditNote.TotalAmount)
		}
	}

	// Calculate total adjustment credits (with currency-aware rounding)
	inv.AdjustmentAmount = types.RoundToCurrencyPrecision(totalAdjustmentAmount, inv.Currency)
	inv.RefundedAmount = types.RoundToCurrencyPrecision(totalRefundAmount, inv.Currency)
	inv.AmountDue = types.RoundToCurrencyPrecision(inv.Total.Sub(inv.AdjustmentAmount), inv.Currency)

	remaining := inv.AmountDue.Sub(inv.AmountPaid)
	if remaining.IsPositive() {
		inv.AmountRemaining = types.RoundToCurrencyPrecision(remaining, inv.Currency)
	} else {
		inv.AmountRemaining = decimal.Zero
	}

	// Update the payment status if the invoice is fully paid
	if inv.AmountPaid.GreaterThan(inv.AmountDue) {
		inv.PaymentStatus = types.PaymentStatusOverpaid
	} else if inv.AmountRemaining.Equal(decimal.Zero) {
		s.Logger.Info(ctx, "invoice is fully paid, updating payment status to succeeded", "invoice_id", inv.ID)
		inv.PaymentStatus = types.PaymentStatusSucceeded
	}

	// Voiding an adjustment credit note can leave a settled invoice owing money again.
	if inv.AmountRemaining.IsPositive() && inv.PaymentStatus.IsSettled() {
		inv.PaymentStatus = types.PaymentStatusPending
	}

	if err := s.InvoiceRepo.Update(ctx, inv); err != nil {
		return err
	}

	return nil
}

func (s *invoiceService) publishSystemEvent(ctx context.Context, eventName types.WebhookEventName, invoiceID string) {
	publishInvoiceWebhook(ctx, s.ServiceParams, eventName, invoiceID)
}

// PublishInvoiceSyncWebhook reports a sync's final outcome; a success without a mapping was a skip.
func (s *invoiceService) PublishInvoiceSyncWebhook(ctx context.Context, invoiceID string, provider types.SecretProvider, syncErr string) {
	eventName := types.WebhookEventInvoiceSyncSuccess
	internal := &webhookDto.InternalInvoiceSyncEvent{
		InvoiceID: invoiceID,
		TenantID:  types.GetTenantID(ctx),
		Provider:  provider,
	}
	if syncErr != "" {
		eventName = types.WebhookEventInvoiceSyncFailed
		internal.Error = syncErr
	} else if !s.hasInvoiceMapping(ctx, invoiceID, provider) {
		return
	}

	event, err := types.NewWebhookEvent(eventName).
		WithIdentityFromContext(ctx).
		WithEntity(types.SystemEntityTypeInvoice, invoiceID).
		WithPayload(internal).
		Build()
	if err != nil {
		s.Logger.Error(ctx, "failed to build invoice sync webhook",
			"error", err,
			"invoice_id", invoiceID,
			"provider", provider)
		return
	}

	if err := s.WebhookPublisher.PublishWebhook(ctx, event); err != nil {
		s.Logger.Error(ctx, "failed to publish invoice sync webhook",
			"error", err,
			"event_name", eventName,
			"invoice_id", invoiceID,
			"provider", provider)
	}
}

// PublishInvoicePaymentFailed publishes invoice.payment.failed; the tenant comes from ctx.
func (s *invoiceService) PublishInvoicePaymentFailed(ctx context.Context, internal webhookDto.InternalInvoicePaymentFailedEvent) {
	internal.TenantID = types.GetTenantID(ctx)
	event, err := types.NewWebhookEvent(types.WebhookEventInvoicePaymentFailed).
		WithIdentityFromContext(ctx).
		WithEntity(types.SystemEntityTypeInvoice, internal.InvoiceID).
		WithPayload(internal).
		Build()
	if err != nil {
		s.Logger.Error(ctx, "failed to build invoice payment failed webhook",
			"error", err,
			"invoice_id", internal.InvoiceID,
			"provider", internal.Provider)
		return
	}

	if err := s.WebhookPublisher.PublishWebhook(ctx, event); err != nil {
		s.Logger.Error(ctx, "failed to publish invoice payment failed webhook",
			"error", err,
			"invoice_id", internal.InvoiceID,
			"provider", internal.Provider,
			"reason", internal.Reason)
	}
}

// hasInvoiceMapping tells a real sync from a skipped one; a lookup error counts as skipped.
func (s *invoiceService) hasInvoiceMapping(ctx context.Context, invoiceID string, provider types.SecretProvider) bool {
	filter := &types.EntityIntegrationMappingFilter{
		EntityID:      invoiceID,
		EntityType:    types.IntegrationEntityTypeInvoice,
		ProviderTypes: []string{string(provider)},
		QueryFilter:   types.NewDefaultQueryFilter(),
	}
	count, err := s.EntityIntegrationMappingRepo.Count(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "failed to check invoice mapping for sync webhook",
			"error", err,
			"invoice_id", invoiceID,
			"provider", provider)
		return false
	}
	return count > 0
}

// publishInvoiceWebhook publishes an invoice-payload system event. Package
// level so non-invoice services (e.g. the payment processor's auto-finalize)
// emit the identical event shape.
func publishInvoiceWebhook(ctx context.Context, params ServiceParams, eventName types.WebhookEventName, invoiceID string) {
	webhookPayload, err := json.Marshal(struct {
		InvoiceID string `json:"invoice_id"`
		TenantID  string `json:"tenant_id"`
	}{
		InvoiceID: invoiceID,
		TenantID:  types.GetTenantID(ctx),
	})

	if err != nil {
		params.Logger.Error(ctx, "failed to marshal webhook payload", "error", err)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventName,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeInvoice,
		EntityID:      invoiceID,
	}
	params.Logger.Info(ctx, "attempting to publish webhook event",
		"webhook_id", webhookEvent.ID,
		"event_name", eventName,
		"invoice_id", invoiceID,
		"tenant_id", webhookEvent.TenantID,
		"environment_id", webhookEvent.EnvironmentID,
	)

	if err := params.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		params.Logger.Error(ctx, "failed to publish webhook event",
			"error", err,
			"webhook_id", webhookEvent.ID,
			"event_name", eventName,
			"invoice_id", invoiceID,
		)
		return
	}

	params.Logger.Info(ctx, "webhook event published successfully",
		"webhook_id", webhookEvent.ID,
		"event_name", eventName,
		"invoice_id", invoiceID,
	)
}

// reconcileLineItems updates existing line items in-place when sub_line_item_id matches,
// inserts new ones, and archives unmatched old ones.
// Falls back to delete+create when existing items have no sub_line_item_id (pre-migration data).
// Credits/discounts are NOT applied here — call applyCreditsAndCouponsToInvoice after this returns.
func (s *invoiceService) reconcileLineItems(
	ctx context.Context,
	inv *invoice.Invoice,
	newLineItemReqs []dto.CreateInvoiceLineItemRequest,
) ([]*invoice.InvoiceLineItem, error) {
	if err := s.setLineProducts(ctx, newLineItemReqs); err != nil {
		return nil, err
	}

	existing := inv.LineItems

	// Determine whether any existing item has sub_line_item_id (update-in-place eligible)
	hasSubLineItemID := false
	for _, item := range existing {
		if item.SubscriptionLineItemID != nil {
			hasSubLineItemID = true
			break
		}
	}

	if !hasSubLineItemID || len(existing) == 0 {
		// Fallback path: delete+create (pre-migration data or empty invoice)
		if len(existing) > 0 {
			ids := make([]string, len(existing))
			for i, item := range existing {
				ids[i] = item.ID
			}
			if err := s.InvoiceRepo.RemoveLineItems(ctx, inv.ID, ids); err != nil {
				return nil, err
			}
		}
		newItems := make([]*invoice.InvoiceLineItem, len(newLineItemReqs))
		for i, req := range newLineItemReqs {
			newItems[i] = req.ToInvoiceLineItem(ctx, inv)
		}
		if len(newItems) > 0 {
			if err := s.InvoiceRepo.AddLineItems(ctx, inv.ID, newItems); err != nil {
				return nil, err
			}
		}
		return newItems, nil
	}

	// Update-in-place path.
	//
	// Multi-cadence fan-out (added by PR #2699) means one subscription line item
	// can produce N invoice line items in a single compute — one per sub-window
	// (e.g., a monthly price on a quarterly sub emits 3 monthly invoice lines,
	// each with a distinct [PeriodStart, PeriodEnd)). Keying reconcile by
	// SubscriptionLineItemID alone would collapse those N into 1 map entry
	// (last-write-wins), so re-runs would silently orphan the N-1 that never
	// got a chance to match — every recompute would then append fresh copies,
	// producing duplicate persisted lines. Key by (sub-line-item, window) to
	// give each fanned-out line item its own reconcile identity.
	type reconcileKey struct {
		SubLineItemID       string
		CommitmentID        string
		CommitmentKind      string
		BillingInstalmentID string
		PeriodStart         time.Time
		PeriodEnd           time.Time
	}
	// Commitment lines are keyed by commitment and line kind too: stacked commitments, overage and plain usage
	// share a subscription line item, and true-up or settlement lines have none. Instalment lines are
	// keyed by their instalment, since two instalments of a commitment can cover the same period.
	keyOf := func(item *invoice.InvoiceLineItem) (reconcileKey, bool) {
		if item.PeriodStart == nil || item.PeriodEnd == nil {
			return reconcileKey{}, false
		}

		k := reconcileKey{
			PeriodStart:    *item.PeriodStart,
			PeriodEnd:      *item.PeriodEnd,
			CommitmentKind: item.Metadata[types.MetadataKeyCommitmentLineKind],
		}
		if item.CommitmentID != nil {
			k.CommitmentID = *item.CommitmentID
			k.BillingInstalmentID = lo.FromPtr(item.BillingInstalmentID)
			k.SubLineItemID = lo.FromPtr(item.SubscriptionLineItemID)
			return k, true
		}

		if item.SubscriptionLineItemID == nil {
			return reconcileKey{}, false
		}
		k.SubLineItemID = *item.SubscriptionLineItemID
		return k, true
	}

	// Items missing PeriodStart/PeriodEnd (legacy pre-migration or hand-crafted) are silently ignored here
	// same contract as the pre-fan-out reconciler, which ignored items missing SubscriptionLineItemID. They stay in the DB untouched.
	// A key held twice keeps its last row; the others are archived.
	var toArchiveIDs []string
	existingByKey := make(map[reconcileKey]*invoice.InvoiceLineItem, len(existing))
	for _, item := range existing {
		k, ok := keyOf(item)
		if !ok {
			continue
		}
		if held, dup := existingByKey[k]; dup {
			toArchiveIDs = append(toArchiveIDs, held.ID)
		}
		existingByKey[k] = item
	}

	var toInsert []*invoice.InvoiceLineItem
	var toUpdate []*invoice.InvoiceLineItem

	for _, req := range newLineItemReqs {
		newItem := req.ToInvoiceLineItem(ctx, inv)
		k, ok := keyOf(newItem)
		if !ok {
			toInsert = append(toInsert, newItem)
			continue
		}
		if old, exists := existingByKey[k]; exists {
			// Replace the entire computed payload, then restore immutable identity/audit fields.
			// This ensures every field produced by ToInvoiceLineItem is refreshed (PriceID,
			// MeterID, PriceType, PeriodStart/End, display names, etc.) without requiring
			// this call-site to enumerate each mutable field individually.
			newItem.ID = old.ID
			newItem.BaseModel.TenantID = old.BaseModel.TenantID
			newItem.BaseModel.Status = old.BaseModel.Status
			newItem.BaseModel.CreatedAt = old.BaseModel.CreatedAt
			newItem.BaseModel.CreatedBy = old.BaseModel.CreatedBy
			// Reset credit/discount fields — reapplied by applyCreditsAndCouponsToInvoice
			newItem.PrepaidCreditsApplied = decimal.Zero
			newItem.LineItemDiscount = decimal.Zero
			newItem.InvoiceLevelDiscount = decimal.Zero
			toUpdate = append(toUpdate, newItem)
			delete(existingByKey, k)
		} else {
			toInsert = append(toInsert, newItem)
		}
	}

	// Archive old items that no longer appear in the new calculation.
	// An existing invoice line item whose key is not re-emitted by the fresh calculation gets archived.
	for _, item := range existingByKey {
		toArchiveIDs = append(toArchiveIDs, item.ID)
	}
	if len(toArchiveIDs) > 0 {
		if err := s.InvoiceRepo.RemoveLineItems(ctx, inv.ID, toArchiveIDs); err != nil {
			return nil, err
		}
	}

	// Update matched items in-place
	for _, item := range toUpdate {
		if err := s.InvoiceLineItemRepo.Update(ctx, item); err != nil {
			return nil, err
		}
	}

	// Insert brand-new items
	if len(toInsert) > 0 {
		if err := s.InvoiceRepo.AddLineItems(ctx, inv.ID, toInsert); err != nil {
			return nil, err
		}
	}

	result := make([]*invoice.InvoiceLineItem, 0, len(toUpdate)+len(toInsert))
	result = append(result, toUpdate...)
	result = append(result, toInsert...)
	return result, nil
}

// setLineProducts sets each computed line's product: the commitment's on a line that bills a commitment and no
// subscription line (true-up, instalment, settlement, cancellation fee), the price's on any other line with a price.
func (s *invoiceService) setLineProducts(ctx context.Context, reqs []dto.CreateInvoiceLineItemRequest) error {
	var priceIDs, commitmentIDs []string
	for _, req := range reqs {
		if req.CommitmentID != nil && req.SubscriptionLineItemID == nil {
			commitmentIDs = append(commitmentIDs, *req.CommitmentID)
			continue
		}
		if req.PriceID != nil {
			priceIDs = append(priceIDs, *req.PriceID)
		}
	}

	productByPriceID := map[string]string{}
	if len(priceIDs) > 0 {
		prices, err := s.PriceRepo.ListByIDs(ctx, lo.Uniq(priceIDs))
		if err != nil {
			return err
		}
		for _, p := range prices {
			productByPriceID[p.ID] = p.ProductID
		}
	}

	productByCommitmentID := map[string]string{}
	if len(commitmentIDs) > 0 {
		filter := commitment.NewNoLimitFilter()
		filter.IDs = lo.Uniq(commitmentIDs)
		commitments, err := s.CommitmentRepo.List(ctx, filter)
		if err != nil {
			return err
		}
		for _, c := range commitments {
			productByCommitmentID[c.ID] = lo.FromPtr(c.ProductID)
		}
	}

	for i, req := range reqs {
		productID := productByPriceID[lo.FromPtr(req.PriceID)]
		if req.CommitmentID != nil && req.SubscriptionLineItemID == nil {
			productID = productByCommitmentID[*req.CommitmentID]
		}
		reqs[i].ProductID = lo.EmptyableToPtr(productID)
	}
	return nil
}

// RecalculateInvoiceV2 recalculates a draft subscription invoice in-place (replaces line items, reapplies credits/coupons/taxes).
func (s *invoiceService) RecalculateInvoiceV2(ctx context.Context, id string, finalize bool) (*dto.InvoiceResponse, error) {
	s.Logger.Info(ctx, "recalculating invoice v2 (draft)", "invoice_id", id)

	// Get the invoice with its line items
	inv, err := s.getInvoiceWithLineItems(ctx, id)
	if err != nil {
		return nil, err
	}

	// Validate invoice is in draft state
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return nil, ierr.NewError("invoice is not in draft status").
			WithHint("Only draft invoices can be recalculated").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":     inv.ID,
				"current_status": inv.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// A converted checkout draft is frozen: recalculating would rate the subscription in the charge
	// currency onto a billing-currency invoice, and finalize would then skip conversion.
	if inv.FxConversion != nil {
		return nil, ierr.NewError("invoice has already been converted to the billing currency").
			WithHint("A converted draft cannot be recalculated; void it and issue a new one.").
			WithReportableDetails(map[string]interface{}{
				"invoice_id": inv.ID,
				"currency":   inv.Currency,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	// Validate this is a subscription invoice
	if inv.InvoiceType != types.InvoiceTypeSubscription || inv.SubscriptionID == nil {
		return nil, ierr.NewError("invoice is not a subscription invoice").
			WithHint("Only subscription invoices can be recalculated").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":   inv.ID,
				"invoice_type": inv.InvoiceType,
			}).
			Mark(ierr.ErrValidation)
	}

	// Validate period dates are available
	if inv.PeriodStart == nil || inv.PeriodEnd == nil {
		return nil, ierr.NewError("invoice period dates are missing").
			WithHint("Invoice must have period start and end dates for recalculation").
			Mark(ierr.ErrValidation)
	}

	// Get sub with line items
	sub, _, err := s.SubRepo.GetWithLineItems(ctx, *inv.SubscriptionID)
	if err != nil {
		return nil, err
	}

	// Start transaction to update invoice atomically
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// STEP 2: Call PrepareSubscriptionInvoiceRequest for fresh calculation.
		// Line items are reconciled after this call (update-in-place or delete+create).
		billingService := NewBillingService(s.ServiceParams)

		referencePoint := subscriptionReferencePoint(types.InvoiceBillingReason(inv.BillingReason))

		newInvoiceReq, err := billingService.PrepareSubscriptionInvoiceRequest(txCtx, &dto.PrepareSubscriptionInvoiceRequestParams{
			Subscription:   sub,
			PeriodStart:    *inv.PeriodStart,
			PeriodEnd:      *inv.PeriodEnd,
			ReferencePoint: referencePoint,
			// Exclude THIS invoice from FilterLineItemsToBeInvoiced's already-invoiced check
			// otherwise the draft's own line items (which sit in [periodStart, periodEnd)) get filtered out of
			// the fresh compute and the recalc returns $0. Was silently masked pre-fan-out because tests exercised draft rows with
			// nil PeriodStart/PeriodEnd, which the filter couldn't match on; once reconcile started requiring PeriodStart/PeriodEnd to
			// key its update-in-place map, the missing exclusion surfaced.
			ExcludeInvoiceID: inv.ID,
		})
		if err != nil {
			return err
		}
		zeroTrialStartInvoiceRequest(types.InvoiceBillingReason(inv.BillingReason), newInvoiceReq)

		// STEP 3: Update invoice totals, metadata, and customer ID
		// Use invoicing customer ID from the new invoice request (which uses sub.GetInvoicingCustomerID())
		// This ensures backward compatibility - if subscription has invoicing customer ID, use it; otherwise use subscription customer ID
		prevAmountDue := inv.AmountDue
		inv.Total = decimal.Max(newInvoiceReq.Total, decimal.Zero)
		inv.Subtotal = decimal.Max(newInvoiceReq.Subtotal, decimal.Zero)
		inv.CustomerID = newInvoiceReq.CustomerID
		inv.AmountDue = inv.Total
		inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)
		inv.Description = newInvoiceReq.Description
		if newInvoiceReq.Metadata != nil {
			inv.Metadata = newInvoiceReq.Metadata
		}

		// Update payment status if amount due changed
		if inv.AmountPaid.GreaterThan(inv.AmountDue) {
			inv.PaymentStatus = types.PaymentStatusOverpaid
		} else if inv.AmountRemaining.IsZero() {
			inv.PaymentStatus = types.PaymentStatusSucceeded
		} else if inv.AmountPaid.IsZero() {
			inv.PaymentStatus = types.PaymentStatusPending
		} else {
			inv.PaymentStatus = types.PaymentStatusPending // Partially paid
		}

		// STEP 4+5: Reconcile line items (update-in-place or delete+create fallback)
		reconciledItems, err := s.reconcileLineItems(txCtx, inv, newInvoiceReq.LineItems)
		if err != nil {
			return err
		}
		inv.LineItems = reconciledItems

		// STEP 6: Update the invoice with subtotal/totals from billing
		if err := s.InvoiceRepo.Update(txCtx, inv); err != nil {
			return err
		}

		// STEP 6b: Apply credits and coupons (same order as CreateInvoice: coupons first, then credit adjustment)
		computeReq := newInvoiceReq.ToComputeRequest()
		if err := s.applyCreditsAndCouponsToInvoice(txCtx, inv, computeReq); err != nil {
			return err
		}
		if err := s.InvoiceRepo.Update(txCtx, inv); err != nil {
			return err
		}

		// STEP 7: Apply taxes after recalculation
		if _, err := s.RecalculateTaxesOnInvoice(txCtx, inv); err != nil {
			return err
		}

		s.Logger.Info(ctx, "successfully recalculated invoice with fresh calculation",
			"invoice_id", inv.ID,
			"subscription_id", *inv.SubscriptionID,
			"old_amount_due", prevAmountDue,
			"new_amount_due", newInvoiceReq.AmountDue,
			"new_line_items", len(reconciledItems),
			"recalculation_type", "complete_fresh_calculation")

		return nil
	})

	if err != nil {
		s.Logger.Error(ctx, "failed to recalculate invoice",
			"error", err,
			"invoice_id", inv.ID,
			"subscription_id", *inv.SubscriptionID)
		return nil, err
	}

	// Publish webhook event for invoice recalculation
	s.publishSystemEvent(ctx, types.WebhookEventInvoiceUpdate, inv.ID)

	// Finalize the invoice if requested
	if finalize {
		if err := s.FinalizeInvoice(ctx, id, dto.FinalizeInvoiceRequest{}); err != nil {
			s.Logger.Error(ctx, "failed to finalize invoice after recalculation",
				"error", err,
				"invoice_id", id)
			return nil, err
		}
		s.Logger.Info(ctx, "successfully finalized invoice after recalculation", "invoice_id", id)
	}

	// Return updated invoice
	return s.GetInvoice(ctx, id)
}

// RecalculateInvoice voids the subscription invoice (if not already voided) and creates a
// fresh replacement invoice covering the same billing period. It validates that:
//   - The invoice is of type SUBSCRIPTION
//   - The invoice has never been recalculated (RecalculatedInvoiceID == nil)
//
// If voiding succeeds but the replacement invoice fails to create, the invoice is left voided —
// that's the safe terminal state; it is not un-voided, so this is logged as an error for manual retry.
// On success it links the original voided invoice to the new invoice via RecalculatedInvoiceID.
func (s *invoiceService) RecalculateInvoice(ctx context.Context, id string) (*dto.InvoiceResponse, error) {
	s.Logger.Info(ctx, "recalculating invoice", "invoice_id", id)

	inv, err := s.InvoiceRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if inv.InvoiceType != types.InvoiceTypeSubscription {
		return nil, ierr.NewError("invoice type is not supported").
			WithHintf("only SUBSCRIPTION invoices can be recalculated, got %s", inv.InvoiceType).
			Mark(ierr.ErrValidation)
	}

	if inv.RecalculatedInvoiceID != nil {
		return nil, ierr.NewError("invoice has already been recalculated").
			WithHintf("invoice %s was already recalculated as %s", id, *inv.RecalculatedInvoiceID).
			WithReportableDetails(map[string]any{"recalculated_invoice_id": *inv.RecalculatedInvoiceID}).
			Mark(ierr.ErrValidation)
	}

	if inv.SubscriptionID == nil {
		return nil, ierr.NewError("invoice has no associated subscription").
			WithHint("subscription_id is required for recalculation").
			Mark(ierr.ErrValidation)
	}

	if inv.PeriodStart == nil || inv.PeriodEnd == nil {
		return nil, ierr.NewError("invoice has no billing period").
			WithHint("period_start and period_end are required for recalculation").
			Mark(ierr.ErrValidation)
	}

	billingReason := types.InvoiceBillingReason(inv.BillingReason)
	if billingReason == types.InvoiceBillingReasonSubscriptionPaused {
		return nil, ierr.NewError("paused subscription invoice cannot be recalculated").
			WithHint("Paused periods do not generate billable charges").
			Mark(ierr.ErrValidation)
	}
	// Legacy or manually-created invoices may store a non-enum billing_reason;
	// clear it so CreateSubscriptionInvoice defaults to SUBSCRIPTION_CYCLE instead
	// of failing validation after VoidInvoice commits.
	if billingReason != "" && billingReason.Validate() != nil {
		billingReason = ""
	}

	// Fetch subscription with current line items (same as subscription billing flow).
	sub, _, err := s.SubRepo.GetWithLineItems(ctx, *inv.SubscriptionID)
	if err != nil {
		return nil, err
	}

	// All non-mutating prerequisites passed — safe to void now.
	if inv.InvoiceStatus != types.InvoiceStatusVoided {
		inv, err = s.VoidInvoice(ctx, id, dto.InvoiceVoidRequest{})
		if err != nil {
			return nil, err
		}
	}

	// Use the same method as subscription billing (processSubscriptionPeriod): CreateSubscriptionInvoice
	// with normalized payment params. The previous (voided) invoice does not conflict with new creation:
	// - GetByIdempotencyKey excludes VOIDED (invoice.InvoiceStatusNEQ(VOIDED)), so same idempotency key won't hit the old invoice.
	// - ExistsForPeriod excludes VOIDED, so period-uniqueness check allows the new invoice.
	// - DB partial unique index on (subscription_id, period_start, period_end) has WHERE invoice_status != 'VOIDED', so the new row is valid.
	// - Voiding calls InvoiceRepo.Update which DeleteCache(inv.ID) and clears idempotency-key cache, so cache won't return the voided invoice.
	paymentParams := dto.NewPaymentParametersFromSubscription(
		sub.CollectionMethod,
		sub.PaymentBehavior,
		sub.GatewayPaymentMethodID,
	).NormalizePaymentParameters()

	newInv, _, err := s.CreateSubscriptionInvoice(ctx, &dto.CreateSubscriptionInvoiceRequest{
		SubscriptionID: *inv.SubscriptionID,
		PeriodStart:    *inv.PeriodStart,
		PeriodEnd:      *inv.PeriodEnd,
		ReferencePoint: subscriptionReferencePoint(billingReason),
		BillingReason:  billingReason,
	}, paymentParams, types.InvoiceFlowManual, false)
	if err != nil {
		s.Logger.Error(ctx, "invoice recalculation failed after voiding, invoice left voided with no replacement",
			"invoice_id", id, "error", err)
		return nil, err
	}
	if newInv == nil {
		s.Logger.Error(ctx, "invoice recalculation produced no replacement invoice, invoice left voided",
			"invoice_id", id, "error", "zero subtotal for period")
		return nil, ierr.NewError("recalculation produced no invoice").
			WithHint("recalculation resulted in zero subtotal for this period").
			Mark(ierr.ErrValidation)
	}

	// Link the original voided invoice to the new replacement invoice.
	inv.RecalculatedInvoiceID = &newInv.ID
	if err := s.InvoiceRepo.Update(ctx, inv); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "successfully recalculated voided invoice",
		"original_invoice_id", id,
		"new_invoice_id", newInv.ID,
	)

	return s.GetInvoice(ctx, newInv.ID)
}

// projectPreviewToFiat restates a preview invoice the way a real one is stored: fiat
// currency with the custom-currency denomination alongside.
func (s *invoiceService) projectPreviewToFiat(ctx context.Context, inv *invoice.Invoice) error {
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	ccCfg, err := GetSetting[types.CustomCurrencyConfig](settingsSvc, ctx, types.SettingKeyCustomCurrencyConfig)
	if err != nil {
		return err
	}
	if !ccCfg.IsCustom(inv.Currency) {
		return nil
	}

	code := strings.ToLower(inv.Currency)
	fiat, rate, err := s.customCurrencyFiatTarget(ctx, ccCfg, code, inv.CustomerID)
	if err != nil {
		return err
	}
	inv.Currency = fiat
	inv.CustomCurrency = &types.CustomCurrency{
		Code: code,
		Rate: rate,
	}
	inv.CaptureCustomCurrencyDenomination()
	inv.ProjectCustomCurrency()
	return nil
}

// customCurrencyFiatTarget picks the fiat a custom-currency draft is billed in, and its factor:
// the customer's billing currency when it has a factor, else the tenant default.
func (s *invoiceService) customCurrencyFiatTarget(ctx context.Context, ccCfg types.CustomCurrencyConfig, code, customerID string) (string, decimal.Decimal, error) {
	fiat := ccCfg.DefaultFiatCurrency
	if customerID == "" {
		return fiat, ccCfg.RateFor(code, fiat), nil
	}

	cust, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return "", decimal.Zero, err
	}
	if cust.BillingCurrency == nil || *cust.BillingCurrency == "" {
		return fiat, ccCfg.RateFor(code, fiat), nil
	}

	billing := strings.ToLower(*cust.BillingCurrency)
	if types.IsMatchingCurrency(billing, fiat) {
		return fiat, ccCfg.RateFor(code, fiat), nil
	}

	// A billing currency with no factor for the custom code can't be issued; reject it here, since
	// finalize never converts custom-currency invoices.
	rate := ccCfg.RateFor(code, billing)
	if rate.IsZero() {
		return "", decimal.Zero, ierr.NewErrorf("no conversion factor from %s to %s", code, billing).
			WithHintf("Add a %s to %s factor to the custom currency configuration before invoicing this customer.", code, billing).
			WithReportableDetails(map[string]any{"custom_currency": code, "billing_currency": billing}).
			Mark(ierr.ErrValidation)
	}
	return billing, rate, nil
}

func (s *invoiceService) RecalculateTaxesOnInvoice(ctx context.Context, inv *invoice.Invoice) (*invoice.Invoice, error) {
	// Draft is the only status whose tax may still move. Rewriting a sealed invoice's tax
	// makes the Flexprice record disagree with the provider's, and nothing reconciles the two.
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return nil, ierr.NewErrorf("cannot recalculate tax on a %s invoice", inv.InvoiceStatus).
			WithHint("Tax can only be recalculated while an invoice is a draft").
			WithReportableDetails(map[string]any{
				"invoice_id":     inv.ID,
				"invoice_status": inv.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// Create a minimal request for tax preparation
	// applyTaxesToInvoice gets subscription ID and customer ID from the invoice itself
	req := dto.InvoiceComputeRequest{}

	// Archiving the old records and writing the new ones has to land with the totals they
	// produced, or the invoice reports a tax its records do not add up to.
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.applyTaxesToInvoice(txCtx, inv, req); err != nil {
			return err
		}

		if err := s.InvoiceRepo.Update(txCtx, inv); err != nil {
			s.Logger.Error(txCtx, "failed to update invoice with tax amounts",
				"error", err,
				"invoice_id", inv.ID,
				"total_tax", inv.TotalTax,
				"new_total", inv.Total)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return inv, nil
}

// previewTax quotes an invoice's tax and applies it, returning the records for the response.
// A quote is not a bill, so an engine failure leaves the invoice untaxed and unstamped rather
// than failing the preview.
func (s *invoiceService) previewTax(ctx context.Context, inv *invoice.Invoice, rates *dto.InvoiceTaxRates) []*dto.TaxAppliedResponse {
	taxService := NewTaxService(s.ServiceParams)

	// An exempt customer never resolves a tax engine.
	if rates.IsExempt() {
		result := taxService.CalculateTaxesOnInvoice(ctx, inv, rates)
		applyTaxResultToInvoice(inv, result)
		inv.MirrorTaxIntoDenomination()
		return result.TaxAppliedRecords
	}

	engine, err := NewTaxEngine(ctx, s.ServiceParams)
	if err != nil {
		s.Logger.Error(ctx, "could not resolve the tax engine for a preview, quoting untaxed",
			"error", err,
			"customer_id", inv.CustomerID)
		return nil
	}

	result := taxService.CalculateTaxesOnInvoice(ctx, inv, rates)
	if engine.GetProvider().IsExternal() {
		result, err = engine.Calculate(ctx, invoiceTaxRequest(inv))
		if err != nil {
			s.Logger.Error(ctx, "tax engine could not quote a preview, quoting untaxed",
				"error", err,
				"customer_id", inv.CustomerID,
				"provider", engine.GetProvider())
			return nil
		}
	}

	applyTaxResultToInvoice(inv, result)
	// Tax is computed in fiat, so it is divided back into the denomination.
	inv.MirrorTaxIntoDenomination()

	return result.TaxAppliedRecords
}

// applyTaxesToInvoice calculates an invoice's tax with the configured engine and writes it,
// onto the invoice and its tax_applied records.
func (s *invoiceService) applyTaxesToInvoice(ctx context.Context, inv *invoice.Invoice, req dto.InvoiceComputeRequest) error {
	cust, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		return err
	}

	// An exempt customer never resolves a tax engine. Persisting the empty result clears
	// earlier tax rows.
	if cust.TaxTreatment == types.TaxTreatmentExempt {
		taxService := NewTaxService(s.ServiceParams)
		result := &dto.TaxCalculationResult{
			Exempt:          true,
			ExemptionReason: lo.ToPtr(types.TaxExemptionReasonCustomerExempt),
		}
		if err := taxService.PersistTaxResult(ctx, types.TaxRateEntityTypeInvoice, inv.ID, inv.Currency, result); err != nil {
			return err
		}
		applyTaxResultToInvoice(inv, result)
		inv.MirrorTaxIntoDenomination()
		return nil
	}

	engine, err := NewTaxEngine(ctx, s.ServiceParams)
	if err != nil {
		return err
	}

	var result *dto.TaxCalculationResult
	if engine.GetProvider().IsExternal() {
		result, err = s.externalTax(ctx, engine, inv)
	} else {
		result, err = s.nativeTax(ctx, inv, req)
	}
	if err != nil {
		return err
	}

	applyTaxResultToInvoice(inv, result)
	// Tax is computed in fiat, so it is divided back into the denomination. Reads that
	// restore from the denomination recompute the total off its tax.
	inv.MirrorTaxIntoDenomination()

	return nil
}

// externalTax asks the engine what the invoice's tax is and records what it returned.
func (s *invoiceService) externalTax(ctx context.Context, engine TaxEngine, inv *invoice.Invoice) (*dto.TaxCalculationResult, error) {
	// An invoice with no line items is nothing to tax, and the engine refuses one.
	if len(inv.LineItems) == 0 {
		lineItems, err := s.InvoiceLineItemRepo.ListByInvoiceID(ctx, inv.ID)
		if err != nil {
			return nil, err
		}
		inv.LineItems = lineItems
	}
	if len(inv.LineItems) == 0 {
		return nil, ierr.NewError("tax calculation requires at least one line item").
			WithHint("The invoice has no line items to calculate tax on").
			WithReportableDetails(map[string]any{"invoice_id": inv.ID}).
			Mark(ierr.ErrValidation)
	}

	result, err := engine.Calculate(ctx, invoiceTaxRequest(inv))
	if err != nil {
		// No fallback to native. Billing native rates under an external configuration
		// produces a wrong invoice that looks right.
		s.Logger.Error(ctx, "tax engine calculation failed",
			"error", err,
			"invoice_id", inv.ID,
			"provider", engine.GetProvider())
		return nil, err
	}

	taxService := NewTaxService(s.ServiceParams)
	if err := taxService.PersistTaxResult(ctx, types.TaxRateEntityTypeInvoice, inv.ID, inv.Currency, result); err != nil {
		return nil, err
	}

	return result, nil
}

// nativeTax resolves the rates that apply and computes the tax from them. Rates come from the
// caller, else the subscription's associations, else the tax the invoice already carries.
func (s *invoiceService) nativeTax(ctx context.Context, inv *invoice.Invoice, req dto.InvoiceComputeRequest) (*dto.TaxCalculationResult, error) {
	taxService := NewTaxService(s.ServiceParams)

	// A caller that already prepared them hands them over rather than having them resolved
	// twice.
	if req.PreparedTaxRates != nil {
		return taxService.ApplyTaxesOnInvoice(ctx, inv, req.PreparedTaxRates)
	}

	if inv.SubscriptionID != nil {
		taxRates, err := taxService.PrepareTaxRatesForInvoice(ctx, dto.CreateInvoiceRequest{
			SubscriptionID: inv.SubscriptionID,
			CustomerID:     inv.CustomerID,
			// An unstamped association defaults its behavior from this. Omit it and they all
			// resolve against an empty currency, which silently means inclusive.
			Currency: inv.Currency,
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to prepare tax rates for invoice",
				"error", err,
				"invoice_id", inv.ID,
				"subscription_id", *inv.SubscriptionID)
			return nil, err
		}
		return taxService.ApplyTaxesOnInvoice(ctx, inv, taxRates)
	}

	// A one-off invoice's rates arrived on its create request and are stored nowhere else,
	// so they are read back off the tax it already carries.
	taxRates, err := taxService.TaxRatesFromAppliedTaxes(ctx, inv)
	if err != nil {
		s.Logger.Error(ctx, "failed to read tax rates back from applied tax",
			"error", err,
			"invoice_id", inv.ID)
		return nil, err
	}

	return taxService.ApplyTaxesOnInvoice(ctx, inv, taxRates)
}

func applyTaxResultToInvoice(inv *invoice.Invoice, result *dto.TaxCalculationResult) {
	inv.Subtotal = decimal.Max(inv.Subtotal, decimal.Zero)
	inv.TotalTax = result.TotalTaxAmount

	// Inclusive tax is already inside subtotal and only reported, never added back. Only
	// exclusive tax moves the total.
	inv.Total = decimal.Max(inv.Subtotal.Sub(inv.TotalPrepaidCreditsApplied).Sub(inv.TotalDiscount).Add(result.ExclusiveTax), decimal.Zero)

	inv.AmountDue = inv.Total
	inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)

	switch {
	case result.ExemptionReason != nil:
		// The engine said why it charged zero. A reverse charge is legitimate and a missing
		// registration is not, and no_tax_configured would misreport either.
		inv.TaxExemptionReasonCode = result.ExemptionReason
	case result.Exempt:
		// Exempt outranks no_tax_configured: the customer being exempt is the more specific
		// truth, whether or not any rate resolved.
		inv.TaxExemptionReasonCode = lo.ToPtr(types.TaxExemptionReasonCustomerExempt)
	case len(result.TaxAppliedRecords) == 0:
		inv.TaxExemptionReasonCode = lo.ToPtr(types.TaxExemptionReasonNoTaxConfigured)
	default:
		inv.TaxExemptionReasonCode = nil
	}
}

func (s *invoiceService) UpdateInvoice(ctx context.Context, id string, req dto.UpdateInvoiceRequest) (*dto.InvoiceResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Finalized + apply_discount runs void-and-recreate and the update lands on the copy.
	var updatedInv *invoice.Invoice
	recreated := false
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		targetID := id

		locked, err := s.InvoiceRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		if err := rejectVoidedInvoiceEdit(locked); err != nil {
			return err
		}
		// Only apply_discount moves the amount; metadata-only updates (vendor sync) stay allowed.
		if req.ApplyDiscount {
			gatedSession, _, err := s.isInvoiceGatedOnCheckout(txCtx, locked, "")
			if err != nil {
				return err
			}
			if gatedSession != nil {
				return errInvoiceCheckoutGated(id, "re-apply discounts on")
			}
		}
		if locked.InvoiceStatus == types.InvoiceStatusFinalized && req.ApplyDiscount {
			if err := s.rejectIfGatedOnEventDeletion(txCtx, locked); err != nil {
				return err
			}
			draft, err := s.voidAndRecreateDraftForEdit(txCtx, locked)
			if err != nil {
				return err
			}
			recreated = true
			targetID = draft.ID
		}

		inv, err := s.InvoiceRepo.GetForUpdate(txCtx, targetID)
		if err != nil {
			return err
		}

		// Only allow updates for draft or finalized invoices
		if inv.InvoiceStatus != types.InvoiceStatusDraft && inv.InvoiceStatus != types.InvoiceStatusFinalized {
			return ierr.NewError("cannot update invoice in current status").
				WithHint("Invoice can only be updated when in draft or finalized status").
				WithReportableDetails(map[string]any{
					"invoice_id":     targetID,
					"current_status": inv.InvoiceStatus,
				}).
				Mark(ierr.ErrValidation)
		}

		if req.InvoicePDFURL != nil {
			inv.InvoicePDFURL = req.InvoicePDFURL
		}
		if req.DueDate != nil {
			inv.DueDate = req.DueDate
		}
		if req.Metadata != nil {
			inv.Metadata = *req.Metadata
		}

		if req.ApplyDiscount && !recreated {
			// Draft path only — the recreate path already applied the discount to the copy.
			if err := s.recalculateDiscountOnInvoice(txCtx, inv); err != nil {
				return err
			}
		}

		if err := s.InvoiceRepo.Update(txCtx, inv); err != nil {
			return err
		}
		if req.DueDate != nil && inv.InvoiceStatus == types.InvoiceStatusFinalized {
			if err := NewHostedInvoiceTokenService(s.ServiceParams).RecalculateExpiry(txCtx, inv); err != nil {
				return err
			}
		}
		updatedInv = inv
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.publishSystemEvent(ctx, types.WebhookEventInvoiceUpdate, updatedInv.ID)
	return dto.NewInvoiceResponse(updatedInv), nil
}

func (s *invoiceService) WithHostedInvoiceURLs(ctx context.Context, invoices ...*dto.InvoiceResponse) error {
	if len(invoices) == 0 {
		return nil
	}
	domainInvoices := lo.Map(invoices, func(r *dto.InvoiceResponse, _ int) *invoice.Invoice { return &r.Invoice })
	urls, err := NewHostedInvoiceTokenService(s.ServiceParams).HostedInvoiceURLs(ctx, domainInvoices)
	if err != nil {
		return err
	}
	for _, r := range invoices {
		r.WithHostedInvoiceURL(urls[r.ID])
	}
	return nil
}

func (s *invoiceService) TriggerCommunication(ctx context.Context, id string) error {
	// Get invoice to verify it exists
	inv, err := s.InvoiceRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	// Publish webhook event
	s.publishSystemEvent(ctx, types.WebhookEventInvoiceCommunicationTriggered, inv.ID)
	return nil
}

// TriggerWebhook manually triggers a webhook event for an invoice
// This is useful for debugging or replaying missed webhook events
func (s *invoiceService) TriggerWebhook(ctx context.Context, invoiceID string, eventName types.WebhookEventName) error {
	// Validate event name
	validEvents := []types.WebhookEventName{
		types.WebhookEventInvoiceUpdateFinalized,
		types.WebhookEventInvoiceUpdatePayment,
		types.WebhookEventInvoiceUpdateVoided,
		types.WebhookEventInvoiceCommunicationTriggered,
	}

	isValid := false
	for _, validEvent := range validEvents {
		if eventName == validEvent {
			isValid = true
			break
		}
	}

	if !isValid {
		return ierr.NewError("invalid event name").
			WithHint("Event must be one of: invoice.update.finalized, invoice.update.payment, invoice.update.voided, invoice.communication.triggered").
			WithReportableDetails(map[string]interface{}{
				"event_name":   eventName,
				"valid_events": validEvents,
			}).
			Mark(ierr.ErrValidation)
	}

	// Get invoice to verify it exists
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	s.Logger.Info(ctx, "manually triggering webhook event",
		"invoice_id", inv.ID,
		"event_name", eventName,
	)

	// Publish webhook event
	s.publishSystemEvent(ctx, eventName, inv.ID)
	return nil
}

// HandleIncompleteSubscriptionPayment runs the paid handler once a subscription invoice is fully paid.
func (s *invoiceService) HandleIncompleteSubscriptionPayment(ctx context.Context, invoice *invoice.Invoice) error {
	// Only process subscription invoices that are fully paid
	if invoice.SubscriptionID == nil || !invoice.AmountRemaining.IsZero() {
		return nil
	}

	// Checkout applies the subscription change before finalizing its paid draft.
	if invoice.SourceType == types.InvoiceSourceTypeCheckout && invoice.InvoiceStatus == types.InvoiceStatusDraft {
		return nil
	}

	s.Logger.Info(ctx, "processing subscription activation after invoice payment",
		"invoice_id", invoice.ID,
		"subscription_id", *invoice.SubscriptionID,
		"billing_reason", invoice.BillingReason)

	subscriptionService := NewSubscriptionService(s.ServiceParams)
	if err := subscriptionService.HandleSubscriptionActivatingInvoicePaid(ctx, invoice); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to complete subscription activation after invoice payment").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": *invoice.SubscriptionID,
				"invoice_id":      invoice.ID,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	s.Logger.Info(ctx, "successfully processed subscription activation after invoice payment",
		"invoice_id", invoice.ID,
		"subscription_id", *invoice.SubscriptionID)

	return nil
}

// CalculateUsageBreakdown provides flexible usage breakdown with custom grouping
func (s *invoiceService) CalculateUsageBreakdown(ctx context.Context, inv *dto.InvoiceResponse, groupBy []string, forceRuntimeRecalculation bool) (map[string][]dto.UsageBreakdownItem, error) {
	s.Logger.Info(ctx, "calculating usage breakdown for invoice",
		"invoice_id", inv.ID,
		"period_start", inv.PeriodStart,
		"period_end", inv.PeriodEnd,
		"line_items_count", len(inv.LineItems),
		"group_by", groupBy)

	// Validate groupBy parameter
	if len(groupBy) == 0 {
		return make(map[string][]dto.UsageBreakdownItem), nil
	}

	// Step 1: Get the line items which are metered (usage-based)
	usageBasedLineItems := make([]*dto.InvoiceLineItemResponse, 0)
	for _, lineItem := range inv.LineItems {
		if lineItem.PriceType != nil && *lineItem.PriceType == string(types.PRICE_TYPE_USAGE) {
			usageBasedLineItems = append(usageBasedLineItems, lineItem)
		}
	}

	s.Logger.Info(ctx, "found usage-based line items",
		"total_line_items", len(inv.LineItems),
		"usage_based_line_items", len(usageBasedLineItems))

	if len(usageBasedLineItems) == 0 {
		// No usage-based line items, return empty analytics
		return make(map[string][]dto.UsageBreakdownItem), nil
	}

	// Use flexible grouping analytics call
	return s.getFlexibleUsageBreakdownForInvoice(ctx, usageBasedLineItems, inv, groupBy, forceRuntimeRecalculation)
}

// getFlexibleUsageBreakdownForInvoice gets usage breakdown with flexible grouping for invoice line items
// Groups line items by their billing periods for efficient analytics queries
func (s *invoiceService) getFlexibleUsageBreakdownForInvoice(ctx context.Context, usageBasedLineItems []*dto.InvoiceLineItemResponse, inv *dto.InvoiceResponse, groupBy []string, forceRuntimeRecalculation bool) (map[string][]dto.UsageBreakdownItem, error) {
	// Step 1: Get customer external ID first
	customer, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get customer for flexible usage breakdown",
			"customer_id", inv.CustomerID,
			"error", err)
		return nil, err
	}

	// Step 2: Batch feature retrieval for all line items
	meterIDs := make([]string, 0, len(usageBasedLineItems))
	meterToLineItemMap := make(map[string][]*dto.InvoiceLineItemResponse) // meterID -> list of line items using this meter
	lineItemMetadata := make(map[string]*dto.InvoiceLineItemResponse)     // lineItemID -> lineItem

	// First pass: collect all unique meter IDs and build mappings
	for _, lineItem := range usageBasedLineItems {
		// Skip if essential fields are missing
		if lineItem.PriceID == nil || lineItem.MeterID == nil {
			s.Logger.Info(ctx, "skipping line item with missing price_id or meter_id",
				"line_item_id", lineItem.ID,
				"price_id", lineItem.PriceID,
				"meter_id", lineItem.MeterID)
			continue
		}

		meterID := *lineItem.MeterID
		lineItemMetadata[lineItem.ID] = lineItem

		// Add to meter mapping
		if meterToLineItemMap[meterID] == nil {
			meterToLineItemMap[meterID] = make([]*dto.InvoiceLineItemResponse, 0)
			meterIDs = append(meterIDs, meterID) // Only add unique meter IDs
		}
		meterToLineItemMap[meterID] = append(meterToLineItemMap[meterID], lineItem)
	}

	if len(meterIDs) == 0 {
		s.Logger.Info(ctx, "no valid meter IDs found")
		return make(map[string][]dto.UsageBreakdownItem), nil
	}

	// Batch feature retrieval for all meters at once
	featuresByMeter, err := s.invoiceFeaturesByMeter(ctx, meterIDs)
	if err != nil {
		s.Logger.Error(ctx, "failed to get features for meters",
			"meter_ids_count", len(meterIDs),
			"error", err)
		return nil, err
	}

	s.Logger.Info(ctx, "batched feature retrieval",
		"invoice_id", inv.ID,
		"total_meters", len(meterIDs),
		"meters_with_features", len(featuresByMeter))

	// Step 3: Group line items by their billing periods using feature mapping
	type PeriodKey struct {
		Start time.Time
		End   time.Time
	}

	periodGroups := make(map[PeriodKey][]*dto.InvoiceLineItemResponse)
	featuresByLine := make(map[string]invoiceMeterFeatures)

	for _, lineItem := range usageBasedLineItems {
		// Skip if no meter ID or feature mapping not found
		if lineItem.MeterID == nil {
			continue
		}

		matches, exists := featuresByMeter[*lineItem.MeterID]
		if !exists {
			s.Logger.Info(ctx, "no feature found for meter",
				"meter_id", *lineItem.MeterID,
				"line_item_id", lineItem.ID)
			continue
		}

		featuresByLine[lineItem.ID] = matches

		// Determine the billing period for this line item
		var periodStart, periodEnd time.Time

		if lineItem.PeriodStart != nil && lineItem.PeriodEnd != nil {
			// Use line item specific period
			periodStart = *lineItem.PeriodStart
			periodEnd = *lineItem.PeriodEnd
		} else if inv.PeriodStart != nil && inv.PeriodEnd != nil {
			// Fall back to invoice period
			periodStart = *inv.PeriodStart
			periodEnd = *inv.PeriodEnd
		} else {
			s.Logger.Info(ctx, "missing period information for line item",
				"line_item_id", lineItem.ID,
				"invoice_id", inv.ID)
			continue
		}

		periodKey := PeriodKey{Start: periodStart, End: periodEnd}
		if periodGroups[periodKey] == nil {
			periodGroups[periodKey] = make([]*dto.InvoiceLineItemResponse, 0)
		}
		periodGroups[periodKey] = append(periodGroups[periodKey], lineItem)
	}

	if len(periodGroups) == 0 {
		s.Logger.Info(ctx, "no valid line items found with periods")
		return make(map[string][]dto.UsageBreakdownItem), nil
	}

	s.Logger.Info(ctx, "grouped line items by periods",
		"invoice_id", inv.ID,
		"period_groups_count", len(periodGroups),
		"total_line_items", len(usageBasedLineItems))

	// Step 4: Query and map each period on its own. A price change bills one feature over several
	// periods, so analytics pooled across them would put the whole invoice's usage on every line.
	usageBreakdown := make(map[string][]dto.UsageBreakdownItem, len(usageBasedLineItems))
	meterUsageService := NewMeterUsageService(s.ServiceParams)

	for periodKey, lineItemsInPeriod := range periodGroups {
		// Collect feature IDs for this period
		featureIDsForPeriod := make([]string, 0, len(lineItemsInPeriod))
		featuresInPeriod := make(map[string]invoiceMeterFeatures, len(lineItemsInPeriod))
		for _, lineItem := range lineItemsInPeriod {
			if matches, exists := featuresByLine[lineItem.ID]; exists {
				featureIDsForPeriod = append(featureIDsForPeriod, matches.breakdownFeatureID())
				featuresInPeriod[lineItem.ID] = matches
			}
		}

		if len(featureIDsForPeriod) == 0 {
			continue
		}

		// Make analytics request for this period
		analyticsReq := &dto.GetUsageAnalyticsRequest{
			ExternalCustomerID: customer.ExternalID,
			FeatureIDs:         featureIDsForPeriod,
			StartTime:          periodKey.Start,
			EndTime:            periodKey.End,
			GroupBy:            groupBy,
		}

		s.Logger.Info(ctx, "making period-specific analytics request",
			"invoice_id", inv.ID,
			"period_start", periodKey.Start.Format(time.RFC3339),
			"period_end", periodKey.End.Format(time.RFC3339),
			"feature_ids_count", len(featureIDsForPeriod),
			"line_items_count", len(lineItemsInPeriod),
			"group_by", groupBy)

		analyticsResponse, err := meterUsageService.GetDetailedUsageAnalytics(ctx, analyticsReq)
		if err != nil {
			s.Logger.Error(ctx, "failed to get period-specific usage analytics",
				"invoice_id", inv.ID,
				"period_start", periodKey.Start.Format(time.RFC3339),
				"period_end", periodKey.End.Format(time.RFC3339),
				"error", err)
			return nil, err
		}

		s.Logger.Debug(ctx, "retrieved period-specific analytics",
			"invoice_id", inv.ID,
			"period_start", periodKey.Start.Format(time.RFC3339),
			"period_end", periodKey.End.Format(time.RFC3339),
			"analytics_items_count", len(analyticsResponse.Items))

		periodBreakdown, err := s.mapFlexibleAnalyticsToLineItems(ctx, analyticsResponse, featuresInPeriod, lineItemMetadata, forceRuntimeRecalculation)
		if err != nil {
			return nil, err
		}
		maps.Copy(usageBreakdown, periodBreakdown)
	}

	return usageBreakdown, nil
}

// mapFlexibleAnalyticsToLineItems maps analytics response to line items with flexible grouping
func (s *invoiceService) mapFlexibleAnalyticsToLineItems(ctx context.Context, analyticsResponse *dto.GetUsageAnalyticsResponse, featuresByLine map[string]invoiceMeterFeatures, lineItemMetadata map[string]*dto.InvoiceLineItemResponse, forceRuntimeRecalculation bool) (map[string][]dto.UsageBreakdownItem, error) {
	usageBreakdownResponse := make(map[string][]dto.UsageBreakdownItem)

	// Step 1: Group analytics by feature_id for line item mapping
	featureAnalyticsMap := make(map[string][]dto.UsageAnalyticItem) // featureID -> list of analytics items

	for _, analyticsItem := range analyticsResponse.Items {
		featureAnalyticsMap[analyticsItem.FeatureID] = append(featureAnalyticsMap[analyticsItem.FeatureID], analyticsItem)
	}

	// Step 2: Process each line item
	for lineItemID, matches := range featuresByLine {
		featureID := matches.breakdownFeatureID()
		lineItem := lineItemMetadata[lineItemID]
		analyticsItems, exists := featureAnalyticsMap[featureID]

		if !exists || len(analyticsItems) == 0 {
			lineItem.QuantityDisplay = matches.reportingQuantity(lineItem.Quantity)
			s.Logger.Debug(ctx, "no usage analytics found for line item",
				"line_item_id", lineItemID,
				"feature_id", featureID)
			usageBreakdownResponse[lineItemID] = []dto.UsageBreakdownItem{}
			continue
		}

		// Step 3: Calculate total usage for this line item across all groups
		totalUsageForLineItem := decimal.Zero
		for _, analyticsItem := range analyticsItems {
			totalUsageForLineItem = totalUsageForLineItem.Add(analyticsItem.TotalUsage)
		}

		// Step 4: Calculate proportional costs for each group
		lineItemUsageBreakdown := make([]dto.UsageBreakdownItem, 0, len(analyticsItems))
		totalUsageRevenue := decimal.Zero
		for _, analyticsItem := range analyticsItems {

			if forceRuntimeRecalculation {
				totalUsageRevenue = totalUsageRevenue.Add(analyticsItem.TotalCost)
			}
			// Build grouped_by map from the analytics item
			groupedBy := make(map[string]string)
			if analyticsItem.FeatureID != "" {
				groupedBy["feature_id"] = analyticsItem.FeatureID
			}
			if analyticsItem.Source != "" {
				groupedBy["source"] = analyticsItem.Source
			}
			maps.Copy(groupedBy, analyticsItem.Properties)

			// Create usage breakdown item
			breakdownItem := dto.UsageBreakdownItem{
				Cost:       analyticsItem.TotalCost.StringFixed(2),
				GroupedBy:  groupedBy,
				TotalCost:  analyticsItem.TotalCost,
				TotalUsage: analyticsItem.TotalUsage,
			}

			// Add optional fields
			if !analyticsItem.TotalUsage.IsZero() {
				usageStr := analyticsItem.TotalUsage.StringFixed(2)
				breakdownItem.Usage = &usageStr
				breakdownItem.UsageDisplay = matches.reportingQuantity(analyticsItem.TotalUsage)
			}

			if analyticsItem.EventCount > 0 {
				eventCount := int(analyticsItem.EventCount) // #nosec G115 -- event count bounded by real usage volume
				breakdownItem.EventCount = &eventCount
			}

			lineItemUsageBreakdown = append(lineItemUsageBreakdown, breakdownItem)
		}

		// Update the line item quantity and amount with totals from breakdown
		lineItem.Quantity = totalUsageForLineItem
		lineItem.QuantityDisplay = matches.reportingQuantity(totalUsageForLineItem)
		if forceRuntimeRecalculation {
			lineItem.Amount = totalUsageRevenue
		}

		// Assign to response
		usageBreakdownResponse[lineItemID] = lineItemUsageBreakdown

		s.Logger.Debug(ctx, "mapped flexible usage breakdown for line item",
			"line_item_id", lineItemID,
			"feature_id", featureID,
			"groups_count", len(lineItemUsageBreakdown),
			"total_usage", totalUsageForLineItem.StringFixed(2))
	}

	return usageBreakdownResponse, nil
}

// GetInvoiceWithBreakdown retrieves an invoice with optional usage breakdown
func (s *invoiceService) GetInvoiceWithBreakdown(ctx context.Context, req dto.GetInvoiceWithBreakdownRequest) (*dto.InvoiceResponse, error) {

	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Parse and validate expand up front so a bad token 400s instead of silently no-op.
	var expand types.Expand
	if req.Expand != "" {
		expand = types.NewExpand(req.Expand)
		if err := expand.Validate(types.InvoiceExpandConfig); err != nil {
			return nil, err
		}
	}

	// Get the invoice first
	invoice, err := s.GetInvoice(ctx, req.ID)
	if err != nil {
		return nil, err
	}

	// Handle usage breakdown - prioritize group_by over expand_by_source for flexibility
	if len(req.GroupBy) > 0 {
		// Use flexible grouping
		usageBreakdown, err := s.CalculateUsageBreakdown(ctx, invoice, req.GroupBy, req.ForceRuntimeRecalculation)
		if err != nil {
			return nil, err
		}
		invoice.WithUsageBreakdown(usageBreakdown)

		// Recalculate invoice totals based on updated line item amounts

		if req.ForceRuntimeRecalculation {
			s.recalculateInvoiceTotals(invoice)
		}

		// Again, because the breakdown replaced quantities, and maybe amounts, on the line items.
		s.formatInvoicesForDisplay(ctx, invoice)
	}

	// Attach per-rate details to each applied tax when the caller asked for it.
	// GetInvoice always returns `taxes`, but with only IDs + amounts; the tax_rate object
	// (name/code/percentage/fixed value) is nil unless we re-fetch with expand.
	if expand.Has(types.ExpandTaxApplied) && expand.GetNested(types.ExpandTaxApplied).Has(types.ExpandTaxRate) {
		taxFilter := types.NewNoLimitTaxAppliedFilter()
		taxFilter.EntityType = types.TaxRateEntityTypeInvoice
		taxFilter.EntityID = invoice.ID
		taxFilter.QueryFilter.Expand = lo.ToPtr(string(types.ExpandTaxRate))
		taxes, err := NewTaxService(s.ServiceParams).ListTaxApplied(ctx, taxFilter)
		if err != nil {
			return nil, err
		}
		invoice.WithTaxes(taxes.Items)
	}

	return invoice, nil
}

func (s *invoiceService) applyReportingUnits(ctx context.Context, invoices ...*dto.InvoiceResponse) {
	byMeter := make(map[string][]*dto.InvoiceLineItemResponse)
	for _, inv := range invoices {
		for _, line := range slices.Concat(inv.LineItems, inv.GroupedLineItems) {
			if line == nil || lo.FromPtr(line.PriceType) != string(types.PRICE_TYPE_USAGE) {
				continue
			}
			if id := lo.FromPtr(line.MeterID); id != "" {
				byMeter[id] = append(byMeter[id], line)
			}
		}
	}
	if len(byMeter) == 0 {
		return
	}
	featuresByMeter, err := s.invoiceFeaturesByMeter(ctx, lo.Keys(byMeter))
	if err != nil {
		s.Logger.Info(ctx, "using base units for invoice after feature lookup failed", "error", err)
		return
	}
	for id, matches := range featuresByMeter {
		for _, line := range byMeter[id] {
			line.QuantityDisplay = matches.reportingQuantity(line.Quantity)
			for i := range line.UsageBreakdown {
				item := &line.UsageBreakdown[i]
				if item.Usage != nil {
					item.UsageDisplay = matches.reportingQuantity(item.TotalUsage)
				}
			}
		}
	}
}

type invoiceMeterFeatures []*feature.Feature

func (s *invoiceService) invoiceFeaturesByMeter(ctx context.Context, meterIDs []string) (map[string]invoiceMeterFeatures, error) {
	// Historical breakdowns need archived features too. The meter cache holds only one match.
	filter := types.NewNoLimitFeatureFilter()
	filter.MeterIDs = meterIDs
	features, err := s.FeatureRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	byMeter := make(map[string]invoiceMeterFeatures, len(meterIDs))
	for _, f := range features {
		byMeter[f.MeterID] = append(byMeter[f.MeterID], f)
	}
	return byMeter, nil
}

func (matches invoiceMeterFeatures) breakdownFeatureID() string {
	// Preserve the last match from the existing newest-first breakdown query.
	return matches[len(matches)-1].ID
}

func (matches invoiceMeterFeatures) reportingQuantity(quantity decimal.Decimal) string {
	// An archived feature may own the usage even when only one published feature remains.
	if len(matches) != 1 {
		return ""
	}
	f := matches[0]
	if f.Status != types.StatusPublished || f.ReportingUnit == nil {
		return ""
	}
	value, err := f.ToReportingValue(quantity)
	if err != nil {
		return ""
	}
	label := f.ReportingUnit.UnitPlural
	if value.Abs().Equal(decimal.NewFromInt(1)) {
		label = f.ReportingUnit.UnitSingular
	}
	return value.String() + " " + label
}

// recalculateInvoiceTotals recalculates invoice subtotal, total, amount_due and amount_remaining
// based on updated line item amounts after usage breakdown calculation
func (s *invoiceService) recalculateInvoiceTotals(inv *dto.InvoiceResponse) {
	// Work in the denomination currency, then convert once. Summing the fiat line items
	// would drift from the stored total.
	inv.RestoreFromDenomination()

	newSubtotal := decimal.Zero
	for _, lineItem := range inv.LineItems {
		newSubtotal = newSubtotal.Add(lineItem.Amount)
	}
	inv.Subtotal = decimal.Max(newSubtotal, decimal.Zero)

	// Preserve prepaid credits when rebuilding totals for the usage breakdown.
	newTotal := newSubtotal.Sub(inv.TotalDiscount).Sub(inv.TotalPrepaidCreditsApplied).Add(inv.TotalTax)
	inv.Total = decimal.Max(newTotal, decimal.Zero)
	inv.AmountDue = inv.Total
	inv.CaptureCustomCurrencyDenomination()
	inv.ProjectCustomCurrency()
	inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)

	s.Logger.Debug(context.Background(), "recalculated invoice totals after usage breakdown",
		"invoice_id", inv.ID,
		"new_subtotal", newSubtotal.StringFixed(2),
		"new_total", newTotal.StringFixed(2),
		"amount_due", inv.AmountDue.StringFixed(2),
		"amount_remaining", inv.AmountRemaining.StringFixed(2))
}

// emptyCell is what a tax column shows when the engine reported no value for it. Matches the
// applied-taxes table in the app, so the same invoice reads the same way in both.
const emptyCell = "--"

// getAppliedTaxesForPDF retrieves and formats applied tax data for PDF generation
func (s *invoiceService) getAppliedTaxesForPDF(ctx context.Context, invoiceID string) ([]pdf.AppliedTaxData, error) {
	// Get applied taxes for this invoice with tax rate details expanded - SINGLE DB CALL!
	taxService := NewTaxService(s.ServiceParams)
	filter := types.NewNoLimitTaxAppliedFilter()
	filter.EntityType = types.TaxRateEntityTypeInvoice
	filter.EntityID = invoiceID
	filter.QueryFilter.Expand = lo.ToPtr(types.NewExpand("tax_rate").String())

	appliedTaxesResponse, err := taxService.ListTaxApplied(ctx, filter)
	if err != nil {
		return nil, err
	}

	s.Logger.Debug(ctx, "Applied taxes response", "count", len(appliedTaxesResponse.Items))
	for i, item := range appliedTaxesResponse.Items {
		s.Logger.Debug(ctx, "Applied tax item", "index", i, "tax_rate_id", item.GetTaxRateID(), "provider", item.Provider, "has_tax_rate", item.TaxRate != nil)
		if item.TaxRate != nil {
			s.Logger.Debug(ctx, "Tax rate details", "name", item.TaxRate.Name, "code", item.TaxRate.Code)
		}
	}

	if len(appliedTaxesResponse.Items) == 0 {
		return []pdf.AppliedTaxData{}, nil
	}

	// Convert to PDF format using expanded tax rate data
	appliedTaxes := make([]pdf.AppliedTaxData, 0, len(appliedTaxesResponse.Items))
	for _, appliedTax := range appliedTaxesResponse.Items {
		// A reversal records tax being un-filed, not a tax the invoice charges.
		if appliedTax.IsReversal() {
			continue
		}

		// Round to currency precision before converting to float64
		precision := types.GetCurrencyPrecision(appliedTax.Currency)
		taxableAmount, _ := appliedTax.TaxableAmount.Round(precision).Float64()
		taxAmount, _ := appliedTax.TaxAmount.Round(precision).Float64()

		// Use expanded tax rate data if available
		var taxName, taxCode, taxType, jurisdiction string
		var taxRateValue float64

		switch {
		case appliedTax.IsExternal():
			// There is no Flexprice rate to expand, so the name comes off what the engine
			// resolved. The type column carries the kind of rate, as it does for a native row,
			// and stays empty when the engine imposed no rate at all.
			taxName = appliedTax.ExternalTaxDetails.GetDisplayName()
			if taxName == "" {
				taxName = "Tax"
			}
			taxCode = appliedTax.ExternalTaxDetails.GetTaxCode()
			jurisdiction = appliedTax.ExternalTaxDetails.GetJurisdictionName()
			// A rate is not an amount: rounding it to the currency's precision turns a real
			// 8.375% into 8.38%, which is a different rate.
			if percentage, err := decimal.NewFromString(appliedTax.ExternalTaxDetails.GetPercentage()); err == nil {
				taxRateValue, _ = percentage.Float64()
				taxType = string(types.TaxRateTypePercentage)
			}

		case appliedTax.TaxRate != nil:
			// Use expanded tax rate data
			taxName = appliedTax.TaxRate.Name
			taxCode = appliedTax.TaxRate.Code
			taxType = string(appliedTax.TaxRate.TaxRateType)
			if appliedTax.TaxRate.TaxRateType == types.TaxRateTypePercentage && appliedTax.TaxRate.PercentageValue != nil {
				taxRateValue, _ = appliedTax.TaxRate.PercentageValue.Round(precision).Float64()
			}

		default:
			// Fallback if tax rate not expanded - this should not happen if expand works
			rateID := appliedTax.GetTaxRateID()
			s.Logger.Info(ctx, "Tax rate expand failed - falling back to basic info", "tax_rate_id", rateID)
			taxName = "Tax Rate"
			if len(rateID) >= 6 {
				taxName += " " + rateID[len(rateID)-6:] // Show last 6 chars
			}
			taxCode = rateID
			taxType = "Unknown"
			taxRateValue = 0
		}

		appliedTaxData := pdf.AppliedTaxData{
			TaxName:       taxName,
			TaxCode:       lo.Ternary(taxCode == "", emptyCell, taxCode),
			TaxType:       lo.Ternary(taxType == "", emptyCell, taxType),
			TaxRate:       taxRateValue,
			TaxableAmount: taxableAmount,
			TaxAmount:     taxAmount,
			Jurisdiction:  lo.Ternary(jurisdiction == "", emptyCell, jurisdiction),
			// AppliedAt:     appliedTax.AppliedAt.Format("Jan 02, 2006"),
		}

		appliedTaxes = append(appliedTaxes, appliedTaxData)
	}

	return appliedTaxes, nil
}

// getAppliedDiscountsForPDF retrieves and formats applied discount data for PDF generation
func (s *invoiceService) getAppliedDiscountsForPDF(ctx context.Context, inv *dto.InvoiceResponse) ([]pdf.AppliedDiscountData, error) {
	// Get coupon applications for this invoice
	filter := types.NewNoLimitCouponApplicationFilter()
	filter.InvoiceIDs = []string{inv.ID}
	applications, err := s.CouponApplicationRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	rows := inv.DisplayLineItems()
	rowsByID := lo.KeyBy(rows, func(row *dto.InvoiceLineItemResponse) string { return row.ID })
	applications = combineCouponApplications(applications, rows)

	// Convert to DTOs
	couponApplications := make([]*dto.CouponApplicationResponse, len(applications))
	for i, app := range applications {
		couponApplications[i] = &dto.CouponApplicationResponse{
			CouponApplication: app,
		}
	}

	if len(couponApplications) == 0 {
		return []pdf.AppliedDiscountData{}, nil
	}

	// Get coupon service to fetch coupon details
	couponService := NewCouponService(s.ServiceParams)

	// Convert to PDF format using coupon application data
	appliedDiscounts := make([]pdf.AppliedDiscountData, 0, len(couponApplications))
	for _, couponApp := range couponApplications {
		// Round to currency precision before converting to float64
		precision := types.GetCurrencyPrecision(couponApp.Currency)
		discountAmount, _ := couponApp.DiscountedAmount.Round(precision).Float64()

		discountName := "Discount"
		// Get coupon name from coupon service
		if coupon, err := couponService.GetCoupon(ctx, couponApp.CouponID); err == nil && coupon != nil {
			discountName = coupon.Name
		}

		// Determine discount type and value
		var discountValue float64
		discountType := string(couponApp.DiscountType)
		if couponApp.DiscountType == types.CouponTypePercentage && couponApp.DiscountPercentage != nil {
			discountValue, _ = couponApp.DiscountPercentage.Round(precision).Float64()
		} else if couponApp.DiscountType == types.CouponTypeFixed {
			// For fixed discounts, use the actual discount amount as the value
			discountValue = discountAmount
		} else {
			// Fallback
			discountValue = discountAmount
		}

		// Determine line item reference
		lineItemRef := "--"
		if row, ok := rowsByID[lo.FromPtr(couponApp.InvoiceLineItemID)]; ok {
			if name := lo.CoalesceOrEmpty(lo.FromPtr(row.DisplayName), lo.FromPtr(row.PlanDisplayName)); name != "" {
				lineItemRef = name
			}

			// Coupons apply before the invoice is converted.
			rowAmount := row.Amount
			if row.FxConversion != nil {
				rowAmount = row.FxConversion.Source.Subtotal
			}
			// A percentage taken off only some of the lines a row combines is not that percentage of the row.
			if len(row.LineItemIDs) > 0 && couponApp.DiscountPercentage != nil && couponApp.OriginalPrice.LessThan(rowAmount) {
				lineItemRef += " (part of the charge)"
			}
		}

		appliedDiscount := pdf.AppliedDiscountData{
			DiscountName:   discountName,
			Type:           discountType,
			Value:          discountValue,
			DiscountAmount: discountAmount,
			LineItemRef:    lineItemRef,
		}

		appliedDiscounts = append(appliedDiscounts, appliedDiscount)
	}

	return appliedDiscounts, nil
}

// DeleteInvoice deletes an invoice (stub implementation)
func (s *invoiceService) DeleteInvoice(ctx context.Context, id string) error {
	// TODO: Implement invoice deletion if needed
	return ierr.NewError("invoice deletion not implemented").
		WithHint("Invoice deletion is not currently supported").
		Mark(ierr.ErrNotFound)
}

// SyncInvoiceToExternalVendors syncs an invoice to external vendors
func (s *invoiceService) SyncInvoiceToExternalVendors(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}
	if inv.InvoiceStatus == types.InvoiceStatusSkipped {
		return nil // No-op for zero-dollar skipped invoices
	}
	if inv.SubscriptionID == nil {
		return nil // No subscription to sync for non-subscription invoices
	}
	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}

	payload, err := json.Marshal(map[string]string{"invoice_id": invoiceID})
	if err != nil {
		return err
	}
	event := &types.WebhookEvent{
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Payload:       payload,
	}
	return integrationevents.DispatchInvoiceVendorSync(
		ctx, s.Config, s.ConnectionRepo, s.EntityIntegrationMappingRepo, s.Logger, event, "", false,
	)
}

// applyCreditsAndCouponsToInvoice applies wallet credits and coupons to invoice, updating totals once
func (s *invoiceService) applyCreditsAndCouponsToInvoice(ctx context.Context, inv *invoice.Invoice, req dto.InvoiceComputeRequest) error {
	inv.Subtotal = decimal.Max(inv.Subtotal, decimal.Zero)
	s.Logger.Debug(ctx, "applying credit adjustments and coupons to invoice",
		"invoice_id", inv.ID,
		"customer_id", inv.CustomerID,
		"currency", inv.Currency,
	)

	// Step 1: Apply coupons first (handles computation, persistence, and mutations internally)
	couponApplicationService := NewCouponApplicationService(s.ServiceParams)
	couponResult, err := couponApplicationService.ApplyCouponsToInvoice(ctx, dto.ApplyCouponsToInvoiceRequest{
		Invoice:         inv,
		InvoiceCoupons:  req.InvoiceCoupons,
		LineItemCoupons: req.LineItemCoupons,
	})
	if err != nil {
		return err
	}

	// Update invoice totals
	inv.TotalDiscount = couponResult.TotalDiscountAmount

	// Step 2: Apply credit adjustments after discounts
	// Credits are applied to: amount - line_item_discount - invoice_level_discount
	creditAdjustmentService := NewCreditAdjustmentService(s.ServiceParams)
	creditResult, err := creditAdjustmentService.ApplyCreditsToInvoice(ctx, inv)
	if err != nil {
		return err
	}
	inv.TotalPrepaidCreditsApplied = creditResult.TotalPrepaidCreditsApplied

	newTotal := inv.Subtotal.Sub(inv.TotalDiscount).Sub(inv.TotalPrepaidCreditsApplied)
	inv.Total = decimal.Max(newTotal, decimal.Zero)
	inv.AmountDue = inv.Total
	inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)

	s.Logger.Info(ctx, "successfully applied credit adjustments and coupons to invoice",
		"invoice_id", inv.ID,
		"total_prepaid_applied", inv.TotalPrepaidCreditsApplied,
		"total_discount", inv.TotalDiscount,
		"invoice_level_coupons", len(req.InvoiceCoupons),
		"line_item_level_coupons", len(req.LineItemCoupons),
		"new_total", inv.Total,
		"subtotal", inv.Subtotal,
	)

	return nil
}

// applyCouponsToInvoice applies only coupons/discounts to an invoice (no credit deduction or taxes).
// Credits and taxes are deferred to the finalization step.
func (s *invoiceService) applyCouponsToInvoice(ctx context.Context, inv *invoice.Invoice, req dto.InvoiceComputeRequest) error {
	inv.Subtotal = decimal.Max(inv.Subtotal, decimal.Zero)
	s.Logger.Debug(ctx, "applying coupons to invoice",
		"invoice_id", inv.ID,
		"customer_id", inv.CustomerID,
		"currency", inv.Currency,
	)

	// Apply coupons (handles computation, persistence, and mutations internally)
	couponApplicationService := NewCouponApplicationService(s.ServiceParams)
	couponResult, err := couponApplicationService.ApplyCouponsToInvoice(ctx, dto.ApplyCouponsToInvoiceRequest{
		Invoice:         inv,
		InvoiceCoupons:  req.InvoiceCoupons,
		LineItemCoupons: req.LineItemCoupons,
	})
	if err != nil {
		return err
	}

	inv.TotalDiscount = couponResult.TotalDiscountAmount

	newTotal := inv.Subtotal.Sub(inv.TotalDiscount)
	inv.Total = decimal.Max(newTotal, decimal.Zero)
	inv.AmountDue = inv.Total
	inv.AmountRemaining = decimal.Max(inv.AmountDue.Sub(inv.AmountPaid), decimal.Zero)

	s.Logger.Info(ctx, "successfully applied coupons to invoice",
		"invoice_id", inv.ID,
		"total_discount", inv.TotalDiscount,
		"invoice_level_coupons", len(req.InvoiceCoupons),
		"line_item_level_coupons", len(req.LineItemCoupons),
		"new_total", inv.Total,
		"subtotal", inv.Subtotal,
	)

	return nil
}

// DistributeInvoiceLevelDiscount proportionally distributes an invoice-level discount across all line items
// using a precision-preserving algorithm with currency-aware rounding that ensures exact distribution.
//
// PURPOSE:
// When an invoice-level discount (e.g., from an invoice-level coupon) is applied, it must be
// distributed proportionally across all line items based on their remaining billable amounts
// (after line-item discounts). This allows tracking how much of the invoice-level discount is
// attributed to each line item, which is essential for accurate financial reporting, tax calculations,
// and audit trails.
//
// USE CASES:
// - Invoice-level coupon applications (e.g., "10% off entire invoice")
// - Invoice-level promotional discounts
// - Any discount applied at the invoice level that needs to be allocated to line items
//
// ALGORITHM: Proportional Distribution with Capping and Consistent Rounding
//
// 1. Filter eligible line items: amountAfterLineItemDiscount > 0
// 2. Calculate total eligible amount (sum of all eligible amounts)
// 3. Sort items by amount desc, then ID (for consistent rounding behavior)
// 4. Distribute proportionally to all except last item, capping at line item amount
// 5. Assign remainder to last item, capping at line item amount
//
// This ensures consistent distribution behavior and prevents over-allocation to any line item.
func (s *invoiceService) DistributeInvoiceLevelDiscount(ctx context.Context, lineItems []*invoice.InvoiceLineItem, invoiceDiscountAmount decimal.Decimal) error {
	// Early return if no discount to distribute
	if invoiceDiscountAmount.IsZero() {
		return nil
	}

	// Initialize InvoiceLevelDiscount to zero for all line items
	for _, lineItem := range lineItems {
		lineItem.InvoiceLevelDiscount = decimal.Zero
	}

	// Find eligible line items (non-zero amounts after line-item discount)
	eligibleItems := make([]*invoice.InvoiceLineItem, 0, len(lineItems))
	for _, lineItem := range lineItems {
		amountAfterLineItemDiscount := lineItem.Amount.Sub(lineItem.LineItemDiscount)
		if amountAfterLineItemDiscount.IsPositive() {
			eligibleItems = append(eligibleItems, lineItem)
		}
	}

	// If no eligible items or discount is zero, return early
	if len(eligibleItems) == 0 {
		return nil
	}

	// Calculate total eligible amount
	totalEligibleAmount := decimal.Zero
	for _, lineItem := range eligibleItems {
		amountAfterLineItemDiscount := lineItem.Amount.Sub(lineItem.LineItemDiscount)
		totalEligibleAmount = totalEligibleAmount.Add(amountAfterLineItemDiscount)
	}

	// Edge case: Cannot distribute discount if all line items are fully discounted
	if totalEligibleAmount.IsZero() {
		s.Logger.Info(ctx, "cannot distribute invoice-level discount: all line items already fully discounted",
			"total_discount", invoiceDiscountAmount,
			"line_items_count", len(eligibleItems))
		return nil
	}

	// Sort items for consistent rounding behavior (by amount descending)
	// If amounts are equal, order doesn't matter
	sort.Slice(eligibleItems, func(i, j int) bool {
		amountI := eligibleItems[i].Amount.Sub(eligibleItems[i].LineItemDiscount)
		amountJ := eligibleItems[j].Amount.Sub(eligibleItems[j].LineItemDiscount)

		// Sort by amount descending (greater or equal)
		return amountI.GreaterThanOrEqual(amountJ)
	})

	// Track remaining discount amount
	remainingDiscount := invoiceDiscountAmount

	// First pass - apply to all except last item
	for i, lineItem := range eligibleItems {
		if i == len(eligibleItems)-1 {
			break // Skip last item, handled separately
		}

		// Line item's share of invoice discount = (Line item amount after line item discount / Total invoice amount after line item discounts) × Total invoice-level discount amount
		amountAfterLineItemDiscount := lineItem.Amount.Sub(lineItem.LineItemDiscount)

		proportion := amountAfterLineItemDiscount.Div(totalEligibleAmount)
		lineItemShare := proportion.Mul(invoiceDiscountAmount)

		// Round using currency precision
		lineItemShare = types.RoundToCurrencyPrecision(lineItemShare, lineItem.Currency)

		// Cap at line item amount (cannot exceed the eligible amount)
		if lineItemShare.GreaterThan(amountAfterLineItemDiscount) {
			lineItemShare = amountAfterLineItemDiscount
		}

		lineItem.InvoiceLevelDiscount = lineItemShare
		remainingDiscount = remainingDiscount.Sub(lineItemShare)
	}

	// Handle last item (with any rounding adjustment)
	if len(eligibleItems) > 0 {
		lastItem := eligibleItems[len(eligibleItems)-1]
		amountAfterLineItemDiscount := lastItem.Amount.Sub(lastItem.LineItemDiscount)

		// Cap at remaining discount and line item amount
		lastItemShare := remainingDiscount
		if lastItemShare.GreaterThan(amountAfterLineItemDiscount) {
			lastItemShare = amountAfterLineItemDiscount
		}

		// Ensure non-negative
		if lastItemShare.IsNegative() {
			lastItemShare = decimal.Zero
		}

		lastItem.InvoiceLevelDiscount = lastItemShare
	}

	return nil
}

func (s *invoiceService) ApplyExternalInvoiceDiscount(ctx context.Context, invoiceID string, req dto.ApplyExternalInvoiceDiscountRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if req.DiscountAmount.IsZero() {
		return nil
	}

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		inv, err := s.InvoiceRepo.GetForUpdate(txCtx, invoiceID)
		if err != nil {
			return err
		}

		existingInvoiceLevelDiscount := decimal.Zero
		for _, li := range inv.LineItems {
			existingInvoiceLevelDiscount = existingInvoiceLevelDiscount.Add(li.InvoiceLevelDiscount)
		}

		if err := s.DistributeInvoiceLevelDiscount(txCtx, inv.LineItems, existingInvoiceLevelDiscount.Add(req.DiscountAmount)); err != nil {
			return err
		}

		for _, li := range inv.LineItems {
			if err := s.InvoiceLineItemRepo.Update(txCtx, li); err != nil {
				return err
			}
		}

		inv.TotalDiscount = inv.TotalDiscount.Add(req.DiscountAmount)
		inv.Total = inv.Total.Sub(req.DiscountAmount)
		inv.AmountDue = inv.AmountDue.Sub(req.DiscountAmount)
		inv.AmountRemaining = inv.AmountRemaining.Sub(req.DiscountAmount)

		if req.MetadataJSON != "" && req.MetadataKey != "" {
			if inv.Metadata == nil {
				inv.Metadata = types.Metadata{}
			}
			merged, err := mergeJSONArrayMetadata(inv.Metadata[req.MetadataKey], req.MetadataJSON)
			if err != nil {
				return err
			}
			inv.Metadata[req.MetadataKey] = merged
		}

		if err := inv.Validate(); err != nil {
			return err
		}

		return s.InvoiceRepo.Update(txCtx, inv)
	})
}

// mergeJSONArrayMetadata appends the entries in newEntriesJSON (a JSON array) onto existing
// (a JSON array string, or "" if absent), returning the re-marshaled combined array.
func mergeJSONArrayMetadata(existing string, newEntriesJSON string) (string, error) {
	var combined []json.RawMessage
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &combined); err != nil {
			return "", ierr.WithError(err).WithHint("Failed to parse existing discount metadata").Mark(ierr.ErrValidation)
		}
	}

	var newEntries []json.RawMessage
	if err := json.Unmarshal([]byte(newEntriesJSON), &newEntries); err != nil {
		return "", ierr.WithError(err).WithHint("Failed to parse new discount metadata").Mark(ierr.ErrValidation)
	}
	combined = append(combined, newEntries...)

	merged, err := json.Marshal(combined)
	if err != nil {
		return "", ierr.WithError(err).WithHint("Failed to marshal merged discount metadata").Mark(ierr.ErrValidation)
	}
	return string(merged), nil
}

func (s *invoiceService) CheckInvoicePayable(ctx context.Context, inv *dto.InvoiceResponse) error {
	if err := validateInvoiceIsPayable(inv); err != nil {
		return err
	}
	return s.shouldAllowToPayInvoice(ctx, inv)
}

func validateInvoiceIsPayable(inv *dto.InvoiceResponse) error {
	if inv.InvoiceStatus == types.InvoiceStatusDraft {
		return ierr.NewError("invoice is not finalized").
			WithHint("This invoice cannot be paid yet").
			Mark(ierr.ErrInvalidOperation)
	}
	if inv.InvoiceStatus == types.InvoiceStatusVoided {
		return ierr.NewError("invoice is voided").
			WithHint("This invoice cannot be paid").
			Mark(ierr.ErrInvalidOperation)
	}

	switch inv.PaymentStatus {
	case types.PaymentStatusPending, types.PaymentStatusFailed:
	default:
		return ierr.NewError("invoice is not awaiting payment").
			WithHintf("This invoice is %s", inv.PaymentStatus).
			WithReportableDetails(map[string]any{"payment_status": inv.PaymentStatus}).
			Mark(ierr.ErrInvalidOperation)
	}

	if inv.AmountRemaining.LessThanOrEqual(decimal.Zero) {
		return ierr.NewError("invoice has nothing left to pay").
			WithHint("This invoice is already settled").
			Mark(ierr.ErrInvalidOperation)
	}

	return nil
}

// shouldAllowToPayInvoice blocks only the case that actually breaks: an
// invoice whose payment is supposed to activate a subscription still sitting
// unactivated. The link path settles the invoice but skips
// HandleIncompleteSubscriptionPayment, so the money would be taken and the
// subscription left behind.
//
// Deliberately narrow. An already-active subscription makes that hook a no-op
// (activateIncompleteSubscription returns early unless the status is incomplete),
// so those invoices stay payable, as do renewals and one-off invoices.
//
// TODO: delete once ReconcileInvoicePayment delegates to ReconcilePaymentStatus.
func (s *invoiceService) shouldAllowToPayInvoice(ctx context.Context, inv *dto.InvoiceResponse) error {
	reason := types.InvoiceBillingReason(inv.BillingReason)
	if inv.SubscriptionID == nil || !reason.IsFirstSubscriptionOpenInvoiceReason() {
		return nil
	}

	sub, err := s.SubRepo.Get(ctx, lo.FromPtr(inv.SubscriptionID))
	if err != nil {
		return err
	}

	activationPending := sub.SubscriptionStatus == types.SubscriptionStatusIncomplete
	if reason == types.InvoiceBillingReasonSubscriptionTrialEnd {
		activationPending = sub.SubscriptionStatus != types.SubscriptionStatusActive
	}
	if !activationPending {
		return nil
	}

	return ierr.NewError("this invoice cannot be paid from the portal yet").
		WithHint("Contact support to activate this subscription").
		WithReportableDetails(map[string]any{
			"subscription_id":     lo.FromPtr(inv.SubscriptionID),
			"subscription_status": sub.SubscriptionStatus,
		}).
		Mark(ierr.ErrInvalidOperation)
}
