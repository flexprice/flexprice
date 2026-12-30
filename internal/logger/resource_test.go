package logger

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
)

// A malformed OTEL_RESOURCE_ATTRIBUTES entry keeps OTLP logs on, and
// OTEL_SERVICE_NAME cannot override the app's service name.
func TestLogResourceToleratesEnv(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=payments,broken")
	t.Setenv("OTEL_SERVICE_NAME", "from-env")
	cfg := &config.Configuration{}
	cfg.Deployment.Mode = types.ModeAPI

	res, err := logResource(context.Background(), cfg)
	require.NoError(t, err)

	got := map[attribute.Key]string{}
	for _, kv := range res.Attributes() {
		got[kv.Key] = kv.Value.Emit()
	}
	assert.Equal(t, "flexprice-api", got["service.name"])
	assert.Equal(t, "payments", got["team"])
}

// Stdout-only logs have no OTel resource, so they carry identity per line.
func TestIdentityFields(t *testing.T) {
	cfg := &config.Configuration{}
	cfg.Deployment.Mode = types.ModeConsumer
	cfg.Logging.Environment = "production"
	cfg.Logging.Region = "us-west1"

	assert.Equal(t, []interface{}{
		"service.name", "flexprice-consumer",
		"deployment.environment", "production",
		"cloud.region", "us-west1",
	}, identityFields(cfg))
}
