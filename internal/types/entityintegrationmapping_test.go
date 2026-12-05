package types

import (
	"testing"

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
		})
	}
}
