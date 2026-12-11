package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/banktransaction"
	domainContract "github.com/flexprice/flexprice/internal/domain/contract"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	contractsvc "github.com/flexprice/flexprice/internal/ee/service/contract"
	pobsvc "github.com/flexprice/flexprice/internal/ee/service/pob"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noopRevenueFacts satisfies interfaces.RevenueService without touching a DB.
type noopRevenueFacts struct{}

func (noopRevenueFacts) RollupSubscription(context.Context, string) error { return nil }
func (noopRevenueFacts) RollupDirty(context.Context, types.RollupDirtyRequest) (types.RollupDirtyResult, error) {
	return types.RollupDirtyResult{}, nil
}
func (noopRevenueFacts) FinalizeSubscriptionPeriod(context.Context, string) error { return nil }
func (noopRevenueFacts) RevertInvoiceFacts(context.Context, string) error         { return nil }
func (noopRevenueFacts) ReconcileBookedInvoices(context.Context, time.Time) (int, int, int, error) {
	return 0, 0, 0, nil
}
func (noopRevenueFacts) GetRevenueAnalytics(context.Context, *dto.RevenueAnalyticsRequest) (*dto.RevenueAnalyticsResponse, error) {
	return nil, nil
}

// TestAsyncRevenueFactsUpdate_DropsCallerTransaction: three of the four hook
// call sites fire from inside an open transaction. Carrying that transaction
// into a goroutine that outlives the request puts two goroutines on one
// Postgres connection and keeps using it after the commit — the wire protocol
// desynchronizes and the poisoned connection goes back to the pool, so the
// next unrelated request fails instead. The detached work must run on its own
// connection, while keeping the tenant scope it needs.
func TestAsyncRevenueFactsUpdate_DropsCallerTransaction(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_hook")
	ctx = types.SetEnvironmentID(ctx, "env_hook")
	ctx = context.WithValue(ctx, types.CtxDBTransaction, &ent.Tx{})
	require.NotNil(t, ctx.Value(types.CtxDBTransaction), "the caller is inside a transaction")

	seen := make(chan context.Context, 1)
	params := ServiceParams{Logger: logger.NewNoopLogger(), RevenueFacts: noopRevenueFacts{}}

	asyncRevenueFactsUpdate(ctx, params, "test", "inv_hook",
		func(asyncCtx context.Context, _ interfaces.RevenueService) error {
			seen <- asyncCtx
			return nil
		})

	select {
	case got := <-seen:
		assert.Nil(t, got.Value(types.CtxDBTransaction),
			"detached work must not reuse the request's transaction")
		assert.Equal(t, "tenant_hook", types.GetTenantID(got), "tenant scope survives")
		assert.Equal(t, "env_hook", types.GetEnvironmentID(got), "environment scope survives")
	case <-time.After(5 * time.Second):
		t.Fatal("the detached update never ran")
	}
}

// TestAsyncRevenueFactsUpdate_WaitsForCommit: the update reads the invoice the
// caller's transaction is still writing. Fired immediately it would read from
// another connection, see nothing, and leave the flip to the drift sweep — so
// inside a transaction it queues and runs only once the commit publishes the
// write. A rollback never runs it at all.
func TestAsyncRevenueFactsUpdate_WaitsForCommit(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_hook")
	ctx = types.SetEnvironmentID(ctx, "env_hook")
	ctx = context.WithValue(ctx, types.CtxDBTransaction, &ent.Tx{})
	ctx = types.WithPostCommitHooks(ctx)

	ran := make(chan struct{}, 1)
	params := ServiceParams{Logger: logger.NewNoopLogger(), RevenueFacts: noopRevenueFacts{}}
	fire := func() {
		asyncRevenueFactsUpdate(ctx, params, "test", "inv_hook",
			func(context.Context, interfaces.RevenueService) error {
				ran <- struct{}{}
				return nil
			})
	}

	fire()
	select {
	case <-ran:
		t.Fatal("the update ran while the transaction was still open")
	case <-time.After(150 * time.Millisecond):
	}

	types.RunPostCommitHooks(ctx)
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the update never ran after the commit")
	}

	// Once the transaction has finished, registration is closed: a late
	// caller must run inline rather than queue onto a list nobody drains.
	fire()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("a registration after the commit was silently dropped")
	}
}

