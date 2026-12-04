package service

import (
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAutomationActionConfiguration(t *testing.T) {
	for _, tc := range []struct {
		kind, config string
		valid        bool
	}{
		{"create_customer", `{}`, true},
		{"create_wallet", `{"currency":"usd","wallet_type":"PRE_PAID"}`, true},
		{"create_wallet", `{}`, false},
		{"create_subscription", `{"plan_id":"plan"}`, true},
		{"create_subscription", `{"action":"create_wallet","plan_id":"plan"}`, false},
		{"unknown", `{}`, false},
	} {
		_, err := actionConfiguration(tc.kind, json.RawMessage(tc.config))
		if tc.valid {
			require.NoError(t, err, tc.kind)
		} else {
			require.Error(t, err, tc.kind)
		}
	}
}

func (s *WalletServiceSuite) TestAutomationActionWalletRetry() {
	ctx := s.GetContext()
	params := s.buildServiceParams()
	registry := NewAutomationActions(params)
	cfg, err := json.Marshal(models.CreateWalletActionConfig{Currency: "eur", WalletType: types.WalletTypePrePaid})
	s.Require().NoError(err)
	command := automation.ActionCommand{Type: "create_wallet", Key: "test-stable-action", Config: cfg, CustomerID: s.testData.customer.ID}
	first, err := registry.Execute(ctx, command)
	s.Require().NoError(err)
	second, err := registry.Execute(ctx, command)
	s.Require().NoError(err)
	s.Equal(first.ResourceID, second.ResourceID)
	wallets, err := params.WalletRepo.GetWalletsByCustomerID(ctx, command.CustomerID)
	s.Require().NoError(err)
	count := 0
	for _, w := range wallets {
		if w.Metadata[actionKeyMetadata] == command.Key {
			count++
		}
	}
	s.Equal(1, count)
	command.Config = json.RawMessage(`{"currency":"gbp","wallet_type":"PRE_PAID"}`)
	_, err = registry.Execute(ctx, command)
	s.Error(err)
	command.Key = ""
	_, err = registry.Execute(ctx, command)
	s.Error(err)
}

func (s *WalletServiceSuite) TestAutomationActionSubscriptionRetryUsesDurableIdentity() {
	ctx := s.GetContext()
	p := s.buildServiceParams()
	command := automation.ActionCommand{Type: "create_subscription", Key: "subscription-step", CustomerID: s.testData.customer.ID, Config: json.RawMessage(`{"plan_id":"plan"}`)}
	copy := *s.testData.subscription
	copy.ID = "sub_" + actionDigest(types.GetTenantID(ctx)+":"+types.GetEnvironmentID(ctx)+":"+command.Key)
	copy.Metadata = types.Metadata{actionKeyMetadata: command.Key, actionConfigMetadata: actionFingerprint(command)}
	s.Require().NoError(p.SubRepo.Create(ctx, &copy))
	result, err := NewAutomationActions(p).Execute(ctx, command)
	s.Require().NoError(err)
	s.Equal(copy.ID, result.ResourceID)
	command.Config = json.RawMessage(`{"plan_id":"different"}`)
	_, err = NewAutomationActions(p).Execute(ctx, command)
	s.Error(err)
}
