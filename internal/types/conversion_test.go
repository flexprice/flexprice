package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateSettingValue_SubscriptionConfigPauseGracePeriod(t *testing.T) {
	tests := []struct {
		name    string
		days    interface{}
		wantErr bool
	}{
		{name: "unset", days: nil},
		{name: "one day", days: float64(1)},
		{name: "zero days", days: float64(0), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := map[string]interface{}{"grace_period_days": float64(3)}
			if tt.days != nil {
				value["pause_grace_period_days"] = tt.days
			}
			err := ValidateSettingValue(SettingKeySubscriptionConfig, value)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestValidateSettingValue_InvoiceConfigFinalizationDelay(t *testing.T) {
	tests := []struct {
		name    string
		delay   interface{}
		wantErr bool
	}{
		{name: "zero", delay: float64(0)},
		{name: "null", delay: nil, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value := map[string]interface{}{
				"prefix":                     "INV",
				"format":                     string(InvoiceNumberFormatYYYYMM),
				"start_sequence":             float64(1),
				"timezone":                   DefaultTimezone,
				"suffix_length":              float64(5),
				"finalization_delay_seconds": tt.delay,
			}
			err := ValidateSettingValue(SettingKeyInvoiceConfig, value)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}
