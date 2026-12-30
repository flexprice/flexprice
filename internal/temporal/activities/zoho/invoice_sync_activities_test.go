package zoho_test

import (
	"context"
	"errors"
	"testing"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/creditnote"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	zohoactivities "github.com/flexprice/flexprice/internal/temporal/activities/zoho"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/temporal/workflows"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
)

func buildZohoActivityTestContext() context.Context {
	return testutil.SetupContext()
}

func buildZohoActivityFactory(
	connectionRepo *testutil.InMemoryConnectionStore,
	mappingRepo entityintegrationmapping.Repository,
	invoiceRepo invoice.Repository,
	subscriptionRepo subscription.Repository,
) *integration.Factory {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	log := logger.NewNoopLogger()

	encSvc, err := security.NewEncryptionService(cfg, log)
	if err != nil {
		panic("failed to create test encryption service: " + err.Error())
	}

	return integration.NewFactory(
		cfg,
		log,
		connectionRepo,
		testutil.NewInMemoryCustomerStore(),
		subscriptionRepo,
		testutil.NewInMemoryPlanStore(),
		invoiceRepo,
		testutil.NewInMemoryPaymentStore(),
		nil, // paymentMethodRepo — not needed in activity unit tests
		testutil.NewInMemoryPriceStore(),
		mappingRepo,
		testutil.NewInMemoryMeterStore(),
		testutil.NewInMemoryFeatureStore(),
		encSvc,
		nil, // TemporalService — not needed in activity unit tests
		testutil.NewInMemoryRedisLocker(nil),
		nil,
		nil,
	)
}

// TestMarkZohoBooksInvoicePaid_NoZohoConnection verifies that when GetZohoBooksIntegration
// returns ErrNotFound (no connection seeded), the activity returns a NonRetryableApplicationError.
func TestMarkZohoBooksInvoicePaid_NoZohoConnection(t *testing.T) {
	ctx := buildZohoActivityTestContext()

	connectionStore := testutil.NewInMemoryConnectionStore()
	mappingStore := testutil.NewInMemoryEntityIntegrationMappingStore()
	invoiceStore := testutil.NewInMemoryInvoiceStore()
	subStore := testutil.NewInMemorySubscriptionStore()

	factory := buildZohoActivityFactory(connectionStore, mappingStore, invoiceStore, subStore)
	act := zohoactivities.NewInvoiceSyncActivities(factory, nil, logger.NewNoopLogger())

	input := models.NewZohoBooksInvoiceMarkPaidWorkflowInput("inv_no_conn", types.GetTenantID(ctx), types.GetEnvironmentID(ctx))

	err := act.MarkZohoBooksInvoicePaid(ctx, input)
	require.Error(t, err)

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	assert.True(t, appErr.NonRetryable(), "error must be non-retryable")
	assert.Equal(t, ierr.ErrConnectionNotFound, appErr.Type())
}

type cnActivityEntityScope struct {
	interfaces.BillingEntityScope
	err        error
	invoiceIDs []string
}

func (f *cnActivityEntityScope) ScopeToInvoice(ctx context.Context, invoiceID string) (context.Context, error) {
	f.invoiceIDs = append(f.invoiceIDs, invoiceID)
	if f.err != nil {
		return nil, f.err
	}
	return types.SetBillingEntityID(ctx, "be_"+invoiceID), nil
}

func newCreditNoteSyncActivities(t *testing.T, ctx context.Context, scope interfaces.BillingEntityScope, seed *creditnote.CreditNote) *zohoactivities.CreditNoteSyncActivities {
	t.Helper()
	creditNoteStore := testutil.NewInMemoryCreditNoteStore()
	if seed != nil {
		require.NoError(t, creditNoteStore.Create(ctx, seed))
	}
	factory := buildZohoActivityFactory(
		testutil.NewInMemoryConnectionStore(),
		testutil.NewInMemoryEntityIntegrationMappingStore(),
		testutil.NewInMemoryInvoiceStore(),
		testutil.NewInMemorySubscriptionStore(),
	)
	return zohoactivities.NewCreditNoteSyncActivities(factory, scope, creditNoteStore, testutil.NewInMemoryRefundStore(), logger.NewNoopLogger())
}

