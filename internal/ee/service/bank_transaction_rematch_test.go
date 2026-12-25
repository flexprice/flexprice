package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
)

type rematchStartCall struct {
	options  models.StartWorkflowOptions
	workflow types.TemporalWorkflowType
	input    models.BankTransactionRematchWorkflowInput
}

type rematchTemporalStub struct {
	temporalservice.TemporalService
	mu     sync.Mutex
	calls  []rematchStartCall
	err    error
	notify chan struct{}
}

func (s *rematchTemporalStub) StartWorkflow(_ context.Context, options models.StartWorkflowOptions, workflow types.TemporalWorkflowType, args ...interface{}) (models.WorkflowRun, error) {
	if workflow != types.TemporalBankTransactionRematchWorkflow {
		return nil, nil
	}
	var in models.BankTransactionRematchWorkflowInput
	if len(args) > 0 {
		in, _ = args[0].(models.BankTransactionRematchWorkflowInput)
	}
	s.mu.Lock()
	s.calls = append(s.calls, rematchStartCall{options: options, workflow: workflow, input: in})
	err := s.err
	s.mu.Unlock()
	if s.notify != nil {
		select {
		case s.notify <- struct{}{}:
		default:
		}
	}
	return nil, err
}

func (s *rematchTemporalStub) snapshot() []rematchStartCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]rematchStartCall{}, s.calls...)
}

type countingBankTransactionRepo struct {
	bankline.Repository
	listCalls int
}

func (r *countingBankTransactionRepo) List(ctx context.Context, filter *types.BankTransactionFilter) ([]*bankline.BankTransaction, error) {
	r.listCalls++
	return r.Repository.List(ctx, filter)
}

