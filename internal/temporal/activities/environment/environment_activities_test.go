package activities

import (
	"context"
	"testing"

	domainFeature "github.com/flexprice/flexprice/internal/domain/feature"
	domainProduct "github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	temporalmodels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestCloneEnvironmentFeatures_Product(t *testing.T) {
	const sourceEnv, targetEnv = "env_source", "env_target"
	log := logger.NewNoopLogger()
	features := testutil.NewInMemoryFeatureStore()
	products := testutil.NewInMemoryProductStore()
	activities := NewEnvironmentActivities(service.ServiceParams{
		Logger:      log,
		DB:          testutil.NewMockPostgresClient(log),
		FeatureRepo: features,
		MeterRepo:   testutil.NewInMemoryMeterStore(),
		ProductRepo: products,
	})

	sourceCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), sourceEnv)
	targetCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), targetEnv)

	require.NoError(t, products.Create(sourceCtx, domainProduct.NewBuilder(nil).
		WithID("prod_source").WithName("Platform").WithLookupKey("platform").WithStatus(types.StatusPublished).Build()))
	for lookupKey, productID := range map[string]string{"seats": "prod_source", "sso": "prod_source", "audit_log": ""} {
		require.NoError(t, features.Create(sourceCtx, &domainFeature.Feature{
			ID:            "feat_source_" + lookupKey,
			Name:          lookupKey,
			LookupKey:     lookupKey,
			Type:          types.FeatureTypeBoolean,
			ProductID:     productID,
			EnvironmentID: sourceEnv,
			BaseModel:     types.GetDefaultBaseModel(sourceCtx),
		}))
	}

	result, err := activities.CloneEnvironmentFeatures(context.Background(), temporalmodels.CloneEnvironmentInput{
		TenantID:            types.DefaultTenantID,
		SourceEnvironmentID: sourceEnv,
		TargetEnvironmentID: targetEnv,
	})
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	require.Equal(t, 3, result.FeaturesCloned)

	targetProducts, err := products.List(targetCtx, productRepo.NewFilter())
	require.NoError(t, err)
	require.Len(t, targetProducts, 1, "the second feature reuses the product the first one created")
	require.NotEqual(t, "prod_source", targetProducts[0].ID())
	require.Equal(t, "platform", targetProducts[0].LookupKey())

	cloned, err := features.List(targetCtx, types.NewNoLimitFeatureFilter())
	require.NoError(t, err)
	productByLookupKey := map[string]string{}
	for _, f := range cloned {
		productByLookupKey[f.LookupKey] = f.ProductID
	}
	require.Equal(t, map[string]string{
		"seats":     targetProducts[0].ID(),
		"sso":       targetProducts[0].ID(),
		"audit_log": "",
	}, productByLookupKey)
}
