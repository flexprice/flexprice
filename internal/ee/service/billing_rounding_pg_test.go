//go:build pgintegration

package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	entrepo "github.com/flexprice/flexprice/internal/repository/ent"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// newRoundOffPG is the commitment suite's fixture with invoices, subscriptions and grants in Postgres.
func newRoundOffPG(t *testing.T) (*CommitmentE2ESuite, ServiceParams) {
	t.Helper()
	cfg, err := config.NewConfig()
	require.NoError(t, err)
	log, err := logger.NewLogger(cfg)
	require.NoError(t, err)
	clients, err := postgres.NewEntClients(cfg, log)
	require.NoError(t, err)
	client := postgres.NewClient(clients, log, nil)

	s := new(CommitmentE2ESuite)
	s.SetT(t)
	s.SetupSuite()
	s.SetupTest()
	s.WithEnvironment("env_pg_" + types.GenerateUUID())
	ctx := s.GetContext()
	t.Cleanup(func() {
		for _, table := range []string{"invoice_line_items", "invoices", "subscription_line_items", "subscriptions"} {
			_, err := client.Writer(ctx).ExecContext(ctx, "DELETE FROM "+table+" WHERE environment_id = $1", types.GetEnvironmentID(ctx))
			require.NoError(t, err)
		}
		_ = client.Close()
	})

	s.customer = &customer.Customer{ID: "cust_pg", ExternalID: "ext_cust_pg", Name: "Acme", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.customer.EnvironmentID = types.GetEnvironmentID(ctx)
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, s.customer))

	params := fullServiceParams(&s.BaseServiceTestSuite)
	params.DB = client
	params.InvoiceRepo = entrepo.NewInvoiceRepository(client, log)
	params.InvoiceLineItemRepo = entrepo.NewInvoiceLineItemRepository(client, log)
	params.SubRepo = entrepo.NewSubscriptionRepository(client, log, cache.NewRedisCache())
	params.SubscriptionLineItemRepo = entrepo.NewSubscriptionLineItemRepository(client, log)
	s.subscriptions = NewSubscriptionService(params)
	return s, params
}

func hundredThousandAYear() *price.Price {
	return &price.Price{Amount: decimal.NewFromInt(100000).DivRound(decimal.NewFromInt(12), 15)}
}

func (s *CommitmentE2ESuite) draftPG(params ServiceParams, subscriptionID string, from, to time.Time) string {
	draft, err := NewInvoiceService(params).CreateDraftInvoiceForSubscription(s.GetContext(), dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: subscriptionID, PeriodStart: from, PeriodEnd: to, ReferencePoint: types.ReferencePointPeriodEnd,
	})
	s.Require().NoError(err)
	return draft.ID
}

func (s *CommitmentE2ESuite) billedPG(params ServiceParams, invoiceID string) string {
	inv, err := params.InvoiceRepo.Get(s.GetContext(), invoiceID)
	s.Require().NoError(err)
	return inv.AmountDue.StringFixed(2)
}

func TestRoundOffPG_TwelvePastPeriodsAtOnce(t *testing.T) {
	s, params := newRoundOffPG(t)
	sub := s.roundOffSubscription("past", dto.CreateSubscriptionRequest{}, hundredThousandAYear())
	drafts := make([]string, 12)
	for i := range drafts {
		drafts[i] = s.draftPG(params, sub.ID, s.jan.AddDate(0, i, 0), s.jan.AddDate(0, i+1, 0))
	}

	errs := make([]error, len(drafts))
	var wg sync.WaitGroup
	for i, id := range drafts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = NewInvoiceService(params).ComputeInvoice(s.GetContext(), id, nil)
		}()
	}
	wg.Wait()

	total := decimal.Zero
	for i, id := range drafts {
		require.NoError(t, errs[i])
		total = total.Add(decimal.RequireFromString(s.billedPG(params, id)))
	}
	require.Equal(t, "100000.00", total.StringFixed(2))
}

// roundOffGate calls back around the round-off lock, so a test can hold two runs in a fixed order.
type roundOffGate struct {
	postgres.IClient
	beforeLock func()
	afterLock  func()
	timeout    *time.Duration
}

func (g *roundOffGate) LockWithWait(ctx context.Context, req postgres.LockRequest) error {
	if !strings.HasPrefix(req.Key, "invoice_rounding:") {
		return g.IClient.LockWithWait(ctx, req)
	}
	if g.beforeLock != nil {
		g.beforeLock()
	}
	req.Timeout = g.timeout
	err := g.IClient.LockWithWait(ctx, req)
	if err == nil && g.afterLock != nil {
		g.afterLock()
	}
	return err
}

