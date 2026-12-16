package subscription

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestMarketplaceSubscriptionFinalUsageFlushWorkflow_PublishesOutcomeOnce(t *testing.T) {
	cancelAt := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	agreement := models.MarketplaceFlushAgreement{
		Marketplace:  types.SecretProviderAWSMarketplace,
		ConnectionID: "conn_1",
		AgreementID:  "arn:aws:license/1",
	}
	failedResult := models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{
		SubscriptionID: "subs_1",
		RecordsFailed:  1,
		Agreements:     []models.MarketplaceFlushAgreement{agreement},
		FailedUsageRecords: []webhookDto.MarketplaceFailedUsageRecord{{
			UsageRecord: &webhookDto.MarketplaceUsageRecord{ID: "ur_2", SubscriptionID: "subs_1"},
			Error:       "aws_marketplace: ThrottlingException",
		}},
	}
	succeededResult := models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{
		SubscriptionID:   "subs_1",
		FinalRecordID:    "ur_final",
		RecordsSucceeded: 2,
		Agreements:       []models.MarketplaceFlushAgreement{agreement},
	}

	tests := []struct {
		name           string
		failAttempts   int
		flushErr       error
		wantAttempts   int
		wantWorkflowOK bool
		wantPublish    bool
		wantError      string
		wantFailedIDs  []string
	}{
		{
			name:           "succeeds on first attempt and publishes completed",
			wantAttempts:   1,
			wantWorkflowOK: true,
			wantPublish:    true,
		},
		{
			name:           "fails four attempts then succeeds on fifth and publishes completed once",
			failAttempts:   4,
			flushErr:       temporal.NewApplicationErrorWithCause("flush failed", "MarketplaceFlushFailed", errors.New("flush failed"), failedResult),
			wantAttempts:   5,
			wantWorkflowOK: true,
			wantPublish:    true,
		},
		{
			name:          "fails all five attempts and publishes failed once with last attempt details",
			failAttempts:  5,
			flushErr:      temporal.NewApplicationErrorWithCause("pgx: dial tcp 10.0.1.5:5432: connection refused", "MarketplaceFlushFailed", errors.New("pgx: dial tcp 10.0.1.5:5432: connection refused"), failedResult),
			wantAttempts:  5,
			wantPublish:   true,
			wantError:     "marketplace subscription flush failed for subscription subs_1",
			wantFailedIDs: []string{"ur_2"},
		},
		{
			name:         "raw infrastructure error never leaks internal details into webhook error",
			failAttempts: 5,
			flushErr:     errors.New("ent: failed querying subscription_mappings on db.internal:5432"),
			wantAttempts: 5,
			wantPublish:  true,
			wantError:    "marketplace subscription flush failed for subscription subs_1",
		},
		{
			name:         "canceled flush publishes nothing",
			failAttempts: 1,
			flushErr:     temporal.NewCanceledError(),
			wantAttempts: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()

			attempts := 0
			env.RegisterActivityWithOptions(func(context.Context, models.MarketplaceSubscriptionFinalUsageFlushActivityInput) (*models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult, error) {
				attempts++
				if attempts <= tt.failAttempts {
					return nil, tt.flushErr
				}
				return &succeededResult, nil
			}, activity.RegisterOptions{Name: ActivityMarketplaceSubscriptionFinalUsageFlush})

			var published []models.MarketplaceFlushWebhookInput
			env.RegisterActivityWithOptions(func(_ context.Context, in models.MarketplaceFlushWebhookInput) error {
				published = append(published, in)
				return nil
			}, activity.RegisterOptions{Name: ActivityPublishMarketplaceFlushWebhook})

			env.ExecuteWorkflow(MarketplaceSubscriptionFinalUsageFlushWorkflow, models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput{
				SubscriptionID: "subs_1",
				CancelAt:       cancelAt,
				TenantID:       "tenant_1",
				EnvironmentID:  "env_1",
			})

			require.True(t, env.IsWorkflowCompleted())
			assert.Equal(t, tt.wantWorkflowOK, env.GetWorkflowError() == nil)
			assert.Equal(t, tt.wantAttempts, attempts)
			if !tt.wantPublish {
				assert.Empty(t, published)
				return
			}
			require.Len(t, published, 1)
			assert.Equal(t, tt.wantError, published[0].Error)
			assert.NotEmpty(t, published[0].WorkflowRunID)
			assert.Equal(t, "subs_1", published[0].SubscriptionID)
			assert.True(t, cancelAt.Equal(published[0].CancelAt))

			var failedIDs []string
			for _, rec := range published[0].Result.FailedUsageRecords {
				failedIDs = append(failedIDs, rec.UsageRecord.ID)
			}
			assert.Equal(t, tt.wantFailedIDs, failedIDs)
		})
	}
}

func TestMarketplaceSubscriptionFinalUsageFlushWorkflow_PublishFailureDoesNotFailWorkflow(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(func(context.Context, models.MarketplaceSubscriptionFinalUsageFlushActivityInput) (*models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult, error) {
		return &models.MarketplaceSubscriptionFinalUsageFlushWorkflowResult{SubscriptionID: "subs_1", RecordsSucceeded: 1}, nil
	}, activity.RegisterOptions{Name: ActivityMarketplaceSubscriptionFinalUsageFlush})
	env.RegisterActivityWithOptions(func(context.Context, models.MarketplaceFlushWebhookInput) error {
		return errors.New("kafka down")
	}, activity.RegisterOptions{Name: ActivityPublishMarketplaceFlushWebhook})

	env.ExecuteWorkflow(MarketplaceSubscriptionFinalUsageFlushWorkflow, models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput{
		SubscriptionID: "subs_1",
		CancelAt:       time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC),
		TenantID:       "tenant_1",
		EnvironmentID:  "env_1",
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
}