func TestStartBankTransactionRematch(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1")

	seedLine := func(t *testing.T, repo bankline.Repository, lineCtx context.Context, id string, status types.BankTransactionStatus) {
		t.Helper()
		base := types.GetDefaultBaseModel(lineCtx)
		require.NoError(t, repo.CreateBulk(lineCtx, []*bankline.BankTransaction{{
			ID:                   id,
			IdempotencyKey:       "key_" + id,
			Amount:               decimal.NewFromInt(10),
			Currency:             "usd",
			ReconciliationStatus: status,
			EnvironmentID:        types.GetEnvironmentID(lineCtx),
			BaseModel:            base,
		}}))
	}

	tests := []struct {
		name          string
		ctx           context.Context
		configEnabled bool
		envSetting    *bool
		nilTemporal   bool
		temporalErr   error
		setupLines    func(t *testing.T, repo bankline.Repository)
		wantListCalls int
		wantStarts    int
		wantErr       bool
	}{
		{
			name:          "kill switch off does zero DB and zero Temporal calls",
			ctx:           ctx,
			configEnabled: false,
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_1", types.BankTransactionStatusPending)
			},
			wantListCalls: 0,
			wantStarts:    0,
		},
		{
			name:          "kill switch overridden off at env level does zero DB and zero Temporal calls",
			ctx:           ctx,
			configEnabled: true,
			envSetting:    lo.ToPtr(false),
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_1", types.BankTransactionStatusPending)
			},
			wantListCalls: 0,
			wantStarts:    0,
		},
		{
			name:          "kill switch overridden on at env level starts workflow",
			ctx:           ctx,
			configEnabled: false,
			envSetting:    lo.ToPtr(true),
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_1", types.BankTransactionStatusPending)
			},
			wantListCalls: 1,
			wantStarts:    1,
		},
		{
			name:          "nil temporal is a no-op",
			ctx:           ctx,
			configEnabled: true,
			nilTemporal:   true,
			wantListCalls: 0,
			wantStarts:    0,
		},
		{
			name:          "missing tenant or env is a no-op",
			ctx:           types.SetTenantID(context.Background(), "tenant_1"),
			configEnabled: true,
			wantListCalls: 0,
			wantStarts:    0,
		},
		{
			name:          "no pending bank lines starts nothing",
			ctx:           ctx,
			configEnabled: true,
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_confirmed", types.BankTransactionStatusConfirmed)
				seedLine(t, repo, ctx, "btxn_ignored", types.BankTransactionStatusIgnored)
			},
			wantListCalls: 1,
			wantStarts:    0,
		},
		{
			name:          "pending line in another environment starts nothing",
			ctx:           ctx,
			configEnabled: true,
			setupLines: func(t *testing.T, repo bankline.Repository) {
				otherCtx := types.SetEnvironmentID(ctx, "env_2")
				seedLine(t, repo, otherCtx, "btxn_other", types.BankTransactionStatusPending)
			},
			wantListCalls: 1,
			wantStarts:    0,
		},
		{
			name:          "pending line starts coalesced workflow",
			ctx:           ctx,
			configEnabled: true,
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_1", types.BankTransactionStatusPending)
			},
			wantListCalls: 1,
			wantStarts:    1,
		},
		{
			name:          "already started error is swallowed as nil",
			ctx:           ctx,
			configEnabled: true,
			temporalErr:   serviceerror.NewWorkflowExecutionAlreadyStarted("already running", "", ""),
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_1", types.BankTransactionStatusPending)
			},
			wantListCalls: 1,
			wantStarts:    1,
		},
		{
			name:          "other Temporal errors are returned",
			ctx:           ctx,
			configEnabled: true,
			temporalErr:   errors.New("temporal unavailable"),
			setupLines: func(t *testing.T, repo bankline.Repository) {
				seedLine(t, repo, ctx, "btxn_1", types.BankTransactionStatusPending)
			},
			wantListCalls: 1,
			wantStarts:    1,
			wantErr:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rawStore := testutil.NewInMemoryBankTransactionStore(nil, nil)
			if tt.setupLines != nil {
				tt.setupLines(t, rawStore)
			}
			countingRepo := &countingBankTransactionRepo{Repository: rawStore}
			settingsStore := testutil.NewInMemorySettingsStore()
			if tt.envSetting != nil {
				require.NoError(t, settingsStore.Create(ctx, &settings.Setting{
					ID:            "set_1",
					Key:           types.FeatureFlagTransactions.SettingKey(),
					Value:         map[string]any{"enabled": *tt.envSetting},
					EnvironmentID: "env_1",
					BaseModel:     types.GetDefaultBaseModel(ctx),
				}))
			}
			cfg := config.GetDefaultConfig()
			cfg.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagTransactions: {Enabled: tt.configEnabled}}
			params := ServiceParams{
				Logger:              logger.NewNoopLogger(),
				Config:              cfg,
				BankTransactionRepo: countingRepo,
				SettingsRepo:        settingsStore,
			}

			var temporal temporalservice.TemporalService
			stub := &rematchTemporalStub{err: tt.temporalErr}
			if !tt.nilTemporal {
				temporal = stub
			}

			err := startBankTransactionRematch(tt.ctx, params, temporal)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.wantListCalls, countingRepo.listCalls)
			calls := stub.snapshot()
			require.Len(t, calls, tt.wantStarts)
			if tt.wantStarts > 0 {
				call := calls[0]
				require.Equal(t, "bank-transaction-rematch-tenant_1-env_1", call.options.ID)
				require.Equal(t, types.TemporalBankTransactionRematchWorkflow.TaskQueueName(), call.options.TaskQueue)
				require.Equal(t, bankTransactionRematchStartDelay, call.options.StartDelay)
				require.True(t, call.options.WorkflowExecutionErrorWhenAlreadyStarted)
				require.Equal(t, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1"}, call.input)
			}
		})
	}
}

