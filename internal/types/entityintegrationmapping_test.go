package types

import (
	"testing"

	"github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

// A checkout records its provider session as a payment mapping, so every checkout
// provider must be a valid mapping provider.
func TestIntegrationProviderType_AcceptsCheckoutProviders(t *testing.T) {
	providers := []CheckoutPaymentProvider{
		CheckoutPaymentProviderRazorpay,
		CheckoutPaymentProviderChargebee,
		CheckoutPaymentProviderStripe,
		CheckoutPaymentProviderMoyasar,
	}
	for _, provider := range providers {
		t.Run(provider.String(), func(t *testing.T) {
			require.NoError(t, IntegrationProviderType(provider).Validate())

			gateway, ok := provider.ToPaymentGateway()
			require.True(t, ok)
			back, ok := CheckoutProviderFromGateway(gateway)
			require.True(t, ok)
			require.Equal(t, provider, back)
		})
	}
}

func TestIntegrationProviderType_UnknownHintListsEveryProvider(t *testing.T) {
	err := IntegrationProviderType("unknown").Validate()
	require.True(t, ierr.IsValidation(err))
	for _, name := range []string{"stripe", "hubspot", "chargebee", "moyasar"} {
		require.Contains(t, errors.FlattenHints(err), name)
	}
}
