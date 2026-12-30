package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestRecordInvoiceThread_ReusesTheProviderThread(t *testing.T) {
	tests := []struct {
		name       string
		payment    types.PaymentStatus
		wantStatus types.EmailThreadStatus
	}{
		{name: "owed invoice opens the thread", payment: types.PaymentStatusPending, wantStatus: types.EmailThreadStatusOpen},
		{name: "paid invoice records the thread closed", payment: types.PaymentStatusSucceeded, wantStatus: types.EmailThreadStatusClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
			invoices := testutil.NewInMemoryInvoiceStore()
			require.NoError(t, invoices.Create(ctx, &invoice.Invoice{
				ID: "inv_1", InvoiceStatus: types.InvoiceStatusFinalized, PaymentStatus: tt.payment,
				EnvironmentID: "env_a", BaseModel: types.GetDefaultBaseModel(ctx),
			}))

			threads := testutil.NewInMemoryEmailThreadStore(testutil.NewInMemoryEmailLogStore())
			p := &emailThreadService{ServiceParams{InvoiceRepo: invoices, EmailThreadRepo: threads}}

			record := func() string {
				id, err := p.recordInvoiceThread(ctx, &emailthread.EmailThread{
					ID: types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread), EntityType: types.SystemEntityTypeInvoice,
					EntityID: "inv_1", ConnectionID: lo.ToPtr("conn_1"), Provider: types.EmailProviderNylas, ProviderThreadID: "pthread-1",
				})
				require.NoError(t, err)

				return id
			}
			threadID := record()
			require.Equal(t, threadID, record(), "a replay reuses the thread")

			p.EmailLogRepo = testutil.NewInMemoryEmailLogStore()
			stored, err := p.EmailThreadRepo.Get(ctx, threadID)
			require.NoError(t, err)
			require.Equal(t, "pthread-1", stored.ProviderThreadID)

			listed, err := p.ListInvoiceThreads(ctx, "inv_1")
			require.NoError(t, err)
			require.Len(t, listed.Threads, 1)
			require.Equal(t, threadID, listed.Threads[0].ID)
			require.Equal(t, string(tt.wantStatus), listed.Threads[0].Status)
		})
	}
}

func TestCloseSettledInvoiceThreads(t *testing.T) {
	tests := []struct {
		name       string
		payment    types.PaymentStatus
		remaining  int64
		wantClosed bool
	}{
		{name: "paid in full closes the thread", payment: types.PaymentStatusSucceeded, wantClosed: true},
		{name: "overpaid closes the thread", payment: types.PaymentStatusOverpaid, wantClosed: true},
		{name: "succeeded with money owed keeps the thread open", payment: types.PaymentStatusSucceeded, remaining: 5},
		{name: "partial payment keeps the thread open", payment: types.PaymentStatusPending, remaining: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_a"), "env_a")
			log := logger.NewNoopLogger()
			p := &emailThreadService{ServiceParams{
				Logger:          log,
				DB:              testutil.NewMockPostgresClient(log),
				EmailThreadRepo: testutil.NewInMemoryEmailThreadStore(testutil.NewInMemoryEmailLogStore()),
			}}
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

			closeSettledInvoiceThreads(ctx, p.ServiceParams, &invoice.Invoice{
				ID:              "inv_paid",
				PaymentStatus:   tt.payment,
				AmountRemaining: decimal.NewFromInt(tt.remaining),
			})

			want := types.EmailThreadStatusOpen
			if tt.wantClosed {
				want = types.EmailThreadStatusClosed
			}

			require.Equal(t, want, status(paid))
			require.Equal(t, types.EmailThreadStatusOpen, status(other), "another invoice's thread stays open")
		})
	}
}