// invoiceRowGate calls back once the invoice row is locked.
type invoiceRowGate struct {
	invoice.Repository
	afterLock func()
}

func (g *invoiceRowGate) GetForUpdate(ctx context.Context, id string) (*invoice.Invoice, error) {
	inv, err := g.Repository.GetForUpdate(ctx, id)
	if err == nil {
		g.afterLock()
	}
	return inv, err
}

// waitFor fails the test when a run ends before it reached the point the test waits for.
func waitFor(t *testing.T, reached <-chan struct{}, errs <-chan error) {
	t.Helper()
	select {
	case <-reached:
	case err := <-errs:
		require.FailNow(t, "a run ended early", "%v", err)
	}
}

// The change holds the draft's row while a compute of that draft holds the round-off lock and waits for the row. The
// change must finish without that lock.
func TestRoundOffPG_ComputeInsideACallersTransaction(t *testing.T) {
	for _, cancelling := range []bool{false, true} {
		t.Run(lo.Ternary(cancelling, "a cancel", "a plan change"), func(t *testing.T) {
			s, params := newRoundOffPG(t)
			sub := s.owingChargePG(params)
			january := s.draftPG(params, sub.ID, s.jan, s.jan.AddDate(0, 1, 0))

			rowHeld, lockHeld := make(chan struct{}), make(chan struct{})
			var once sync.Once
			changeParams, computeParams := params, params
			changeParams.DB = &roundOffGate{IClient: params.DB, beforeLock: func() { t.Error("the change waited for the round-off lock") }}
			changeParams.InvoiceRepo = &invoiceRowGate{Repository: params.InvoiceRepo, afterLock: func() {
				once.Do(func() { close(rowHeld); <-lockHeld })
			}}
			computeParams.DB = &roundOffGate{IClient: params.DB, afterLock: func() { close(lockHeld) }}

			errs := make(chan error, 2)
			go func() { errs <- s.endPeriodPG(changeParams, sub.ID, cancelling) }()
			waitFor(t, rowHeld, errs)
			_, _, err := NewInvoiceService(computeParams).ComputeInvoice(s.GetContext(), january, nil)
			require.NoError(t, err)
			require.NoError(t, <-errs)
			require.True(t, strings.HasSuffix(s.billedPG(params, january), ".01"), "the cent owed is billed once")
		})
	}
}

// endPeriodPG ends the January period on the 20th, by a cancel or by a plan change that restarts it.
func (s *CommitmentE2ESuite) endPeriodPG(params ServiceParams, subscriptionID string, cancelling bool) error {
	ctx, at := s.GetContext(), s.jan.AddDate(0, 0, 20)
	if cancelling {
		_, err := NewSubscriptionService(params).CancelSubscription(ctx, subscriptionID, &dto.CancelSubscriptionRequest{
			CancellationType: types.CancellationTypeImmediate, CancelAt: &at, ProrationBehavior: types.ProrationBehaviorNone,
			CancelImmediatelyInvoicePolicy: types.CancelImmediatelyInvoicePolicyGenerateInvoice,
		})
		return err
	}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, &plan.Plan{ID: "plan_to", Name: "to", BaseModel: types.GetDefaultBaseModel(ctx)}))
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID: "price_to", Amount: decimal.NewFromInt(50), Currency: "usd", EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_to",
		Type: types.PRICE_TYPE_FIXED, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BillingCadence: types.BILLING_CADENCE_RECURRING, InvoiceCadence: types.InvoiceCadenceArrear, BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	_, err := NewSubscriptionService(params).ExecutePlanChange(ctx, subscriptionID, dto.SubscriptionChangeV2Request{
		TargetPlanID: "plan_to", ProrationBehavior: types.ProrationBehaviorCreateProrations,
		BillingPeriodBehaviour: types.BillingPeriodBehaviourAnchorAtEffect,
	}, at)
	return err
}