func newRematchTriggerFixture(t *testing.T) (context.Context, ServiceParams, *rematchTemporalStub) {
	t.Helper()
	ctx := types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1"), "user_1")
	cfg := config.GetDefaultConfig()
	cfg.FeatureConfigs = config.FeatureConfigs{types.FeatureFlagTransactions: {Enabled: true}}
	log := logger.NewNoopLogger()
	invStore := testutil.NewInMemoryInvoiceStore()
	custStore := testutil.NewInMemoryCustomerStore()
	bankStore := testutil.NewInMemoryBankTransactionStore(custStore, invStore)
	base := types.GetDefaultBaseModel(ctx)
	require.NoError(t, bankStore.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID:                   "btxn_pending",
		IdempotencyKey:       "key_pending",
		Amount:               decimal.NewFromInt(100),
		Currency:             "usd",
		ReconciliationStatus: types.BankTransactionStatusPending,
		EnvironmentID:        "env_1",
		BaseModel:            base,
	}}))
	invLineStore := testutil.NewInMemoryInvoiceLineItemStore()
	require.NoError(t, custStore.Create(ctx, &customer.Customer{
		ID: "cust_1", Name: "Acme", ExternalID: "acme", TaxTreatment: types.TaxTreatmentTaxable, BaseModel: base,
	}))
	params := ServiceParams{
		Logger:                 log,
		Config:                 cfg,
		DB:                     testutil.NewMockPostgresClient(log),
		CustomerRepo:           custStore,
		InvoiceRepo:            invStore,
		InvoiceLineItemRepo:    invLineStore,
		PaymentRepo:            testutil.NewInMemoryPaymentStore(),
		CreditNoteRepo:         testutil.NewInMemoryCreditNoteStore(),
		RefundRepo:             testutil.NewInMemoryRefundStore(),
		TaxAppliedRepo:         testutil.NewInMemoryTaxAppliedStore(),
		BankTransactionRepo:    bankStore,
		SettingsRepo:           testutil.NewInMemorySettingsStore(),
		ConnectionRepo:         testutil.NewInMemoryConnectionStore(),
		CheckoutSessionRepo:    testutil.NewInMemoryCheckoutSessionStore(),
		HostedInvoiceTokenRepo: testutil.NewInMemoryHostedInvoiceTokenStore(),
		BillingEntityRepo:      testutil.NewInMemoryBillingEntityStore(),
		WebhookPublisher:       testutil.NewInMemoryWebhookPublisher(),
		EventPublisher:         testutil.NewInMemoryEventPublisher(testutil.NewInMemoryEventStore()),
	}
	stub := &rematchTemporalStub{notify: make(chan struct{}, 10)}
	prev := rematchTemporalService
	rematchTemporalService = func() temporalservice.TemporalService { return stub }
	t.Cleanup(func() { rematchTemporalService = prev })
	return ctx, params, stub
}

