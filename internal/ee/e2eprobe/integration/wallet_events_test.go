//go:build e2eprobe_integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/ee/e2eprobe"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenario"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/scenarios"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/suite"
	"github.com/flexprice/flexprice/internal/ee/e2eprobe/world"
	"github.com/shopspring/decimal"
)

func TestE2EProbe_LocalSmoke(t *testing.T) {
	host, key := os.Getenv("E2EPROBE_API_HOST"), os.Getenv("E2EPROBE_API_KEY")
	if host == "" || key == "" {
		t.Skip("E2EPROBE_API_HOST and E2EPROBE_API_KEY must both be set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	client := e2eprobe.NewSDKClient(host, key)
	runID := fmt.Sprintf("local-smoke-%d", time.Now().UnixNano())
	s := suite.Default()
	w := world.New(client, s, runID, nil)
	if err := w.Provision(ctx); err != nil {
		t.Fatalf("provision: %v", err)
	}
	persona, ok := w.Persona("wallet-a")
	if !ok || persona.WalletID() == "" {
		t.Fatal("wallet-a requires a provisioned wallet")
	}
	api := newProbeHTTP(host).withAuth("X-API-Key", key)
	checkManualDebit(t, ctx, api, persona.WalletID(), runID)

	catalog := scenario.NewCatalog()
	scenarios.Register(catalog)
	deps := scenario.Deps{Client: client, World: w, Suite: s, RunID: runID}
	debit, err := catalog.Build("wallet-debit", deps)
	if err != nil {
		t.Fatal(err)
	}
	result := debit.Run(ctx, scenario.NewContext(deps, persona, debit.Name()))
	if result.Status != e2eprobe.StatusPass {
		t.Fatalf("wallet-debit %s at %s: %s", result.Status, result.Step, result.Reason)
	}
	t.Logf("Usage debit passed: %v", result.Attrs)
}

func checkManualDebit(t *testing.T, ctx context.Context, api probeHTTP, walletID, runID string) {
	t.Helper()
	path := "/wallets/" + walletID
	balance := func() decimal.Decimal {
		t.Helper()
		var wallet struct {
			CreditBalance *decimal.Decimal `json:"credit_balance"`
		}
		api.require(t, ctx, http.MethodGet, path, nil, http.StatusOK, &wallet)
		if wallet.CreditBalance == nil {
			t.Fatal("missing wallet credit balance")
		}
		return *wallet.CreditBalance
	}
	before := balance()
	topUp := map[string]string{"amount": "5", "transaction_reason": "PURCHASED_CREDIT_DIRECT"}
	api.require(t, ctx, http.MethodPost, path+"/top-up", topUp, http.StatusOK, nil)
	funded := before.Add(decimal.NewFromInt(5))
	if got := balance(); !got.Equal(funded) {
		t.Fatalf("top-up: want %s credits, got %s", funded, got)
	}

	debit := map[string]string{"credits": "1", "transaction_reason": "MANUAL_BALANCE_DEBIT", "idempotency_key": runID}
	want := funded.Sub(decimal.NewFromInt(1))
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		api.require(t, ctx, http.MethodPost, path+"/debit", debit, status, nil)
		if got := balance(); !got.Equal(want) {
			t.Fatalf("after debit HTTP %d: want %s credits, got %s", status, want, got)
		}
	}
	t.Log("Manual debit passed and duplicate debit was rejected without changing the balance")
}
