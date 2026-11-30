package usagerollup

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func TestSupportsAggregation(t *testing.T) {
	tests := []struct {
		aggregation types.AggregationType
		want        bool
	}{
		{types.AggregationSum, true},
		{types.AggregationCount, true},
		{types.AggregationMax, true},
		{types.AggregationCountUnique, false},
		{types.AggregationLatest, false},
		{types.AggregationAvg, false},
		{types.AggregationSumWithMultiplier, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.aggregation), func(t *testing.T) {
			require.Equal(t, tt.want, SupportsAggregation(tt.aggregation))
		})
	}
}