func TestRematchTriggers(t *testing.T) {
	waitForStarts := func(t *testing.T, stub *rematchTemporalStub, count int) {
		t.Helper()
		for i := 0; i < count; i++ {
			select {
			case <-stub.notify:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for rematch start %d of %d", i+1, count)
			}
		}
	}

	tests := []struct {
		name       string
		run        func(t *testing.T, ctx context.Context, params ServiceParams)
		wantStarts int
	}{
		{
			name: "finalize and void hooks trigger rematch",
			run: func(_ *testing.T, ctx context.Context, params ServiceParams) {
				notifyInvoiceFinalized(ctx, params, "inv_1")
				notifyInvoiceVoided(ctx, params, "inv_1")
			},
			wantStarts: 2,
		},
		{
			name: "paying a finalized invoice via payment processor triggers rematch",
			run: func(t *testing.T, ctx context.Context, params ServiceParams) {
				base := types.GetDefaultBaseModel(ctx)
				inv := &invoice.Invoice{
					ID: "inv_fin", CustomerID: "cust_1", Currency: "usd",
					InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized,
					PaymentStatus: types.PaymentStatusPending, Total: decimal.NewFromInt(100),
					AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
					BaseModel: base,
				}
				require.NoError(t, params.InvoiceRepo.Create(ctx, inv))
				pay := &payment.Payment{
					ID: "pay_1", IdempotencyKey: "pay_1", DestinationType: types.PaymentDestinationTypeInvoice,
					DestinationID: inv.ID, PaymentMethodType: types.PaymentMethodTypeOffline,
					Amount: decimal.NewFromInt(100), Currency: "usd",
					PaymentStatus: types.PaymentStatusSucceeded, BaseModel: base,
				}
				require.NoError(t, params.PaymentRepo.Create(ctx, pay))
				require.NoError(t, NewPaymentProcessorService(params).(*paymentProcessor).handleInvoicePostProcessing(ctx, pay))
			},
			wantStarts: 1,
		},
		{
			name: "draft partial payment does not trigger rematch; finalizing draft via full payment triggers once",
			run: func(t *testing.T, ctx context.Context, params ServiceParams) {
				base := types.GetDefaultBaseModel(ctx)
				inv := &invoice.Invoice{
					ID: "inv_draft", CustomerID: "cust_1", Currency: "usd",
					InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusDraft,
					PaymentStatus: types.PaymentStatusPending, Total: decimal.NewFromInt(100),
					AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
					BaseModel: base,
				}
				require.NoError(t, params.InvoiceRepo.Create(ctx, inv))
				partial := &payment.Payment{
					ID: "pay_part", IdempotencyKey: "pay_part", DestinationType: types.PaymentDestinationTypeInvoice,
					DestinationID: inv.ID, PaymentMethodType: types.PaymentMethodTypeOffline,
					Amount: decimal.NewFromInt(40), Currency: "usd",
					PaymentStatus: types.PaymentStatusSucceeded, BaseModel: base,
				}
				require.NoError(t, params.PaymentRepo.Create(ctx, partial))
				proc := NewPaymentProcessorService(params).(*paymentProcessor)
				require.NoError(t, proc.handleInvoicePostProcessing(ctx, partial))

				rest := &payment.Payment{
					ID: "pay_rest", IdempotencyKey: "pay_rest", DestinationType: types.PaymentDestinationTypeInvoice,
					DestinationID: inv.ID, PaymentMethodType: types.PaymentMethodTypeOffline,
					Amount: decimal.NewFromInt(60), Currency: "usd",
					PaymentStatus: types.PaymentStatusSucceeded, BaseModel: base,
				}
				require.NoError(t, params.PaymentRepo.Create(ctx, rest))
				require.NoError(t, proc.handleInvoicePostProcessing(ctx, rest))
			},
			wantStarts: 1,
		},
		{
			name: "ReconcilePaymentStatus and UpdatePaymentStatus trigger rematch on finalized invoices",
			run: func(t *testing.T, ctx context.Context, params ServiceParams) {
				base := types.GetDefaultBaseModel(ctx)
				inv := &invoice.Invoice{
					ID: "inv_rec", CustomerID: "cust_1", Currency: "usd",
					InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized,
					PaymentStatus: types.PaymentStatusPending, Total: decimal.NewFromInt(100),
					AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
					BaseModel: base,
				}
				require.NoError(t, params.InvoiceRepo.Create(ctx, inv))
				invSvc := NewInvoiceService(params)
				partial := decimal.NewFromInt(40)
				require.NoError(t, invSvc.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{
					InvoiceID: inv.ID, PaymentStatus: types.PaymentStatusPending, Amount: &partial,
				}))
				require.NoError(t, invSvc.UpdatePaymentStatus(ctx, inv.ID, types.PaymentStatusSucceeded, nil))
			},
			wantStarts: 2,
		},
		{
			name: "adjustment credit note finalize and void trigger rematch; draft void does not",
			run: func(t *testing.T, ctx context.Context, params ServiceParams) {
				base := types.GetDefaultBaseModel(ctx)
				now := clock.Now()
				inv := &invoice.Invoice{
					ID: "inv_cn", CustomerID: "cust_1", Currency: "usd",
					InvoiceType: types.InvoiceTypeOneOff, InvoiceStatus: types.InvoiceStatusFinalized,
					PaymentStatus: types.PaymentStatusPending, Total: decimal.NewFromInt(100),
					AmountDue: decimal.NewFromInt(100), AmountRemaining: decimal.NewFromInt(100),
					FinalizedAt: &now, BaseModel: base,
				}
				require.NoError(t, params.InvoiceRepo.Create(ctx, inv))
				cnSvc := NewCreditNoteService(params)

				draftCN := &creditnote.CreditNote{
					ID: "cn_draft", InvoiceID: inv.ID, CustomerID: "cust_1", Currency: "usd",
					CreditNoteType: types.CreditNoteTypeAdjustment, CreditNoteStatus: types.CreditNoteStatusDraft,
					Reason: types.CreditNoteReasonOrderChange, TotalAmount: decimal.NewFromInt(10),
					BaseModel: base,
				}
				require.NoError(t, params.CreditNoteRepo.Create(ctx, draftCN))
				require.NoError(t, cnSvc.VoidCreditNote(ctx, draftCN.ID))

				adjCN := &creditnote.CreditNote{
					ID: "cn_adj", InvoiceID: inv.ID, CustomerID: "cust_1", Currency: "usd",
					CreditNoteType: types.CreditNoteTypeAdjustment, CreditNoteStatus: types.CreditNoteStatusDraft,
					Reason: types.CreditNoteReasonOrderChange, TotalAmount: decimal.NewFromInt(30),
					BaseModel: base,
				}
				require.NoError(t, params.CreditNoteRepo.Create(ctx, adjCN))
				require.NoError(t, cnSvc.FinalizeCreditNote(ctx, adjCN.ID, nil))
				require.NoError(t, cnSvc.VoidCreditNote(ctx, adjCN.ID))
			},
			wantStarts: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, params, stub := newRematchTriggerFixture(t)
			tt.run(t, ctx, params)
			waitForStarts(t, stub, tt.wantStarts)
			require.Len(t, stub.snapshot(), tt.wantStarts)
		})
	}
}
