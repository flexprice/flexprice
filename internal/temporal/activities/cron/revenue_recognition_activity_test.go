package cron

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service"
	accountingsvc "github.com/flexprice/flexprice/internal/ee/service/accounting"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	"github.com/flexprice/flexprice/internal/logger"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

type recordingRecognition struct {
	revrecsvc.RevenueRecognitionService
	backfilled              bool
	tenantID, environmentID string
}

func (r *recordingRecognition) Backfill(ctx context.Context) error {
	r.backfilled, r.tenantID, r.environmentID = true, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return nil
}

// listedBilling gives one event per environment, and fails to list the environments in errs.
type listedBilling struct {
	billingsvc.BillingAccountingService
	errs map[string]error
}

func (b listedBilling) EventsSince(ctx context.Context, _ time.Time, _ domainJournal.Scope) ([]domainAccounting.Event, error) {
	environmentID := types.GetEnvironmentID(ctx)
	if err := b.errs[environmentID]; err != nil {
		return nil, err
	}
	return []domainAccounting.Event{{Type: types.JournalEventInvoiceFinalized, SourceID: "inv_" + environmentID}}, nil
}

type handleCall struct {
	tenantID, environmentID string
	since                   time.Time
	scope                   domainJournal.Scope
	documentIDs             []string
}

// recordingAccounting records what each call asked for, and fails the environments in errs.
type recordingAccounting struct {
	accountingsvc.AccountingService
	calls []handleCall
	errs  map[string]error
}

func (a *recordingAccounting) HandleEvents(ctx context.Context, req accountingsvc.HandleEventsRequest) error {
	call := handleCall{tenantID: types.GetTenantID(ctx), environmentID: types.GetEnvironmentID(ctx), since: req.Since, scope: req.Scope}
	for _, event := range req.Events {
		call.documentIDs = append(call.documentIDs, event.SourceID)
	}
	a.calls = append(a.calls, call)
	return a.errs[types.GetEnvironmentID(ctx)]
}

// unlistableSettings fails to list the enabled environments; one environment's own setting still reads.
type unlistableSettings struct {
	service.SettingsService
}

func (unlistableSettings) ListEnabledEnvironments(context.Context, types.FeatureFlag) ([]types.TenantEnvironment, error) {
	return nil, errListFailed
}

var unitFailed = fmt.Errorf("invoice inv_1: %w: %w", domainJournal.ErrUnitFailed, errors.New("post failed"))

var errListFailed = errors.New("listing invoices failed")

// requireRetry asserts err is nil, or whether Temporal retries it.
func requireRetry(t *testing.T, err error, wantErr, wantRetry bool) {
	if !wantErr {
		require.NoError(t, err)
		return
	}
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, wantRetry, !appErr.NonRetryable())
}