// TestAsyncRevenueFactsUpdate_DroppedOnRollback: queued work belongs to the
// transaction that produced it. A rollback means the invoice it would read was
// never written, so the work is discarded rather than run.
func TestAsyncRevenueFactsUpdate_DroppedOnRollback(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_hook")
	ctx = context.WithValue(ctx, types.CtxDBTransaction, &ent.Tx{})
	ctx = types.WithPostCommitHooks(ctx)

	ran := make(chan struct{}, 1)
	params := ServiceParams{Logger: logger.NewNoopLogger(), RevenueFacts: noopRevenueFacts{}}
	fire := func() {
		asyncRevenueFactsUpdate(ctx, params, "test", "inv_hook",
			func(context.Context, interfaces.RevenueService) error {
				ran <- struct{}{}
				return nil
			})
	}

	fire()
	types.DiscardPostCommitHooks(ctx)
	select {
	case <-ran:
		t.Fatal("work queued by a rolled-back transaction must not run")
	case <-time.After(150 * time.Millisecond):
	}

	// Registration is closed now, so a later caller runs inline instead of
	// queueing into a list that will never be drained.
	fire()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("a registration after the rollback was silently dropped")
	}
}

// TestAsyncRevenueFactsUpdate_RunsImmediatelyOutsideTransaction: the
// payment-processor path calls this with no transaction open, and must not
// wait for a commit that will never come.
func TestAsyncRevenueFactsUpdate_RunsImmediatelyOutsideTransaction(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_hook")
	ran := make(chan struct{}, 1)
	params := ServiceParams{Logger: logger.NewNoopLogger(), RevenueFacts: noopRevenueFacts{}}

	asyncRevenueFactsUpdate(ctx, params, "test", "inv_hook",
		func(context.Context, interfaces.RevenueService) error {
			ran <- struct{}{}
			return nil
		})

	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the update never ran")
	}
}

func TestNotifySubscriptionChanged_SyncsOnlyWhenRevRecEnabled(t *testing.T) {
	tests := []struct {
		name       string
		setting    map[string]interface{}
		linked     bool
		wantActive bool
	}{
		{name: "no setting", linked: true},
		{name: "disabled", setting: map[string]interface{}{"enabled": false}, linked: true},
		{name: "enabled", setting: map[string]interface{}{"enabled": true}, linked: true, wantActive: true},
		{name: "enabled, no contract", setting: map[string]interface{}{"enabled": true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testutil.SetupContext()
			subRepo := testutil.NewInMemorySubscriptionStore()
			sub := &subscription.Subscription{
				ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
				CustomerID:         "cust_1",
				Currency:           "usd",
				SubscriptionStatus: types.SubscriptionStatusActive,
				BaseModel:          types.GetDefaultBaseModel(ctx),
			}
			require.NoError(t, subRepo.Create(ctx, sub))
			subRepo.SetLineItemStore(testutil.NewInMemorySubscriptionLineItemStore())

			settingsRepo := testutil.NewInMemorySettingsStore()
			if tt.setting != nil {
				require.NoError(t, settingsRepo.Create(ctx, &settings.Setting{
					ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
					Key:           types.SettingKeyRevenueRecognitionConfig,
					Value:         tt.setting,
					EnvironmentID: types.GetEnvironmentID(ctx),
					BaseModel:     types.GetDefaultBaseModel(ctx),
				}))
			}

			contractRepo := testutil.NewInMemoryContractStore()
			if tt.linked {
				require.NoError(t, contractRepo.CreateWithAssociation(ctx,
					domainContract.NewBuilder(nil).WithDocument(&types.ContractDocument{Key: "contract.pdf"}).WithID("contract_1").WithContractStatus(types.ContractStatusDraft).WithStatus(types.StatusPublished).Build(),
					domainContract.NewAssociationBuilder(nil).WithID("contract_assoc_1").WithEntityType(types.RevRecEntityTypeSubscription).
						WithEntityID(sub.ID).WithStatus(types.StatusPublished).Build()))
			}
			params := ServiceParams{
				Logger:          logger.NewNoopLogger(),
				SubRepo:         subRepo,
				SettingsRepo:    settingsRepo,
				ContractService: contractsvc.NewContractService(contractRepo),
				POBService: pobsvc.NewPerformanceObligationService(testutil.NewInMemoryPOBStore(contractRepo), contractRepo, subRepo,
					testutil.NewInMemoryInvoiceStore(), testutil.NewInMemoryTaxAppliedStore(), testutil.NewInMemoryPriceStore(), settingsRepo, nil),
			}
			NotifySubscriptionChanged(ctx, params, sub.ID)

			contractStatus := func() types.ContractStatus {
				c, err := contractRepo.GetByID(ctx, "contract_1")
				require.NoError(t, err)
				return c.ContractStatus()
			}
			countContracts := func() int {
				count, err := contractRepo.Count(ctx, nil)
				require.NoError(t, err)
				return count
			}
			if tt.wantActive {
				require.Eventually(t, func() bool { return contractStatus() == types.ContractStatusActive }, 5*time.Second, 10*time.Millisecond)
				return
			}
			time.Sleep(300 * time.Millisecond)
			if tt.linked {
				require.Equal(t, types.ContractStatusDraft, contractStatus())
				return
			}
			require.Equal(t, 0, countContracts(), "a subscription with no contract gets none")
		})
	}
}

