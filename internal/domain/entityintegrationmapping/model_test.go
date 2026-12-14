package entityintegrationmapping

import (
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
)

func TestValidate_ProviderType(t *testing.T) {
	mapping := &EntityIntegrationMapping{
		EntityID:         "pay_1",
		EntityType:       types.IntegrationEntityTypePayment,
		ProviderEntityID: "minv_1",
		EnvironmentID:    "env_1",
		BaseModel:        types.BaseModel{TenantID: "t1"},
	}

	mapping.ProviderType = string(types.IntegrationProviderTypeMoyasar)
	assert.NoError(t, Validate(mapping))

	mapping.ProviderType = "unknown"
	assert.True(t, ierr.IsValidation(Validate(mapping)))
}
