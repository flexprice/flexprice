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

	candidates, ok := onboardingCandidates(*meterInfo)
	require.True(t, ok)

	req := svc.createEventRequest(msg, meterInfo, candidates)

	value, ok := req.Properties["peak_value"].(int)
	require.True(t, ok, "expected numeric aggregation field property, got %T", req.Properties["peak_value"])
	assert.GreaterOrEqual(t, value, 1)
	assert.LessOrEqual(t, value, 100)
}
