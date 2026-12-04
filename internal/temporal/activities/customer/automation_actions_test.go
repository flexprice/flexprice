package customer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
)

type recordingActions struct {
	command             automation.ActionCommand
	tenant, environment string
}

func (r *recordingActions) Validate(string, json.RawMessage) error { return nil }
func (r *recordingActions) Execute(ctx context.Context, c automation.ActionCommand) (*automation.ActionResult, error) {
	r.command = c
	r.tenant, r.environment = types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return &automation.ActionResult{ResourceID: "wallet", ResourceType: "wallet", Payload: json.RawMessage(`{"wallet_id":"wallet","customer_id":"customer"}`)}, nil
}

func TestOnboardingUsesSharedActions(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	registry := &recordingActions{}
	activities := &CustomerActivities{actions: registry}
	env.RegisterActivity(activities.CreateWalletActivity)
	encoded, err := env.ExecuteActivity(activities.CreateWalletActivity, models.CreateWalletActivityInput{CustomerID: "customer", TenantID: "tenant", EnvironmentID: "environment", WalletConfig: &models.CreateWalletActionConfig{Currency: "usd", WalletType: types.WalletTypePrePaid}})
	require.NoError(t, err)
	var result models.CreateWalletActivityResult
	require.NoError(t, encoded.Get(&result))
	require.Equal(t, "wallet", result.WalletID)
	require.Equal(t, "customer", registry.command.CustomerID)
	require.Equal(t, "create_wallet", registry.command.Type)
	require.Contains(t, registry.command.Key, "onboarding:")
	require.Equal(t, "tenant", registry.tenant)
	require.Equal(t, "environment", registry.environment)
	_, err = env.ExecuteActivity(activities.CreateWalletActivity, models.CreateWalletActivityInput{CustomerID: "customer", TenantID: "tenant", EnvironmentID: "environment"})
	require.Error(t, err)
}
