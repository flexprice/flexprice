package cron

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service/recognition"
	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
)

type recordingRecognition struct {
	recognition.RecognitionService
	got recognition.RecognitionRunRequest

	backfill                recognition.BackfillRequest
	recalculate             recognition.RecalculateRequest
	tenantID, environmentID string
}

func (r *recordingRecognition) Recalculate(ctx context.Context, req recognition.RecalculateRequest) error {
	r.recalculate, r.tenantID, r.environmentID = req, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return nil
}

func (r *recordingRecognition) RunRecognition(_ context.Context, req recognition.RecognitionRunRequest) error {
	r.got = req
	req.OnProgress(recognition.RecognitionCursor{EnvironmentID: "env_1", Kind: recognition.RecognizerKindContract, UnitID: "contract_2"})
	return nil
}

func (r *recordingRecognition) Backfill(ctx context.Context, req recognition.BackfillRequest) error {
	r.backfill, r.tenantID, r.environmentID = req, types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	req.OnProgress(recognition.RecognitionCursor{EnvironmentID: "env_1", Kind: recognition.RecognizerKindContract, UnitID: "contract_2"})
	return nil
}

func TestBackfillRevenueActivity(t *testing.T) {
	rec := &recordingRecognition{}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	cursor := recognition.RecognitionCursor{EnvironmentID: "env_1", Kind: recognition.RecognizerKindContract, UnitID: "contract_1"}
	env.SetHeartbeatDetails(cursor)
	acts := NewRevenueRecognitionActivities(rec, nil)
	env.RegisterActivity(acts.BackfillRevenueActivity)

	_, err := env.ExecuteActivity(acts.BackfillRevenueActivity, cronModels.BackfillRevenueActivityInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
	require.NoError(t, err)
	require.Equal(t, "tenant_1", rec.tenantID, "the environment is set on ctx")
	require.Equal(t, "env_1", rec.environmentID)
	require.Equal(t, &cursor, rec.backfill.Resume)
}

func TestRecognizeRevenueActivity(t *testing.T) {
	t.Run("a first attempt starts from the top", func(t *testing.T) {
		rec := &recordingRecognition{}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		acts := NewRevenueRecognitionActivities(rec, nil)
		env.RegisterActivity(acts.RecognizeRevenueActivity)

		_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, cronModels.RecognizeRevenueActivityInput{})
		require.NoError(t, err)
		require.Nil(t, rec.got.Resume)
	})

	t.Run("a recalculation replaces the scope's entries in its environment", func(t *testing.T) {
		rec := &recordingRecognition{}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		acts := NewRevenueRecognitionActivities(rec, nil)
		env.RegisterActivity(acts.RecognizeRevenueActivity)
		asOf := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

		_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, cronModels.RecognizeRevenueActivityInput{
			AsOf: asOf, Recalculate: true, TenantID: "tenant_1", EnvironmentID: "env_1", ContractID: "contract_1",
		})
		require.NoError(t, err)
		require.Equal(t, "tenant_1", rec.tenantID, "the environment is set on ctx")
		require.Equal(t, "env_1", rec.environmentID)
		require.Equal(t, recognition.RecalculateRequest{Scope: recognition.Scope{ContractID: "contract_1"}, AsOf: asOf}, rec.recalculate)
		require.Zero(t, rec.got, "no recognition run")
	})

	t.Run("a retry resumes from the heartbeat cursor", func(t *testing.T) {
		rec := &recordingRecognition{}
		env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
		cursor := recognition.RecognitionCursor{EnvironmentID: "env_1", Kind: recognition.RecognizerKindInvoice, UnitID: "inv_1"}
		env.SetHeartbeatDetails(cursor)
		acts := NewRevenueRecognitionActivities(rec, nil)
		env.RegisterActivity(acts.RecognizeRevenueActivity)

		_, err := env.ExecuteActivity(acts.RecognizeRevenueActivity, cronModels.RecognizeRevenueActivityInput{})
		require.NoError(t, err)
		require.Equal(t, &cursor, rec.got.Resume)
	})
}