func TestBackfillRevenueActivity(t *testing.T) {
	rec := &recordingRecognition{}
	accounting := &recordingAccounting{}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	acts := NewRevenueRecognitionActivities(rec, listedBilling{}, accounting, nil, nil)
	env.RegisterActivity(acts.BackfillRevenueActivity)

	_, err := env.ExecuteActivity(acts.BackfillRevenueActivity, cronModels.BackfillRevenueActivityInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
	require.NoError(t, err)
	require.True(t, rec.backfilled)
	require.Equal(t, "tenant_1", rec.tenantID, "the environment is set on ctx")
	require.Equal(t, "env_1", rec.environmentID)
	require.Equal(t, []handleCall{{"tenant_1", "env_1", time.Time{}, domainJournal.Scope{EnvironmentID: "env_1"}, []string{"inv_env_1"}}},
		accounting.calls, "all billing and all revenue of the environment")
}

func TestRecognizeRevenueActivity(t *testing.T) {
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
	enable("setting_4", "tenant_2", "env_3", true)
	// The lookback is replaced by this marker once checked, so the calls compare exactly.
	week := time.Time{}.Add(billingLookback)
	env1 := handleCall{"tenant_1", "env_1", week, domainJournal.Scope{EnvironmentID: "env_1"}, []string{"inv_env_1"}}
	env2 := handleCall{"tenant_1", "env_2", week, domainJournal.Scope{EnvironmentID: "env_2"}, []string{"inv_env_2"}}
	env3 := handleCall{"tenant_2", "env_3", week, domainJournal.Scope{EnvironmentID: "env_3"}, []string{"inv_env_3"}}

	tests := []struct {
		name      string
		in        cronModels.RevenueRecognitionInput
		unlisted  bool
		listErrs  map[string]error
		errs      map[string]error
		want      []handleCall
		wantErr   bool
		wantRetry bool
	}{
		{
			name: "every enabled environment, what changed in the last week, each as its own environment scope",
			in:   cronModels.RevenueRecognitionInput{},
			want: []handleCall{env1, env2, env3},
		},
		{
			name: "one contract, all of its history",
			in:   cronModels.RevenueRecognitionInput{TenantID: "tenant_1", EnvironmentID: "env_2", ContractID: "contract_1"},
			want: []handleCall{{"tenant_1", "env_2", time.Time{}, domainJournal.Scope{ContractID: "contract_1"}, []string{"inv_env_2"}}},
		},
		{
			name: "one environment someone recalculates, all of its history",
			in:   cronModels.RevenueRecognitionInput{TenantID: "tenant_1", EnvironmentID: "env_2"},
			want: []handleCall{{"tenant_1", "env_2", time.Time{}, domainJournal.Scope{EnvironmentID: "env_2"}, []string{"inv_env_2"}}},
		},
		{
			name: "one tenant, only its enabled environments, what changed in the last week",
			in:   cronModels.RevenueRecognitionInput{TenantID: "tenant_1"},
			want: []handleCall{env1, env2},
		},
		{
			name:     "one contract runs when the environments cannot be listed",
			in:       cronModels.RevenueRecognitionInput{TenantID: "tenant_1", EnvironmentID: "env_2", ContractID: "contract_1"},
			unlisted: true,
			want:     []handleCall{{"tenant_1", "env_2", time.Time{}, domainJournal.Scope{ContractID: "contract_1"}, []string{"inv_env_2"}}},
		},
		{
			name: "one environment that is off does nothing",
			in:   cronModels.RevenueRecognitionInput{TenantID: "tenant_1", EnvironmentID: "env_off"},
		},
		{
			name:    "a failed document leaves the other environments to run, and is not retried",
			in:      cronModels.RevenueRecognitionInput{},
			errs:    map[string]error{"env_1": unitFailed},
			want:    []handleCall{env1, env2, env3},
			wantErr: true,
		},
		{
			name:      "a failure outside a document is retried",
			in:        cronModels.RevenueRecognitionInput{},
			errs:      map[string]error{"env_2": errListFailed},
			want:      []handleCall{env1, env2, env3},
			wantErr:   true,
			wantRetry: true,
		},
		{
			name:      "a failed document with a failure outside a document is retried",
			in:        cronModels.RevenueRecognitionInput{},
			errs:      map[string]error{"env_1": unitFailed, "env_2": errListFailed},
			want:      []handleCall{env1, env2, env3},
			wantErr:   true,
			wantRetry: true,
		},
		{
			name:      "billing that cannot be listed still recalculates revenue, with no events",
			in:        cronModels.RevenueRecognitionInput{},
			listErrs:  map[string]error{"env_1": errListFailed},
			want:      []handleCall{{"tenant_1", "env_1", week, domainJournal.Scope{EnvironmentID: "env_1"}, nil}, env2, env3},
			wantErr:   true,
			wantRetry: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accounting := &recordingAccounting{errs: tt.errs}
			settingsService := service.NewSettingsService(service.ServiceParams{SettingsRepo: settingsStore})
			if tt.unlisted {
				settingsService = unlistableSettings{settingsService}
			}
			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			acts := NewRevenueRecognitionActivities(nil, listedBilling{errs: tt.listErrs}, accounting, settingsService, logger.NewNoopLogger())
			env.RegisterActivity(acts.RecognizeRevenueActivity)

			_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, tt.in)
			requireRetry(t, err, tt.wantErr, tt.wantRetry)
			for i, call := range accounting.calls {
				if !call.since.IsZero() {
					require.WithinDuration(t, clock.Now().Add(-billingLookback), call.since, time.Minute)
					accounting.calls[i].since = week
				}
			}
			require.Equal(t, tt.want, accounting.calls)
		})
	}
}
