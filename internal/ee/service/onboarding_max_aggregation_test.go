package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateEventRequestMaxAggregation(t *testing.T) {
	svc := &onboardingService{}
	msg := &types.OnboardingEventsMessage{CustomerExtID: "cus_test"}
	meterInfo := &types.MeterInfo{
		EventName: "peak_usage",
		Aggregation: types.AggregationInfo{
			Type:  types.AggregationMax,
			Field: "peak_value",
		},
	}

	req := svc.createEventRequest(msg, meterInfo)

	value, ok := req.Properties["peak_value"].(int64)
	require.True(t, ok, "expected numeric aggregation field property, got %T", req.Properties["peak_value"])
	assert.GreaterOrEqual(t, value, int64(1))
	assert.LessOrEqual(t, value, int64(100))
}