func seedCreditNote(ctx context.Context) *creditnote.CreditNote {
	return &creditnote.CreditNote{
		ID:               "cn_1",
		InvoiceID:        "inv_1",
		CreditNoteType:   types.CreditNoteTypeRefund,
		CreditNoteStatus: types.CreditNoteStatusFinalized,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
}

func TestSyncCreditNoteToZoho_CreditNoteNotFound(t *testing.T) {
	ctx := buildZohoActivityTestContext()
	act := newCreditNoteSyncActivities(t, ctx, nil, nil)

	err := act.SyncCreditNoteToZoho(ctx, models.ZohoBooksCreditNoteSyncWorkflowInput{
		CreditNoteID: "cn_missing", TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	})

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	assert.True(t, appErr.NonRetryable(), "a missing credit note must not be retried")
	assert.Equal(t, "CreditNoteNotFound", appErr.Type())
}

func TestSyncCreditNoteToZoho_NoZohoConnection(t *testing.T) {
	ctx := buildZohoActivityTestContext()
	scope := &cnActivityEntityScope{}
	act := newCreditNoteSyncActivities(t, ctx, scope, seedCreditNote(ctx))

	err := act.SyncCreditNoteToZoho(ctx, models.ZohoBooksCreditNoteSyncWorkflowInput{
		CreditNoteID: "cn_1", TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	})

	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	assert.True(t, appErr.NonRetryable(), "a missing connection must not be retried")
	assert.Equal(t, ierr.ErrConnectionNotFound, appErr.Type())
	assert.Equal(t, []string{"inv_1"}, scope.invoiceIDs, "the connection is looked up in the credit note invoice's billing entity")
}

func TestSyncCreditNoteToZoho_BillingEntityScopeErrorIsRetried(t *testing.T) {
	ctx := buildZohoActivityTestContext()
	scopeErr := errors.New("billing entity lookup failed")
	act := newCreditNoteSyncActivities(t, ctx, &cnActivityEntityScope{err: scopeErr}, seedCreditNote(ctx))

	err := act.SyncCreditNoteToZoho(ctx, models.ZohoBooksCreditNoteSyncWorkflowInput{
		CreditNoteID: "cn_1", TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
	})

	require.ErrorIs(t, err, scopeErr)
	var appErr *temporal.ApplicationError
	assert.False(t, errors.As(err, &appErr), "a scope failure stays retryable")
}

func TestZohoBooksInvoiceSyncWorkflow_NoLines(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total int64
	}{
		{name: "zero total skips without a webhook"},
		{name: "nonzero total fails once", total: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := buildZohoActivityTestContext()
			invoices := testutil.NewInMemoryInvoiceStore()
			inv := &invoice.Invoice{
				ID:            "inv_1",
				Total:         decimal.NewFromInt(tc.total),
				BaseModel:     types.GetDefaultBaseModel(ctx),
				EnvironmentID: types.GetEnvironmentID(ctx),
			}
			require.NoError(t, invoices.Create(ctx, inv))
			connections := testutil.NewInMemoryConnectionStore()
			owner := "be_" + inv.ID
			require.NoError(t, connections.Create(ctx, &connection.Connection{
				ID:              "conn_1",
				ProviderType:    types.SecretProviderZohoBooks,
				BillingEntityID: &owner,
				EnvironmentID:   inv.EnvironmentID,
				BaseModel:       types.GetDefaultBaseModel(ctx),
			}))
			factory := buildZohoActivityFactory(connections, testutil.NewInMemoryEntityIntegrationMappingStore(), invoices, testutil.NewInMemorySubscriptionStore())
			scope := &cnActivityEntityScope{}
			act := zohoactivities.NewInvoiceSyncActivities(factory, scope, logger.NewNoopLogger())
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			// The SDK fails a workflow whose goroutine does not yield for one second of wall time. A
			// loaded machine running the race detector can pass that, and the workflow then fails
			// before its activity runs. This test checks the sync outcome, not workflow CPU time.
			env.SetWorkerOptions(worker.Options{DeadlockDetectionTimeout: time.Minute})
			env.RegisterActivity(act.SyncInvoiceToZoho)
			var published []models.InvoiceSyncWebhookInput
			env.RegisterActivityWithOptions(func(_ context.Context, input models.InvoiceSyncWebhookInput) error {
				published = append(published, input)
				return nil
			}, activity.RegisterOptions{Name: workflows.ActivityPublishInvoiceSyncWebhook})

			env.ExecuteWorkflow(workflows.ZohoBooksInvoiceSyncWorkflow, models.ZohoBooksInvoiceSyncWorkflowInput{
				InvoiceID: inv.ID, TenantID: inv.TenantID, EnvironmentID: inv.EnvironmentID,
			})
			require.Equal(t, []string{inv.ID}, scope.invoiceIDs)
			if tc.total == 0 {
				require.NoError(t, env.GetWorkflowError())
				require.Empty(t, published)
				return
			}
			var appErr *temporal.ApplicationError
			require.ErrorAs(t, env.GetWorkflowError(), &appErr)
			require.Equal(t, "ZohoNoSyncableLines", appErr.Type())
			require.Len(t, published, 1)
			require.NotEmpty(t, published[0].Error)
		})
	}
}
