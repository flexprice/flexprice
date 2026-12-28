package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/clock"
	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	accountingsvc "github.com/flexprice/flexprice/internal/ee/service/accounting"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
)

type recordingAccounting struct {
	events []domainAccounting.Event
	err    error
}

func (a *recordingAccounting) HandleEvents(_ context.Context, req accountingsvc.HandleEventsRequest) error {
	a.events = append(a.events, req.Events...)
	return a.err
}

type recordingRevenue struct {
	revrecsvc.RevenueRecognitionService
	scopes []domainJournal.Scope
}

func (r *recordingRevenue) RunRecognition(_ context.Context, req revrecsvc.RecognitionRunRequest) error {
	r.scopes = append(r.scopes, req.Scope)
	return nil
}

func accountingMessage(ctx context.Context, t *testing.T, name types.WebhookEventName, entityID string) *message.Message {
	payload, err := json.Marshal(types.WebhookEvent{
		ID:            "sev_1",
		EventName:     name,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		EntityID:      entityID,
	})
	require.NoError(t, err)
	return message.NewMessage("sev_1", payload)
}

// newAccountingEventsFixture has subs_1 linked to the draft contract_1, subs_2 with no contract, and an invoice in each state.
func newAccountingEventsFixture(ctx context.Context, t *testing.T, enabled bool) (*AccountingEventsConsumer, *recordingAccounting, *recordingRevenue) {
	subRepo := testutil.NewInMemorySubscriptionStore()
	subRepo.SetLineItemStore(testutil.NewInMemorySubscriptionLineItemStore())
	for _, id := range []string{"subs_1", "subs_2"} {
		require.NoError(t, subRepo.Create(ctx, &subscription.Subscription{
			ID: id, CustomerID: "cust_1", Currency: "usd",
			SubscriptionStatus: types.SubscriptionStatusActive,
			BaseModel:          types.GetDefaultBaseModel(ctx),
		}))
	}

	now := clock.Now()
	invoiceRepo := testutil.NewInMemoryInvoiceStore()
	for _, inv := range []*invoice.Invoice{
		{ID: "inv_finalized", SubscriptionID: lo.ToPtr("subs_1"), InvoiceStatus: types.InvoiceStatusFinalized, FinalizedAt: &now},
		{ID: "inv_voided", InvoiceStatus: types.InvoiceStatusVoided, FinalizedAt: &now, VoidedAt: &now},
		{ID: "inv_voided_draft", InvoiceStatus: types.InvoiceStatusVoided, VoidedAt: &now},
	} {
		inv.CustomerID, inv.Currency = "cust_1", "usd"
		inv.BaseModel = types.GetDefaultBaseModel(ctx)
		require.NoError(t, invoiceRepo.Create(ctx, inv))
	}

	settingsRepo := testutil.NewInMemorySettingsStore()
	require.NoError(t, settingsRepo.Create(ctx, &settings.Setting{
		ID:            "set_revrec",
		Key:           types.SettingKeyRevenueRecognitionConfig,
		Value:         map[string]interface{}{"enabled": enabled},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

	contractRepo := testutil.NewInMemoryContractStore()
	require.NoError(t, contractRepo.CreateWithAssociation(ctx,
		domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").
			WithContractStatus(types.ContractStatusDraft).WithStatus(types.StatusPublished).Build(),
		domainContract.NewAssociationBuilder(nil).WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).
			WithEntityID("subs_1").WithStatus(types.StatusPublished).Build()))

	accounting := &recordingAccounting{}
	revenue := &recordingRevenue{}
	consumer := NewAccountingEventsConsumer(ServiceParams{
		Logger:          logger.NewNoopLogger(),
		SubRepo:         subRepo,
		InvoiceRepo:     invoiceRepo,
		SettingsRepo:    settingsRepo,
		ContractService: contractsvc.NewContractService(contractRepo),
		POBService: pobsvc.NewPerformanceObligationService(testutil.NewInMemoryPOBStore(contractRepo), contractRepo, subRepo,
			invoiceRepo, testutil.NewInMemoryCreditNoteStore(), testutil.NewInMemoryTaxAppliedStore(), testutil.NewInMemoryPriceStore(), settingsRepo, nil),
		AccountingService:         accounting,
		RevenueRecognitionService: revenue,
	}, types.AccountingEventsPubSub{})
	return consumer, accounting, revenue
}

func TestAccountingEventsConsumer(t *testing.T) {
	const draft, active = types.ContractStatusDraft, types.ContractStatusActive

	tests := []struct {
		name         string
		event        types.WebhookEventName
		entityID     string
		disabled     bool
		wantPosted   []types.JournalEventType
		wantContract types.ContractStatus
		wantRevenue  []domainJournal.Scope
	}{
		{name: "finalized invoice", event: types.WebhookEventInvoiceUpdateFinalized, entityID: "inv_finalized",
			wantPosted: []types.JournalEventType{types.JournalEventInvoiceFinalized}, wantContract: draft},
		{name: "voided invoice posts both of its events", event: types.WebhookEventInvoiceUpdateVoided, entityID: "inv_voided",
			wantPosted: []types.JournalEventType{types.JournalEventInvoiceFinalized, types.JournalEventInvoiceVoided}, wantContract: draft},
		{name: "voided draft posts nothing", event: types.WebhookEventInvoiceUpdateVoided, entityID: "inv_voided_draft", wantContract: draft},
		{name: "deleted invoice is acked", event: types.WebhookEventInvoiceUpdateFinalized, entityID: "inv_missing", wantContract: draft},
		{name: "credit note", event: types.WebhookEventCreditNoteUpdated, entityID: "cn_1",
			wantPosted: []types.JournalEventType{types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided}, wantContract: draft},
		{name: "payment success", event: types.WebhookEventPaymentSuccess, entityID: "pay_1",
			wantPosted: []types.JournalEventType{types.JournalEventPaymentSucceeded, types.JournalEventPaymentReversed}, wantContract: draft},
		{name: "payment update", event: types.WebhookEventPaymentUpdated, entityID: "pay_1",
			wantPosted: []types.JournalEventType{types.JournalEventPaymentSucceeded, types.JournalEventPaymentReversed}, wantContract: draft},
		{name: "refund", event: types.WebhookEventRefundSucceeded, entityID: "refund_1",
			wantPosted: []types.JournalEventType{types.JournalEventRefundSucceeded}, wantContract: draft},
		{name: "subscription with a contract", event: types.WebhookEventSubscriptionActivated, entityID: "subs_1",
			wantContract: active, wantRevenue: []domainJournal.Scope{{ContractID: "contract_1"}}},
		{name: "subscription update with a contract", event: types.WebhookEventSubscriptionUpdated, entityID: "subs_1",
			wantContract: active, wantRevenue: []domainJournal.Scope{{ContractID: "contract_1"}}},
		{name: "subscription with no contract", event: types.WebhookEventSubscriptionUpdated, entityID: "subs_2", wantContract: draft},
		{name: "missing subscription is acked", event: types.WebhookEventSubscriptionCancelled, entityID: "subs_missing", wantContract: draft},
		{name: "unrelated event", event: types.WebhookEventInvoiceUpdate, entityID: "inv_finalized", wantContract: draft},
		{name: "revenue recognition off, invoice", event: types.WebhookEventInvoiceUpdateFinalized, entityID: "inv_finalized", disabled: true, wantContract: draft},
		{name: "revenue recognition off, subscription", event: types.WebhookEventSubscriptionUpdated, entityID: "subs_1", disabled: true, wantContract: draft},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			consumer, accounting, revenue := newAccountingEventsFixture(ctx, t, !tt.disabled)

			// The tenant and environment come from the message, not the consumer's context.
			require.NoError(t, consumer.processEvent(context.Background(), accountingMessage(ctx, t, tt.event, tt.entityID)))

			var posted []types.JournalEventType
			for _, event := range accounting.events {
				assert.Equal(t, tt.entityID, event.SourceID)
				posted = append(posted, event.Type)
			}
			assert.Equal(t, tt.wantPosted, posted)
			assert.Equal(t, tt.wantRevenue, revenue.scopes)

			contract, err := consumer.ContractService.GetContract(ctx, "contract_1")
			require.NoError(t, err)
			assert.Equal(t, tt.wantContract, contract.ContractStatus)
		})
	}
}

func TestAccountingEventsConsumer_FailureIsRetriedAndBadMessageIsNot(t *testing.T) {
	ctx := testutil.SetupContext()
	consumer, accounting, _ := newAccountingEventsFixture(ctx, t, true)

	accounting.err = assert.AnError
	err := consumer.processEvent(context.Background(), accountingMessage(ctx, t, types.WebhookEventPaymentSuccess, "pay_1"))
	require.ErrorIs(t, err, assert.AnError)

	require.NoError(t, consumer.processEvent(context.Background(), message.NewMessage("sev_2", []byte("{"))))
	require.NoError(t, consumer.processEvent(context.Background(), accountingMessage(ctx, t, types.WebhookEventPaymentSuccess, "")))
	noEnvironment := accountingMessage(types.SetEnvironmentID(ctx, ""), t, types.WebhookEventPaymentSuccess, "pay_1")
	require.NoError(t, consumer.processEvent(context.Background(), noEnvironment))
	assert.Len(t, accounting.events, 2, "only the first message reached accounting")
}
