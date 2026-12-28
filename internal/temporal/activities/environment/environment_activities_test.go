package activities

import (
	"context"
	"testing"

	domainFeature "github.com/flexprice/flexprice/internal/domain/feature"
	domainProduct "github.com/flexprice/flexprice/internal/domain/product"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	productRepo "github.com/flexprice/flexprice/internal/repository/product"
	temporalmodels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// unreadableProduct fails the lookup of one product, as a database error would.
type unreadableProduct struct {
	*testutil.InMemoryProductStore
	id string
}

func (s unreadableProduct) GetByID(ctx context.Context, id string) (*domainProduct.Product, error) {
	if id == s.id {
		return nil, ierr.NewError("connection reset").Mark(ierr.ErrDatabase)
	}
	return s.InMemoryProductStore.GetByID(ctx, id)
}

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
		ProductRepo: unreadableProduct{InMemoryProductStore: products, id: "prod_unreadable"},
	})

	sourceCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), sourceEnv)
	targetCtx := types.SetEnvironmentID(types.SetTenantID(context.Background(), types.DefaultTenantID), targetEnv)

	require.NoError(t, products.Create(sourceCtx, domainProduct.NewBuilder(nil).
		WithID("prod_source").WithName("Platform").WithLookupKey("platform").WithStatus(types.StatusPublished).Build()))
	for lookupKey, productID := range map[string]string{"seats": "prod_source", "sso": "prod_source", "audit_log": "",
		"orphan": "prod_deleted", "exports": "prod_unreadable"} {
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
	require.Len(t, result.Errors, 1, "a failed product lookup fails the feature, so a rerun can still clone it with its product")
	require.Equal(t, "feat_source_exports", result.Errors[0].EntityID)
	require.Equal(t, 4, result.FeaturesCloned)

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
		"orphan":    "",
	}, productByLookupKey)
}
