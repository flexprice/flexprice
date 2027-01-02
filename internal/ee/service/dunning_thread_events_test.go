package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestDunningThreadsConsumer_ClosesSettledInvoiceThreads(t *testing.T) {
	tests := []struct {
		name       string
		event      types.WebhookEventName
		invoiceID  string
		invoice    types.InvoiceStatus
		payment    types.PaymentStatus
		remaining  int64
		wantClosed bool
	}{
		{name: "paid in full closes the thread", payment: types.PaymentStatusSucceeded, wantClosed: true},
		{name: "overpaid closes the thread", payment: types.PaymentStatusOverpaid, wantClosed: true},
		{name: "succeeded with money owed keeps the thread open", payment: types.PaymentStatusSucceeded, remaining: 5},
		{name: "partial payment keeps the thread open", payment: types.PaymentStatusPending, remaining: 5},
		{name: "voiding closes the thread", event: types.WebhookEventInvoiceUpdateVoided, invoice: types.InvoiceStatusVoided, payment: types.PaymentStatusPending, remaining: 5, wantClosed: true},
		{name: "a voided event for an invoice still owed keeps the thread open", event: types.WebhookEventInvoiceUpdateVoided, payment: types.PaymentStatusPending, remaining: 5},
		{name: "another event leaves the thread open", event: types.WebhookEventInvoiceUpdateFinalized, payment: types.PaymentStatusSucceeded},
		{name: "an invoice that is gone is acked", invoiceID: "inv_gone", payment: types.PaymentStatusSucceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
			log := logger.NewNoopLogger()
			params := ServiceParams{
				Logger:          log,
				DB:              testutil.NewMockPostgresClient(log),
				InvoiceRepo:     testutil.NewInMemoryInvoiceStore(),
				EmailThreadRepo: testutil.NewInMemoryEmailThreadStore(testutil.NewInMemoryEmailLogStore()),
			}
			require.NoError(t, params.InvoiceRepo.Create(ctx, &invoice.Invoice{
				ID:              "inv_paid",
				InvoiceStatus:   lo.CoalesceOrEmpty(tt.invoice, types.InvoiceStatusFinalized),
				PaymentStatus:   tt.payment,
				AmountRemaining: decimal.NewFromInt(tt.remaining),
				EnvironmentID:   "env_a",
				BaseModel:       types.GetDefaultBaseModel(ctx),
			}))

			p := &emailThreadService{params}
			thread := func(invoiceID string) string {
				id, err := p.upsertProviderThread(ctx, &emailthread.EmailThread{
					ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID,
					ConnectionID: lo.ToPtr("conn_1"), Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-" + invoiceID,
					ThreadStatus: types.EmailThreadStatusOpen,
				})
				require.NoError(t, err)

				return id
			}
			paid, other := thread("inv_paid"), thread("inv_other")
			status := func(id string) types.EmailThreadStatus {
				got, err := p.EmailThreadRepo.Get(ctx, id)
				require.NoError(t, err)

				return got.ThreadStatus
			}

			payload, err := json.Marshal(types.WebhookEvent{
				EventName:     lo.CoalesceOrEmpty(tt.event, types.WebhookEventInvoiceUpdatePayment),
				TenantID:      "tenant_a",
				EnvironmentID: "env_a",
				EntityType:    types.SystemEntityTypeInvoice,
				EntityID:      lo.CoalesceOrEmpty(tt.invoiceID, "inv_paid"),
			})
			require.NoError(t, err)

			consumer := NewDunningThreadsConsumer(params, types.DunningThreadEventsPubSub{})
			msg := message.NewMessage(types.GenerateUUID(), payload)
			require.NoError(t, consumer.processEvent(context.Background(), msg))
			require.NoError(t, consumer.processEvent(context.Background(), msg), "a redelivery changes nothing")

			want := types.EmailThreadStatusOpen
			if tt.wantClosed {
				want = types.EmailThreadStatusClosed
			}

			require.Equal(t, want, status(paid))
			require.Equal(t, types.EmailThreadStatusOpen, status(other), "another invoice's thread stays open")
		})
	}
}