// signalRecorder records the signal-with-starts a hook sends.
type signalRecorder struct {
	temporalservice.TemporalService
	options  []models.StartWorkflowOptions
	signals  []string
	args     []interface{}
	workflow []types.TemporalWorkflowType
}

func (r *signalRecorder) SignalWithStartWorkflow(_ context.Context, signalName string, signalArg interface{}, options models.StartWorkflowOptions, workflow types.TemporalWorkflowType, _ ...interface{}) (models.WorkflowRun, error) {
	r.signals = append(r.signals, signalName)
	r.args = append(r.args, signalArg)
	r.options = append(r.options, options)
	r.workflow = append(r.workflow, workflow)
	return nil, nil
}

// An invoice change signals its customer to the environment's rematch workflow, only while the environment has
// pending bank lines and Temporal is on.
func TestRematchNeeded(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_hook")
	ctx = types.SetEnvironmentID(ctx, "env_hook")
	line := func(id string, status types.BankTransactionStatus, customerID, suggestedID string) *banktransaction.BankTransaction {
		return &banktransaction.BankTransaction{
			ID: id, ReconciliationStatus: status, Currency: "USD", CustomerID: lo.EmptyableToPtr(customerID),
			SuggestedCustomerID: lo.EmptyableToPtr(suggestedID), BaseModel: types.GetDefaultBaseModel(ctx), EnvironmentID: "env_hook",
		}
	}
	tests := []struct {
		name  string
		lines []*banktransaction.BankTransaction
		want  bool
	}{
		{"no bank lines", nil, false},
		{"only another customer's pending lines", []*banktransaction.BankTransaction{line("btxn_other", types.BankTransactionStatusPending, "", "cust_2")}, false},
		{"the customer's line is already confirmed", []*banktransaction.BankTransaction{line("btxn_done", types.BankTransactionStatusConfirmed, "cust_1", "cust_1")}, false},
		{"a pending line suggested for the customer", []*banktransaction.BankTransaction{line("btxn_suggested", types.BankTransactionStatusPending, "", "cust_1")}, true},
		{"a pending line the customer was chosen for", []*banktransaction.BankTransaction{line("btxn_chosen", types.BankTransactionStatusPending, "cust_1", "cust_2")}, true},
		{"a pending line with no customer yet", []*banktransaction.BankTransaction{line("btxn_unknown", types.BankTransactionStatusPending, "", "")}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := testutil.NewInMemoryBankTransactionStore()
			require.NoError(t, store.CreateBulk(ctx, tt.lines))
			needed, err := rematchNeeded(ctx, ServiceParams{BankTransactionRepo: store}, "cust_1")
			require.NoError(t, err)
			assert.Equal(t, tt.want, needed)
		})
	}
}

func TestSignalBankTransactionRematch(t *testing.T) {
	ctx := types.SetTenantID(context.Background(), "tenant_hook")
	ctx = types.SetEnvironmentID(ctx, "env_hook")
	recorder := &signalRecorder{}
	require.NoError(t, signalBankTransactionRematch(ctx, recorder, "cust_1"))
	require.Len(t, recorder.signals, 1)
	assert.Equal(t, models.BankTransactionRematchSignal, recorder.signals[0])
	assert.Equal(t, "cust_1", recorder.args[0])
	assert.Equal(t, "bank-transaction-rematch-tenant_hook-env_hook", recorder.options[0].ID)
	assert.Equal(t, types.TemporalBankTransactionRematchWorkflow, recorder.workflow[0])
	assert.Equal(t, types.TemporalBankTransactionRematchWorkflow.TaskQueueName(), recorder.options[0].TaskQueue)
}
