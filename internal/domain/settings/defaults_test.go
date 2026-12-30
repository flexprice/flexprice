package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetDefaults_EveryKeyHasValueAndValidator(t *testing.T) {
	defaults, err := GetDefaults()
	require.NoError(t, err)
	require.Len(t, defaults, len(validatorsByKey))

	for key, setting := range defaults {
		assert.Equal(t, key, setting.Key)
		assert.NotNil(t, setting.DefaultValue, "default value for %s", key)
		assert.Contains(t, validatorsByKey, key, "validator for %s", key)
	}
}