// owingChargePG subscribes to 31 a month and a dollar per token, with 15 used on 1 January. The fixed charge is owed a
// cent from December.
func (s *CommitmentE2ESuite) owingChargePG(params ServiceParams) *dto.SubscriptionResponse {
	ctx := s.GetContext()
	s.tokens.ID, s.tokens.EnvironmentID = "meter_pg", types.GetEnvironmentID(ctx)
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, s.tokens))
	sub := s.roundOffSubscription("from", dto.CreateSubscriptionRequest{},
		&price.Price{Amount: decimal.NewFromInt(31)}, &price.Price{Amount: decimal.NewFromInt(1), MeterID: s.tokens.ID})
	fixed, ok := lo.Find(sub.LineItems, func(item *subscription.SubscriptionLineItem) bool { return item.PriceType == types.PRICE_TYPE_FIXED })
	s.Require().True(ok)
	s.Require().NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{{
		Event: events.Event{ID: "ev_pg", TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
			ExternalCustomerID: s.customer.ExternalID, EventName: s.tokens.EventName, Timestamp: s.jan.Add(time.Hour)},
		MeterID: s.tokens.ID, QtyTotal: decimal.NewFromInt(15),
	}}))

	december := s.jan.AddDate(0, -1, 0)
	earlier := &invoice.Invoice{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE), CustomerID: s.customer.ID, SubscriptionID: lo.ToPtr(sub.ID), Currency: "usd",
		InvoiceType: types.InvoiceTypeSubscription, InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: types.PaymentStatusSucceeded,
		PeriodStart: &december, PeriodEnd: &s.jan, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(params.InvoiceRepo.Create(ctx, earlier))
	s.Require().NoError(params.InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM), InvoiceID: earlier.ID, CustomerID: s.customer.ID,
		SubscriptionID: lo.ToPtr(sub.ID), SubscriptionLineItemID: lo.ToPtr(fixed.ID), Currency: "usd",
		PeriodStart: &december, PeriodEnd: &s.jan, RoundingDifference: dec("0.01"),
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	return sub
}

// Lines from before the column was added hold no difference, so a running charge starts from zero.
func TestRoundOffPG_OlderLinesOweNothing(t *testing.T) {
	s, params := newRoundOffPG(t)
	ctx := s.GetContext()
	sub := s.roundOffSubscription("older", dto.CreateSubscriptionRequest{}, hundredThousandAYear())
	var billed []string
	for month := range 16 {
		if month == 13 {
			_, err := params.DB.Writer(ctx).ExecContext(ctx, "UPDATE invoice_line_items SET rounding_difference = NULL WHERE environment_id = $1", types.GetEnvironmentID(ctx))
			require.NoError(t, err)
		}
		id := s.draftPG(params, sub.ID, s.jan.AddDate(0, month, 0), s.jan.AddDate(0, month+1, 0))
		_, _, err := NewInvoiceService(params).ComputeInvoice(ctx, id, nil)
		require.NoError(t, err)
		billed = append(billed, s.billedPG(params, id))
	}
	require.Equal(t, []string{"8333.33", "8333.33", "8333.34"}, billed[13:])
}

func TestRoundOffPG_LockTimeout(t *testing.T) {
	s, params := newRoundOffPG(t)
	ctx := s.GetContext()
	sub := s.roundOffSubscription("timeout", dto.CreateSubscriptionRequest{}, hundredThousandAYear())
	for i := range 2 {
		_, _, err := NewInvoiceService(params).ComputeInvoice(ctx, s.draftPG(params, sub.ID, s.jan.AddDate(0, i, 0), s.jan.AddDate(0, i+1, 0)), nil)
		require.NoError(t, err)
	}
	march := s.draftPG(params, sub.ID, s.jan.AddDate(0, 2, 0), s.jan.AddDate(0, 3, 0))
	impatient := params
	impatient.DB = &roundOffGate{IClient: params.DB, timeout: lo.ToPtr(100 * time.Millisecond)}

	require.NoError(t, params.DB.WithTx(ctx, func(txCtx context.Context) error {
		require.NoError(t, params.DB.LockWithWait(txCtx, postgres.LockRequest{Key: "invoice_rounding:" + sub.ID}))
		_, _, err := NewInvoiceService(impatient).ComputeInvoice(ctx, march, nil)
		require.Error(t, err)
		return nil
	}))
	untouched, err := params.InvoiceRepo.Get(ctx, march)
	require.NoError(t, err)
	require.Empty(t, untouched.LineItems)
	require.Nil(t, untouched.LastComputedAt)

	_, _, err = NewInvoiceService(impatient).ComputeInvoice(ctx, march, nil)
	require.NoError(t, err)
	require.Equal(t, "8333.34", s.billedPG(params, march))
}
