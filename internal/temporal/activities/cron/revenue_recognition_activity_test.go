package cron

import (
	"context"
	"testing"
	"time"

	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service/billingjournal"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	"github.com/flexprice/flexprice/internal/logger"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
)

type recordingRecognition struct {
	revrecsvc.RevenueRecognitionService
	got revrecsvc.RecognitionRunRequest

	backfilled              bool
	recalculate             revrecsvc.RecalculateRequest
	tenantID, environmentID string
}

func (r *recordingRecognition) Recalculate(ctx context.Context, req revrecsvc.RecalculateRequest) error {
	r.recalculate, r.tenantID, r.environmentID = req, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return nil
}

func (r *recordingRecognition) RunRecognition(_ context.Context, req revrecsvc.RecognitionRunRequest) error {
	r.got = req
	req.OnProgress(revrecsvc.RecognitionCursor{EnvironmentID: "env_1", Kind: revrecsvc.RecognizerKindContract, UnitID: "contract_2"})
	return nil
}

func (r *recordingRecognition) Backfill(ctx context.Context) error {
	r.backfilled, r.tenantID, r.environmentID = true, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return nil
}

type reconcileCall struct {
	tenantID, environmentID string
	since                   time.Time
	scope                   domainJournal.Scope
}

type recordingBilling struct {
	billingjournal.BillingJournalService
	calls []reconcileCall
}

func (b *recordingBilling) Reconcile(ctx context.Context, since time.Time, scope domainJournal.Scope) error {
	b.calls = append(b.calls, reconcileCall{types.GetTenantID(ctx), types.GetEnvironmentID(ctx), since, scope})
	return nil
}

func TestBackfillRevenueActivity(t *testing.T) {
	rec := &recordingRecognition{}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	acts := NewRevenueRecognitionActivities(rec, nil, nil, nil)
	env.RegisterActivity(acts.BackfillRevenueActivity)

	_, err := env.ExecuteActivity(acts.BackfillRevenueActivity, cronModels.BackfillRevenueActivityInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
	require.NoError(t, err)
	require.True(t, rec.backfilled)
	require.Equal(t, "tenant_1", rec.tenantID, "the environment is set on ctx")
	require.Equal(t, "env_1", rec.environmentID)
}

func TestReconcileBillingActivity(t *testing.T) {
	ctx := testutil.SetupContext()
	settingsStore := testutil.NewInMemorySettingsStore()
	enable := func(id, tenantID, envID string, enabled bool) {
		base := types.GetDefaultBaseModel(ctx)
		base.TenantID = tenantID
		require.NoError(t, settingsStore.Create(ctx, &settings.Setting{ID: id, Key: types.SettingKeyRevenueRecognitionConfig,
			Value: map[string]interface{}{"enabled": enabled}, EnvironmentID: envID, BaseModel: base}))
	}
	enable("setting_1", "tenant_1", "env_1", true)
	enable("setting_2", "tenant_1", "env_2", true)
	enable("setting_3", "tenant_1", "env_off", false)
	since := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		in   cronModels.RecognizeRevenueActivityInput
		want []reconcileCall
	}{
		{
			name: "every enabled environment",
			in:   cronModels.RecognizeRevenueActivityInput{Since: since},
			want: []reconcileCall{{"tenant_1", "env_1", since, domainJournal.Scope{}}, {"tenant_1", "env_2", since, domainJournal.Scope{}}},
		},
		{
			name: "one environment and contract",
			in:   cronModels.RecognizeRevenueActivityInput{TenantID: "tenant_1", EnvironmentID: "env_2", ContractID: "contract_1"},
			want: []reconcileCall{{"tenant_1", "env_2", time.Time{}, domainJournal.Scope{ContractID: "contract_1"}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			billing := &recordingBilling{}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			acts := NewRevenueRecognitionActivities(nil, billing, settingsStore, logger.NewNoopLogger())
			env.RegisterActivity(acts.ReconcileBillingActivity)

			_, err := env.ExecuteActivity(acts.ReconcileBillingActivity, tt.in)
			require.NoError(t, err)
			require.Equal(t, tt.want, billing.calls)
		})
	}
}

func TestRecognizeRevenueActivity(t *testing.T) {
	t.Run("a first attempt starts from the top", func(t *testing.T) {
		rec := &recordingRecognition{}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		acts := NewRevenueRecognitionActivities(rec, nil, nil, nil)
		env.RegisterActivity(acts.RecognizeRevenueActivity)

		_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, cronModels.RecognizeRevenueActivityInput{})
		require.NoError(t, err)
		require.Nil(t, rec.got.Resume)
	})

	t.Run("a recalculation replaces the scope's entries in its environment", func(t *testing.T) {
		rec := &recordingRecognition{}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		acts := NewRevenueRecognitionActivities(rec, nil, nil, nil)
		env.RegisterActivity(acts.RecognizeRevenueActivity)
		asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

		_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, cronModels.RecognizeRevenueActivityInput{
			AsOf: asOf, Recalculate: true, TenantID: "tenant_1", EnvironmentID: "env_1", ContractID: "contract_1",
		})
		require.NoError(t, err)
		require.Equal(t, "tenant_1", rec.tenantID, "the environment is set on ctx")
		require.Equal(t, "env_1", rec.environmentID)
		require.Equal(t, revrecsvc.RecalculateRequest{Scope: domainJournal.Scope{ContractID: "contract_1"}, AsOf: asOf}, rec.recalculate)
		require.Zero(t, rec.got, "no recognition run")
	})

	t.Run("a retry resumes from the heartbeat cursor", func(t *testing.T) {
		rec := &recordingRecognition{}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		cursor := revrecsvc.RecognitionCursor{EnvironmentID: "env_1", Kind: revrecsvc.RecognizerKindInvoice, UnitID: "inv_1"}
		env.SetHeartbeatDetails(cursor)
		acts := NewRevenueRecognitionActivities(rec, nil, nil, nil)
		env.RegisterActivity(acts.RecognizeRevenueActivity)

		_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, cronModels.RecognizeRevenueActivityInput{})
		require.NoError(t, err)
		require.Equal(t, &cursor, rec.got.Resume)
	})
}
