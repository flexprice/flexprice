package payload

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildProviderDetails(t *testing.T) {
	stripeInvoice := &dto.InvoiceResponse{Invoice: invoice.Invoice{
		ID:       "inv_1",
		Metadata: types.Metadata{types.InvoiceMetadataKeyStripeHostedInvoiceURL: "https://invoice.stripe.com/i/1"},
	}}
	mapping := &dto.EntityIntegrationMappingResponse{ProviderEntityID: "in_1"}

	tests := []struct {
		name          string
		provider      types.SecretProvider
		mapping       *dto.EntityIntegrationMappingResponse
		invoice       *dto.InvoiceResponse
		wantInvoiceID *string
		wantHostedURL *string
	}{
		{"stripe with mapping and hosted url", types.SecretProviderStripe, mapping, stripeInvoice, lo.ToPtr("in_1"), lo.ToPtr("https://invoice.stripe.com/i/1")},
		{"stripe failed before mapping", types.SecretProviderStripe, nil, &dto.InvoiceResponse{}, nil, nil},
		{"other provider ignores the stripe key", types.SecretProviderRazorpay, mapping, stripeInvoice, lo.ToPtr("in_1"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildProviderDetails(tt.provider, tt.mapping, tt.invoice)
			assert.Equal(t, tt.provider, got.Provider)
			assert.Equal(t, tt.wantInvoiceID, got.InvoiceID)
			assert.Equal(t, tt.wantHostedURL, got.HostedInvoiceURL)
		})
	}
}

func TestInvoiceSyncPayloadBuilder_BuildPayload(t *testing.T) {
	tests := []struct {
		name     string
		provider types.SecretProvider
	}{
		{name: "stripe sync success carries the provider invoice id", provider: types.SecretProviderStripe},
		{name: "moyasar sync success carries the provider invoice id", provider: types.SecretProviderMoyasar},
		{name: "nomod sync success carries the provider invoice id", provider: types.SecretProviderNomod},
		{name: "whop sync success carries the provider invoice id", provider: types.SecretProviderWhop},
		{name: "tabs sync success carries the provider invoice id", provider: types.SecretProviderTabs},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := types.SetTenantID(context.Background(), "tenant_01")
			ctx = types.SetEnvironmentID(ctx, "env_01")
			invoiceID := "inv_" + string(tt.provider)
			providerInvoiceID := "provider_" + invoiceID

			mappingStore := testutil.NewInMemoryEntityIntegrationMappingStore()
			require.NoError(t, mappingStore.Create(ctx, &entityintegrationmapping.EntityIntegrationMapping{
				ID:               "eim_" + invoiceID,
				EntityID:         invoiceID,
				EntityType:       types.IntegrationEntityTypeInvoice,
				ProviderType:     string(tt.provider),
				ProviderEntityID: providerInvoiceID,
				EnvironmentID:    types.GetEnvironmentID(ctx),
				BaseModel:        types.GetDefaultBaseModel(ctx),
			}))

			builder := NewInvoiceSyncPayloadBuilder(&Services{
				InvoiceService: paymentFailedTestInvoiceService{},
				EntityIntegrationMappingService: service.NewEntityIntegrationMappingService(service.ServiceParams{
					EntityIntegrationMappingRepo: mappingStore,
				}),
			})
			raw, err := json.Marshal(webhookDto.InternalInvoiceSyncEvent{
				InvoiceID: invoiceID,
				TenantID:  "tenant_01",
				Provider:  tt.provider,
			})
			require.NoError(t, err)

			out, err := builder.BuildPayload(ctx, types.WebhookEventInvoiceSyncSuccess, raw)
			require.NoError(t, err)

			var got webhookDto.InvoiceSyncWebhookPayload
			require.NoError(t, json.Unmarshal(out, &got))
			assert.Equal(t, types.WebhookEventInvoiceSyncSuccess, got.EventType)
			require.NotNil(t, got.ProviderDetails)
			assert.Equal(t, tt.provider, got.ProviderDetails.Provider)
			assert.Equal(t, lo.ToPtr(providerInvoiceID), got.ProviderDetails.InvoiceID)
			assert.Nil(t, got.Error)
		})
	}
}
