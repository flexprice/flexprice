package moyasar

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The connection has no credentials, so an unpaid invoice fails before any network call
// and a paid one must return before needing them.
func TestSyncInvoiceToMoyasar_SkipsPaidInvoice(t *testing.T) {
	tests := []struct {
		status  types.PaymentStatus
		wantErr bool
	}{
		{status: types.PaymentStatusSucceeded},
		{status: types.PaymentStatusOverpaid},
		{status: types.PaymentStatusPending, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			ctx := testutil.SetupContext()
			log := logger.NewNoopLogger()
			cfg := &config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"}}
			encryption, err := security.NewEncryptionService(cfg, log)
			require.NoError(t, err)

			connections := testutil.NewInMemoryConnectionStore()
			require.NoError(t, connections.Create(ctx, &connection.Connection{
				ID: "conn_1", ProviderType: types.SecretProviderMoyasar, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
			}))
			invoices := testutil.NewInMemoryInvoiceStore()
			require.NoError(t, invoices.Create(ctx, &invoice.Invoice{
				ID: "inv_1", CustomerID: "cust_1", Currency: "sar", Total: decimal.NewFromInt(10), AmountDue: decimal.NewFromInt(10),
				PaymentStatus: tt.status, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
			}))
			factory := integration.NewFactory(cfg, log, connections, testutil.NewInMemoryCustomerStore(), testutil.NewInMemorySubscriptionStore(),
				testutil.NewInMemoryPlanStore(), invoices, testutil.NewInMemoryPaymentStore(), nil, testutil.NewInMemoryPriceStore(),
				testutil.NewInMemoryEntityIntegrationMappingStore(), testutil.NewInMemoryMeterStore(), testutil.NewInMemoryFeatureStore(),
				encryption, nil, nil, nil, nil)

			// A nil invoice service panics if a paid invoice reaches the saved-card charge.
			err = NewInvoiceSyncActivities(factory, nil, nil, nil, log).SyncInvoiceToMoyasar(ctx, models.MoyasarInvoiceSyncWorkflowInput{
				InvoiceID: "inv_1", CustomerID: "cust_1", TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
			})
			assert.Equal(t, tt.wantErr, err != nil, "err: %v", err)
		})
	}
}
