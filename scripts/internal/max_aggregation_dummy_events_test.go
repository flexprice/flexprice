package internal

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEventPropertiesForMeterMaxAggregation(t *testing.T) {
	m := &meter.Meter{
		EventName: "peak_usage",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationMax,
			Field: "peak_value",
		},
	}

	properties := eventPropertiesForMeter(m)

	value, ok := properties["peak_value"].(int64)
	require.True(t, ok, "expected numeric aggregation field property, got %T", properties["peak_value"])
	assert.GreaterOrEqual(t, value, int64(1))
	assert.LessOrEqual(t, value, int64(1000))
}

func TestGenerateEventMaxAggregation(t *testing.T) {
	g := &EventGenerator{
		meters: []*meter.Meter{{
			EventName: "peak_usage",
			Aggregation: meter.Aggregation{
				Type:  types.AggregationMax,
				Field: "peak_value",
			},
		}},
		customerIDs: []string{"cus_test"},
	}

	req := g.generateEvent(0)

	value, ok := req.Properties["peak_value"].(int64)
	require.True(t, ok, "expected numeric aggregation field property, got %T", req.Properties["peak_value"])
	assert.GreaterOrEqual(t, value, int64(1))
	assert.LessOrEqual(t, value, int64(1000))
}
